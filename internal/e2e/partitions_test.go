package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/migrations"
)

const day = 24 * time.Hour

func partitionOf(expires time.Time) string {
	return "trace_payloads_p" + expires.UTC().Format("20060102")
}

// storeTrace stores a trace that expires at the given time and returns its ID.
func storeTrace(t *testing.T, st *store.Store, expires time.Time) string {
	t.Helper()
	tr := &store.Trace{ID: store.NewID(), CapturedAt: time.Now(), ExpiresAt: expires, Route: "chat",
		StableRevision: "s1", PolicyRevision: "p1", Model: "m", Fidelity: "exact", SizeBucket: "lt4k", InputDigest: "x",
		Request: []byte(`{"q":1}`), Answer: []byte(`{"a":1}`)}
	if _, err := st.StoreTrace(context.Background(), tr); err != nil {
		t.Fatal(err)
	}
	return tr.ID
}

type payloadDB struct {
	t    *testing.T
	conn *pgx.Conn
}

func openPayloadDB(t *testing.T, url string) payloadDB {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return payloadDB{t, conn}
}

// where returns the partition that holds a trace's payload, or "" if the
// payload is gone.
func (d payloadDB) where(id string) string {
	d.t.Helper()
	var name string
	err := d.conn.QueryRow(context.Background(), `SELECT tableoid::regclass::text FROM trace_payloads WHERE trace_id = $1`, id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return name
}

func (d payloadDB) exists(table string) bool {
	d.t.Helper()
	var ok bool
	if err := d.conn.QueryRow(context.Background(), `SELECT to_regclass('public.' || $1) IS NOT NULL`, table).Scan(&ok); err != nil {
		d.t.Fatal(err)
	}
	return ok
}

func (d payloadDB) exec(sql string, args ...any) {
	d.t.Helper()
	if _, err := d.conn.Exec(context.Background(), sql, args...); err != nil {
		d.t.Fatal(err)
	}
}

func TestPayloadsExpireByPartitionDrop(t *testing.T) {
	ctx := context.Background()
	st, u := newDB(t)
	db := openPayloadDB(t, u.String())
	seed(t, st, "r", 0, 1000)
	now := time.Now()

	// A new database has a partition for today and each of the next 14 days.
	for _, in := range []time.Duration{0, 14 * day} {
		if p := partitionOf(now.Add(in)); !db.exists(p) {
			t.Fatalf("no partition %s after migrate", p)
		}
	}
	live := storeTrace(t, st, now.Add(time.Hour))
	if got, want := db.where(live), partitionOf(now.Add(time.Hour)); got != want {
		t.Fatalf("a payload expiring in an hour is in %q, want %q", got, want)
	}

	// A day that is over: its partition goes, with the payload in it.
	past := now.Add(-3 * day)
	db.exec(fmt.Sprintf(`CREATE TABLE %s PARTITION OF trace_payloads FOR VALUES FROM ('%s 00:00:00+00') TO ('%s 00:00:00+00')`,
		partitionOf(past), past.UTC().Format(time.DateOnly), past.Add(day).UTC().Format(time.DateOnly)))
	old := storeTrace(t, st, past)
	if got := db.where(old); got != partitionOf(past) {
		t.Fatalf("an expired payload is in %q, want its day's partition", got)
	}
	// Days without a partition: one long over, one far ahead.
	stray := storeTrace(t, st, now.Add(-10*day))
	far := storeTrace(t, st, now.Add(40*day))
	for _, id := range []string{stray, far} {
		if got := db.where(id); got != "trace_payloads_default" {
			t.Fatalf("a payload with no day partition is in %q, want the default partition", got)
		}
	}
	// Text derived from a payload goes when the payload does.
	db.exec(`INSERT INTO answers (run_id, trace_id, status, answer) SELECT run_id, trace_id, 'ok', 'candidate text' FROM run_members WHERE trace_id = ANY($1)`,
		[]string{old, live})

	// Retention of 44 days: partitions up to 46 days ahead, except the day
	// the default partition already holds a payload for.
	p, err := st.PurgeExpired(ctx, 44*day, 60*day)
	if err != nil {
		t.Fatal(err)
	}
	if p.PartitionsDropped < 1 || p.Rows != 1 || p.PartitionsCreated < 30 {
		t.Fatalf("purge = %+v, want at least 1 partition dropped, 1 row deleted and 30 partitions created", p)
	}
	if db.exists(partitionOf(past)) || db.where(old) != "" {
		t.Fatal("the expired day's partition or its payload is still there")
	}
	if db.where(stray) != "" {
		t.Fatal("an expired payload in the default partition was not deleted")
	}
	if db.where(live) == "" || db.where(far) != "trace_payloads_default" {
		t.Fatal("a payload that has not expired was touched")
	}
	if !db.exists(partitionOf(now.Add(46*day))) || db.exists(partitionOf(now.Add(40*day))) {
		t.Fatal("want a partition 46 days ahead and none for the day held by the default partition")
	}
	var oldAnswer, liveAnswer *string
	if err := db.conn.QueryRow(ctx, `SELECT (SELECT answer FROM answers WHERE trace_id = $1), (SELECT answer FROM answers WHERE trace_id = $2)`,
		old, live).Scan(&oldAnswer, &liveAnswer); err != nil {
		t.Fatal(err)
	}
	if oldAnswer != nil || liveAnswer == nil {
		t.Fatalf("candidate text: expired %v, live %v; want the expired one removed only", oldAnswer, liveAnswer)
	}
	if got := outcomes(t, st, "r"); got["not_run/payload_expired"] != 2 || got["pending"] != 2 {
		t.Fatalf("outcomes = %v, want the two expired members not run", got)
	}

	// The second pass has nothing left to do.
	if p, err := st.PurgeExpired(ctx, 44*day, 60*day); err != nil || p.PartitionsDropped != 0 || p.Rows != 0 || p.PartitionsCreated != 0 {
		t.Fatalf("second purge = %+v, err %v", p, err)
	}
	// A purge of one trace reaches into its partition.
	if err := st.PurgeTrace(ctx, live); err != nil {
		t.Fatal(err)
	}
	if db.where(live) != "" {
		t.Fatal("a purged trace still has its payload")
	}
}

// A database at schema version 2 holds payloads in a plain table. Migrating
// must keep every one of them.
func TestUpgradeToPartitionsKeepsPayloads(t *testing.T) {
	ctx := context.Background()
	u := createDB(t)
	db := openPayloadDB(t, u.String())
	db.exec(`CREATE TABLE schema_migrations (version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	for i, name := range []string{"0001_init.sql", "0002_roles.sql"} {
		sql, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		db.exec(string(sql))
		db.exec(`INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, i+1, name)
	}
	st, err := store.Open(ctx, u.String(), store.Options{MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	now := time.Now()
	soon, week, late, expired := storeTrace(t, st, now.Add(time.Hour)), storeTrace(t, st, now.Add(7*day)), storeTrace(t, st, now.Add(30*day)), storeTrace(t, st, now.Add(-day))

	applied, err := st.Migrate(ctx)
	if err != nil || len(applied) == 0 || applied[0] != "0003_payload_partitions.sql" {
		t.Fatalf("migrate applied %v, err %v", applied, err)
	}
	for id, want := range map[string]string{
		soon:    partitionOf(now.Add(time.Hour)),
		week:    partitionOf(now.Add(7 * day)),
		late:    "trace_payloads_default",
		expired: "trace_payloads_default",
	} {
		if got := db.where(id); got != want {
			t.Errorf("after the upgrade a payload is in %q, want %q", got, want)
		}
	}
	var request string
	if err := db.conn.QueryRow(ctx, `SELECT request FROM trace_payloads WHERE trace_id = $1`, week).Scan(&request); err != nil || request != `{"q":1}` {
		t.Fatalf("payload text after the upgrade: %q, err %v", request, err)
	}
	if db.exists("trace_payloads_v2") {
		t.Fatal("the old table was left behind")
	}
	// Captures and the scoped roles' rights work on the new table.
	storeTrace(t, st, now.Add(time.Hour))
	var workerReads bool
	if err := db.conn.QueryRow(ctx, `SELECT has_table_privilege('shadowlane_worker', 'trace_payloads', 'SELECT')`).Scan(&workerReads); err != nil || !workerReads {
		t.Fatalf("the worker role lost its right to read payloads: %v, err %v", workerReads, err)
	}
}
