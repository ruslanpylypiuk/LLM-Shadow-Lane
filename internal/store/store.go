package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/migrations"
)

type Store struct {
	pool *pgxpool.Pool
}

// Options bound what one role can ask of the database.
type Options struct {
	MaxConns       int32
	ConnectTimeout time.Duration
}

func Open(ctx context.Context, url string, o Options) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("database URL: %w", err)
	}
	if o.MaxConns > 0 {
		cfg.MaxConns = o.MaxConns
	}
	if o.ConnectTimeout > 0 {
		cfg.ConnConfig.ConnectTimeout = o.ConnectTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// NewID returns a random UUIDv4.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Migrate applies embedded migrations in order, one transaction each, under
// an advisory lock so concurrent migrators do not race. It then resets the
// scoped roles' rights, whether or not anything was applied.
func (s *Store) Migrate(ctx context.Context) (applied []string, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(7411001)`); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(7411001)`) //nolint:errcheck
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		version, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return applied, fmt.Errorf("migration %s: name must start with a number", name)
		}
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		sql, err := migrations.FS.ReadFile(name)
		if err != nil {
			return applied, err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return applied, err
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, version, name); err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return applied, err
		}
		if err := tx.Commit(ctx); err != nil {
			return applied, err
		}
		applied = append(applied, name)
	}
	if _, err := conn.Exec(ctx, `SELECT shadowlane_grant_roles()`); err != nil {
		return applied, fmt.Errorf("scoped roles: %w", err)
	}
	return applied, nil
}

// Roles lists the scoped roles that exist on the server.
func (s *Store) Roles(ctx context.Context) ([]string, error) {
	var roles []string
	err := s.pool.QueryRow(ctx, `SELECT coalesce(array_agg(rolname::text ORDER BY rolname), '{}') FROM pg_roles
		WHERE rolname IN ('shadowlane_capture', 'shadowlane_worker', 'shadowlane_report')`).Scan(&roles)
	return roles, err
}

// StoreTrace writes a capture and admits it to matching open shadow runs in
// one transaction. It returns the number of runs that admitted it.
func (s *Store) StoreTrace(ctx context.Context, t *Trace) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT shadowlane_capture($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		t.ID, t.CapturedAt, t.ExpiresAt, t.Route, t.StableRevision, t.PolicyRevision, t.Model, t.Stream,
		t.Fidelity, t.SizeBucket, t.HasTools, t.RequestBytes, t.InputDigest, t.FirstByteMs, t.TTFTMs,
		t.TotalMs, t.PromptTokens, t.CompletionTokens, string(t.Request), string(t.Answer)).Scan(&n)
	return n, err
}

func (s *Store) StoreSnapshot(ctx context.Context, bootID string, startedAt time.Time, counters []byte) error {
	_, err := s.pool.Exec(ctx, `SELECT shadowlane_snapshot($1, $2, $3)`, bootID, startedAt, string(counters))
	return err
}

const runCols = `r.id::text, r.name, r.mode, r.status, r.spec, r.spec_digest, r.manifest_digest, r.stable_revision,
	r.policy_revision, r.route, r.created_at, r.deadline, r.closed_at, r.sealed_at, r.max_members, r.admitted,
	r.budget_micro_usd, r.reserved_micro_usd, r.spent_micro_usd,
	(SELECT count(*) FROM run_members m WHERE m.run_id = r.id AND m.outcome IS NULL)`

func scanRun(row pgx.Row) (*Run, error) {
	r := &Run{}
	var spec string
	err := row.Scan(&r.ID, &r.Name, &r.Mode, &r.Status, &spec, &r.SpecDigest, &r.ManifestDigest, &r.StableRevision,
		&r.PolicyRevision, &r.Route, &r.CreatedAt, &r.Deadline, &r.ClosedAt, &r.SealedAt, &r.MaxMembers, &r.Admitted,
		&r.Budget, &r.Reserved, &r.Spent, &r.Pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.Spec = []byte(spec)
	return r, err
}

func (s *Store) Run(ctx context.Context, name string) (*Run, error) {
	return scanRun(s.pool.QueryRow(ctx, `SELECT `+runCols+` FROM runs r WHERE r.name = $1`, name))
}

func (s *Store) Runs(ctx context.Context) ([]*Run, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+runCols+` FROM runs r ORDER BY r.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// insertRun adds the run row. A shadow run starts open. Every other run has
// its whole membership from the start and is created closed: nothing can be
// admitted to it later.
//
// When a run with the name exists, insertRun returns it if its spec and
// manifest digests match, so creating a run twice is harmless.
func insertRun(ctx context.Context, tx pgx.Tx, r *Run, admitted int) (existing *Run, err error) {
	status := "open"
	var closedAt *time.Time
	if r.Mode != "shadow" {
		status = "closed"
		now := time.Now()
		closedAt = &now
	}
	tag, err := tx.Exec(ctx, `INSERT INTO runs (id, name, mode, status, spec, spec_digest, manifest_digest, stable_revision,
		policy_revision, route, deadline, closed_at, max_members, admitted, budget_micro_usd)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) ON CONFLICT (name) DO NOTHING`,
		r.ID, r.Name, r.Mode, status, string(r.Spec), r.SpecDigest, r.ManifestDigest, r.StableRevision,
		r.PolicyRevision, r.Route, r.Deadline, closedAt, r.MaxMembers, admitted, r.Budget)
	if err != nil || tag.RowsAffected() == 1 {
		return nil, err
	}
	existing, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs r WHERE r.name = $1`, r.Name))
	if err != nil {
		return nil, err
	}
	same := existing.SpecDigest == r.SpecDigest && (existing.ManifestDigest == nil) == (r.ManifestDigest == nil) &&
		(r.ManifestDigest == nil || *existing.ManifestDigest == *r.ManifestDigest)
	if !same {
		return nil, fmt.Errorf("%w: a different run named %q already exists", ErrState, r.Name)
	}
	return existing, nil
}

// CreateRun inserts a shadow run, or a replay run with its members and work
// in the same transaction.
func (s *Store) CreateRun(ctx context.Context, r *Run, members []ReplayMember) (*Run, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if existing, err := insertRun(ctx, tx, r, len(members)); err != nil || existing != nil {
		return existing, err
	}
	if len(members) > 0 {
		rows := make([][]any, len(members))
		work := make([][]any, len(members))
		for i, m := range members {
			rows[i] = []any{r.ID, m.TraceID, i + 1, m.Cohort}
			work[i] = []any{r.ID, m.TraceID}
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"run_members"}, []string{"run_id", "trace_id", "ordinal", "cohort"}, pgx.CopyFromRows(rows)); err != nil {
			return nil, fmt.Errorf("a member trace no longer exists: %w", err)
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"work"}, []string{"run_id", "trace_id"}, pgx.CopyFromRows(work)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Run(ctx, r.Name)
}

// ImportRun creates a run from pairs another system produced: the traces,
// the members, their candidate answers and their work, in one transaction.
// The traces are written directly and not through the capture function, so
// no open shadow run admits them.
func (s *Store) ImportRun(ctx context.Context, r *Run, pairs []ImportedPair) (*Run, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if existing, err := insertRun(ctx, tx, r, len(pairs)); err != nil || existing != nil {
		return existing, err
	}
	n := len(pairs)
	traces, payloads, members, work, answers := make([][]any, n), make([][]any, n), make([][]any, n), make([][]any, n), make([][]any, n)
	for i, p := range pairs {
		t := p.Trace
		traces[i] = []any{t.ID, t.CapturedAt, t.ExpiresAt, t.Route, t.StableRevision, t.PolicyRevision, t.Model, t.Stream,
			t.Fidelity, t.SizeBucket, t.HasTools, t.RequestBytes, t.InputDigest, t.FirstByteMs, t.TTFTMs, t.TotalMs,
			t.PromptTokens, t.CompletionTokens}
		payloads[i] = []any{t.ID, t.ExpiresAt, string(t.Request), string(t.Answer)}
		members[i] = []any{r.ID, t.ID, p.Ordinal, p.Cohort}
		work[i] = []any{r.ID, t.ID}
		answers[i] = []any{r.ID, t.ID, "ok", string(p.Answer.Answer), p.Answer.PromptTokens, p.Answer.CompletionTokens}
	}
	for _, c := range []struct {
		table string
		cols  []string
		rows  [][]any
	}{
		{"traces", []string{"id", "captured_at", "expires_at", "route", "stable_revision", "policy_revision", "model", "stream",
			"fidelity", "size_bucket", "has_tools", "request_bytes", "input_digest", "first_byte_ms", "ttft_ms", "total_ms",
			"prompt_tokens", "completion_tokens"}, traces},
		{"trace_payloads", []string{"trace_id", "expires_at", "request", "answer"}, payloads},
		{"run_members", []string{"run_id", "trace_id", "ordinal", "cohort"}, members},
		{"work", []string{"run_id", "trace_id"}, work},
		{"answers", []string{"run_id", "trace_id", "status", "answer", "prompt_tokens", "completion_tokens"}, answers},
	} {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{c.table}, c.cols, pgx.CopyFromRows(c.rows)); err != nil {
			// An imported trace ID follows from the run name and the line,
			// and deleting a run does not delete its traces, so the traces
			// of an earlier run of this name can outlive it.
			var pg *pgconn.PgError
			if c.table == "traces" && errors.As(err, &pg) && pg.Code == "23505" { // unique_violation
				return nil, fmt.Errorf("%w: the traces of an earlier import of these lines under run name %q are still stored", ErrState, r.Name)
			}
			return nil, fmt.Errorf("%s: %w", c.table, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Run(ctx, r.Name)
}

// RescoreRun creates a run that scores the answers of a sealed run again. It
// copies every member of the source, so coverage keeps the source's
// denominator, and every answer with its timings, usage and error. It writes
// no trace: the members point at the source's traces.
func (s *Store) RescoreRun(ctx context.Context, r *Run, sourceID string) (*Run, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var name, status string
	err = tx.QueryRow(ctx, `SELECT name, status FROM runs WHERE id = $1 FOR SHARE`, sourceID).Scan(&name, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("source run %s: %w", sourceID, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if status != "sealed" {
		return nil, fmt.Errorf("%w: run %q is %s, and only a sealed run can be scored again", ErrState, name, status)
	}
	if existing, err := insertRun(ctx, tx, r, 0); err != nil || existing != nil {
		return existing, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO run_members (run_id, trace_id, ordinal, cohort)
		SELECT $1, trace_id, ordinal, cohort FROM run_members WHERE run_id = $2`, r.ID, sourceID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO work (run_id, trace_id) SELECT run_id, trace_id FROM run_members WHERE run_id = $1`, r.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO answers (run_id, trace_id, status, error_class, http_status, answer,
		first_byte_ms, ttft_ms, total_ms, queue_ms, prompt_tokens, completion_tokens, created_at)
		SELECT $1, trace_id, status, error_class, http_status, answer,
		first_byte_ms, ttft_ms, total_ms, queue_ms, prompt_tokens, completion_tokens, created_at
		FROM answers WHERE run_id = $2`, r.ID, sourceID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET admitted = $2 WHERE id = $1`, r.ID, tag.RowsAffected()); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Run(ctx, r.Name)
}

// PairSizes lists the members of a run that another run could score again:
// those whose request, stable answer and candidate answer can all still be
// read.
func (s *Store) PairSizes(ctx context.Context, runID string) ([]PairSize, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT octet_length(p.request), octet_length(p.answer), octet_length(a.answer), p.expires_at
		FROM run_members m
		JOIN traces t ON t.id = m.trace_id
		JOIN trace_payloads p ON p.trace_id = t.id AND p.expires_at = t.expires_at AND p.expires_at > now()
		JOIN answers a ON a.run_id = m.run_id AND a.trace_id = m.trace_id
		WHERE m.run_id = $1 AND a.status = 'ok' AND a.answer IS NOT NULL
		ORDER BY m.ordinal`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PairSize
	for rows.Next() {
		var p PairSize
		if err := rows.Scan(&p.RequestBytes, &p.StableBytes, &p.CandidateBytes, &p.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CloseRun stops admission. Admitted members keep draining.
func (s *Store) CloseRun(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET status = 'closed', closed_at = now() WHERE name = $1 AND status = 'open'`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: run %q is not open", ErrState, name)
	}
	return s.Sweep(ctx)
}

// CancelRun stops new dispatches. Members that are being worked on right now
// finish and are accounted for; cancel cannot refund a call already made.
func (s *Store) CancelRun(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET status = 'cancelled', closed_at = coalesce(closed_at, now())
		WHERE name = $1 AND status IN ('open', 'closed')`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: run %q is not open or closed", ErrState, name)
	}
	return s.Sweep(ctx)
}

// Sweep moves runs and members along where no worker will:
//   - an open run past its deadline is closed;
//   - work that can no longer run (run cancelled or past its deadline, or the
//     payload expired) becomes an explicit terminal outcome, unless a worker
//     holds a live lease on it;
//   - a closed or cancelled run with no remaining work is sealed.
//
// A member whose candidate or judge call was dispatched and never settled is
// marked unresolved with reason unknown_dispatch and keeps its reservation.
func (s *Store) Sweep(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'closed', closed_at = now() WHERE status = 'open' AND deadline <= now()`); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		WITH dead AS (
			SELECT w.run_id, w.trace_id,
				CASE WHEN r.status = 'cancelled' THEN 'cancelled'
				     WHEN r.deadline <= now() THEN 'deadline'
				     ELSE 'payload_expired' END AS why,
				EXISTS (SELECT 1 FROM attempts a WHERE a.run_id = w.run_id AND a.trace_id = w.trace_id AND a.status = 'dispatched') AS dangling
			FROM work w
			JOIN runs r ON r.id = w.run_id
			LEFT JOIN trace_payloads p ON p.trace_id = w.trace_id
			WHERE (w.lease_expires_at IS NULL OR w.lease_expires_at < now())
			  AND (r.status = 'cancelled' OR r.deadline <= now() OR p.trace_id IS NULL OR p.expires_at <= now())
			FOR UPDATE OF w SKIP LOCKED
		), unk AS (
			UPDATE attempts a SET status = 'unknown', finished_at = now()
			FROM dead d WHERE a.run_id = d.run_id AND a.trace_id = d.trace_id AND a.status = 'dispatched'
		), upd AS (
			UPDATE run_members m SET
				outcome = CASE WHEN d.dangling THEN 'unresolved' ELSE 'not_run' END,
				reason = CASE WHEN d.dangling THEN 'unknown_dispatch' ELSE d.why END,
				finished_at = now()
			FROM dead d WHERE m.run_id = d.run_id AND m.trace_id = d.trace_id AND m.outcome IS NULL
		)
		DELETE FROM work w USING dead d WHERE w.run_id = d.run_id AND w.trace_id = d.trace_id`)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs r SET sealed_at = now(), status = CASE WHEN status = 'closed' THEN 'sealed' ELSE status END
		WHERE r.status IN ('closed', 'cancelled') AND r.sealed_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM work w WHERE w.run_id = r.id)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Candidates lists traces eligible for a replay plan. Imported traces are
// never eligible: they carry no timings, and the stable arm of a replay is
// the recorded timing.
func (s *Store) Candidates(ctx context.Context, q TraceQuery) ([]TraceMeta, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id::text, t.input_digest, t.fidelity, t.size_bucket, t.request_bytes, octet_length(p.answer), p.expires_at
		FROM traces t JOIN trace_payloads p ON p.trace_id = t.id AND p.expires_at = t.expires_at
		WHERE t.captured_at >= $1 AND t.captured_at < $2
		  AND t.stable_revision = $3 AND t.policy_revision = $4
		  AND ($5 = '' OR t.route = $5)
		  AND t.route NOT LIKE 'import/%'
		  AND ($6::boolean IS NULL OR t.stream = $6)
		  AND (t.fidelity = 'exact' OR $7)
		  AND p.expires_at > now() + $8::interval
		ORDER BY t.id`,
		q.From, q.To, q.StableRevision, q.PolicyRevision, q.Route, q.Stream, q.IncludeTransformed, q.MinRemaining)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TraceMeta
	for rows.Next() {
		var m TraceMeta
		if err := rows.Scan(&m.ID, &m.InputDigest, &m.Fidelity, &m.SizeBucket, &m.RequestBytes, &m.AnswerBytes, &m.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Claim leases the next runnable member, skipping the given runs (those at
// their concurrency or rate limit). It returns nil when nothing is runnable.
func (s *Store) Claim(ctx context.Context, owner string, lease time.Duration, skipRuns []string) (*Lease, error) {
	if skipRuns == nil {
		skipRuns = []string{}
	}
	l := &Lease{}
	err := s.pool.QueryRow(ctx, `
		WITH c AS (
			SELECT w.run_id, w.trace_id FROM work w JOIN runs r ON r.id = w.run_id
			WHERE w.due_at <= now() AND (w.lease_expires_at IS NULL OR w.lease_expires_at < now())
			  AND r.status IN ('open', 'closed') AND r.deadline > now()
			  AND NOT (w.run_id::text = ANY($3))
			ORDER BY w.due_at, w.run_id, w.trace_id
			LIMIT 1 FOR UPDATE OF w SKIP LOCKED
		)
		UPDATE work w SET lease_owner = $1, lease_token = w.lease_token + 1, lease_expires_at = now() + $2::interval
		FROM c WHERE w.run_id = c.run_id AND w.trace_id = c.trace_id
		RETURNING w.run_id::text, w.trace_id::text, w.lease_token`, owner, lease, skipRuns).Scan(&l.RunID, &l.TraceID, &l.Token)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return l, err
}

// fence locks the work row and verifies the lease is still this worker's.
func fence(ctx context.Context, tx pgx.Tx, l *Lease) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM work WHERE run_id = $1 AND trace_id = $2 AND lease_token = $3 FOR UPDATE`,
		l.RunID, l.TraceID, l.Token).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	return err
}

func (s *Store) fenced(ctx context.Context, l *Lease, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := fence(ctx, tx, l); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Renew extends a lease.
func (s *Store) Renew(ctx context.Context, l *Lease, lease time.Duration) error {
	tag, err := s.pool.Exec(ctx, `UPDATE work SET lease_expires_at = now() + $4::interval
		WHERE run_id = $1 AND trace_id = $2 AND lease_token = $3`, l.RunID, l.TraceID, l.Token, lease)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return err
}

const traceCols = `t.id::text, t.captured_at, t.expires_at, t.route, t.stable_revision, t.policy_revision, t.model, t.stream,
	t.fidelity, t.size_bucket, t.has_tools, t.request_bytes, t.input_digest, t.first_byte_ms, t.ttft_ms, t.total_ms,
	t.prompt_tokens, t.completion_tokens`

func traceDest(t *Trace) []any {
	return []any{&t.ID, &t.CapturedAt, &t.ExpiresAt, &t.Route, &t.StableRevision, &t.PolicyRevision, &t.Model, &t.Stream,
		&t.Fidelity, &t.SizeBucket, &t.HasTools, &t.RequestBytes, &t.InputDigest, &t.FirstByteMs, &t.TTFTMs, &t.TotalMs,
		&t.PromptTokens, &t.CompletionTokens}
}

const answerCols = `a.status, a.error_class, a.http_status, a.answer, a.first_byte_ms, a.ttft_ms, a.total_ms, a.queue_ms,
	a.prompt_tokens, a.completion_tokens`

// answerScan holds nullable columns for a LEFT JOINed answer.
type answerScan struct {
	status, errorClass *string
	httpStatus         *int
	answer             *string
	a                  Answer
}

func (as *answerScan) dest() []any {
	return []any{&as.status, &as.errorClass, &as.httpStatus, &as.answer, &as.a.FirstByteMs, &as.a.TTFTMs, &as.a.TotalMs,
		&as.a.QueueMs, &as.a.PromptTokens, &as.a.CompletionTokens}
}

func (as *answerScan) value() *Answer {
	if as.status == nil {
		return nil
	}
	a := as.a
	a.Status, a.ErrorClass, a.HTTPStatus = *as.status, *as.errorClass, *as.httpStatus
	if as.answer != nil {
		a.Answer = []byte(*as.answer)
	}
	return &a
}

func strBytes(p *string) []byte {
	if p == nil {
		return nil
	}
	return []byte(*p)
}

// LoadMember returns everything known about a leased member. Trace.Request is
// nil if the payload has expired.
func (s *Store) LoadMember(ctx context.Context, l *Lease) (*Member, error) {
	m := &Member{Trace: &Trace{}, Attempts: map[string]*Attempt{}}
	run, err := scanRun(s.pool.QueryRow(ctx, `SELECT `+runCols+` FROM runs r WHERE r.id = $1`, l.RunID))
	if err != nil {
		return nil, err
	}
	m.Run = run
	var req, ans *string
	var as answerScan
	dest := append([]any{&m.Cohort, &m.AdmittedAt}, traceDest(m.Trace)...)
	dest = append(dest, &req, &ans)
	dest = append(dest, as.dest()...)
	err = s.pool.QueryRow(ctx, `
		SELECT m.cohort, m.admitted_at, `+traceCols+`, p.request, p.answer, `+answerCols+`
		FROM run_members m
		JOIN traces t ON t.id = m.trace_id
		LEFT JOIN trace_payloads p ON p.trace_id = t.id AND p.expires_at = t.expires_at AND p.expires_at > now()
		LEFT JOIN answers a ON a.run_id = m.run_id AND a.trace_id = m.trace_id
		WHERE m.run_id = $1 AND m.trace_id = $2`, l.RunID, l.TraceID).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.Trace.Request, m.Trace.Answer = strBytes(req), strBytes(ans)
	m.Answer = as.value()
	rows, err := s.pool.Query(ctx, `SELECT kind, status, reserved_micro_usd, actual_micro_usd, error_class, result
		FROM attempts WHERE run_id = $1 AND trace_id = $2`, l.RunID, l.TraceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		a := &Attempt{}
		if err := rows.Scan(&a.Kind, &a.Status, &a.Reserved, &a.Actual, &a.ErrorClass, &a.Result); err != nil {
			return nil, err
		}
		m.Attempts[a.Kind] = a
	}
	return m, rows.Err()
}

// Dispatch reserves budget and records the attempt before the HTTP call is
// made. After it returns nil the call may cost money and is never resent.
func (s *Store) Dispatch(ctx context.Context, l *Lease, kind string, reserve int64) error {
	return s.fenced(ctx, l, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE runs SET reserved_micro_usd = reserved_micro_usd + $2
			WHERE id = $1 AND reserved_micro_usd + spent_micro_usd + $2 <= budget_micro_usd`, l.RunID, reserve)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrBudget
		}
		_, err = tx.Exec(ctx, `INSERT INTO attempts (run_id, trace_id, kind, status, reserved_micro_usd)
			VALUES ($1, $2, $3, 'dispatched', $4)`, l.RunID, l.TraceID, kind, reserve)
		return err
	})
}

// Settle closes a dispatched attempt. With a known actual cost the
// reservation is released and the cost booked. Without one the reservation
// stays: an ambiguous call is assumed to have cost its ceiling.
func (s *Store) Settle(ctx context.Context, l *Lease, st Settlement) error {
	return s.fenced(ctx, l, func(tx pgx.Tx) error {
		var reserved int64
		err := tx.QueryRow(ctx, `UPDATE attempts SET status = $4, actual_micro_usd = $5, finished_at = now(), error_class = $6, result = $7
			WHERE run_id = $1 AND trace_id = $2 AND kind = $3 AND status = 'dispatched' RETURNING reserved_micro_usd`,
			l.RunID, l.TraceID, st.Kind, st.Status, st.Actual, st.ErrorClass, st.Result).Scan(&reserved)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: attempt %s is not dispatched", ErrState, st.Kind)
		}
		if err != nil {
			return err
		}
		if st.Actual != nil {
			if _, err := tx.Exec(ctx, `UPDATE runs SET reserved_micro_usd = reserved_micro_usd - $2,
				spent_micro_usd = spent_micro_usd + LEAST($3::bigint, $2::bigint) WHERE id = $1`, l.RunID, reserved, *st.Actual); err != nil {
				return err
			}
		}
		if a := st.Answer; a != nil {
			var body *string
			if a.Answer != nil {
				v := string(a.Answer)
				body = &v
			}
			if _, err := tx.Exec(ctx, `INSERT INTO answers (run_id, trace_id, status, error_class, http_status, answer,
				first_byte_ms, ttft_ms, total_ms, queue_ms, prompt_tokens, completion_tokens)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
				l.RunID, l.TraceID, a.Status, a.ErrorClass, a.HTTPStatus, body, a.FirstByteMs, a.TTFTMs, a.TotalMs,
				a.QueueMs, a.PromptTokens, a.CompletionTokens); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkUnknown closes attempts a previous lease dispatched and never settled.
func (s *Store) MarkUnknown(ctx context.Context, l *Lease) error {
	return s.fenced(ctx, l, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE attempts SET status = 'unknown', finished_at = now()
			WHERE run_id = $1 AND trace_id = $2 AND status = 'dispatched'`, l.RunID, l.TraceID)
		return err
	})
}

// Finish records the member's terminal state and removes its work.
func (s *Store) Finish(ctx context.Context, l *Lease, v Verdict) error {
	return s.fenced(ctx, l, func(tx pgx.Tx) error {
		var detail *string
		if v.Detail != nil {
			d := string(v.Detail)
			detail = &d
		}
		codes := v.Codes
		if codes == nil {
			codes = []string{}
		}
		if _, err := tx.Exec(ctx, `UPDATE run_members SET outcome = $3, reason = $4, source = $5, codes = $6, detail = $7, finished_at = now()
			WHERE run_id = $1 AND trace_id = $2 AND outcome IS NULL`, l.RunID, l.TraceID, v.Outcome, v.Reason, v.Source, codes, detail); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM work WHERE run_id = $1 AND trace_id = $2`, l.RunID, l.TraceID)
		return err
	})
}

// Defer gives a leased member back to the queue to run after delay.
func (s *Store) Defer(ctx context.Context, l *Lease, delay time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE work SET due_at = now() + $4::interval, lease_expires_at = NULL
		WHERE run_id = $1 AND trace_id = $2 AND lease_token = $3`, l.RunID, l.TraceID, l.Token, delay)
	return err
}

// Members returns every member of a run with its trace metadata, answer and
// attempts. Payload text is included only when withPayloads is set and the
// payload has not expired.
func (s *Store) Members(ctx context.Context, runID string, withPayloads bool) ([]MemberRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.ordinal, m.cohort, m.admitted_at, m.outcome, m.reason, m.source, m.codes, m.detail,
			`+traceCols+`, p.request, p.answer, `+answerCols+`
		FROM run_members m
		JOIN traces t ON t.id = m.trace_id
		LEFT JOIN trace_payloads p ON $2 AND p.trace_id = t.id AND p.expires_at = t.expires_at AND p.expires_at > now()
		LEFT JOIN answers a ON a.run_id = m.run_id AND a.trace_id = m.trace_id
		WHERE m.run_id = $1 ORDER BY m.ordinal`, runID, withPayloads)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberRow
	index := map[string]int{}
	for rows.Next() {
		var (
			r        MemberRow
			detail   *string
			req, ans *string
			as       answerScan
		)
		dest := append([]any{&r.Ordinal, &r.Cohort, &r.AdmittedAt, &r.Outcome, &r.Reason, &r.Source, &r.Codes, &detail}, traceDest(&r.Trace)...)
		dest = append(dest, &req, &ans)
		dest = append(dest, as.dest()...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.TraceID = r.Trace.ID
		r.Trace.Request, r.Trace.Answer = strBytes(req), strBytes(ans)
		r.Answer = as.value()
		if !withPayloads {
			if r.Answer != nil {
				r.Answer.Answer = nil
			}
		} else {
			r.Detail = strBytes(detail)
		}
		index[r.TraceID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	arows, err := s.pool.Query(ctx, `SELECT trace_id::text, kind, status, reserved_micro_usd, actual_micro_usd, error_class, result
		FROM attempts WHERE run_id = $1`, runID)
	if err != nil {
		return nil, err
	}
	defer arows.Close()
	for arows.Next() {
		var id string
		var a Attempt
		if err := arows.Scan(&id, &a.Kind, &a.Status, &a.Reserved, &a.Actual, &a.ErrorClass, &a.Result); err != nil {
			return nil, err
		}
		if i, ok := index[id]; ok {
			out[i].Attempts = append(out[i].Attempts, a)
		}
	}
	return out, arows.Err()
}

// Snapshots returns proxy counter snapshots taken up to the given time, in
// order, for every proxy process that was alive after from.
func (s *Store) Snapshots(ctx context.Context, from, to time.Time) ([]Snapshot, error) {
	rows, err := s.pool.Query(ctx, `SELECT boot_id::text, at, started_at, counters FROM proxy_snapshots
		WHERE at <= $2 AND boot_id IN (SELECT boot_id FROM proxy_snapshots WHERE at >= $1 AND at <= $2)
		ORDER BY boot_id, at`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		var c string
		if err := rows.Scan(&sn.BootID, &sn.At, &sn.StartedAt, &c); err != nil {
			return nil, err
		}
		sn.Counters = []byte(c)
		out = append(out, sn)
	}
	return out, rows.Err()
}

func (s *Store) SaveCalibration(ctx context.Context, c *Calibration) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO calibrations (judge_endpoint, judge_model, rubric_digest, golden_digest, result)
		VALUES ($1,$2,$3,$4,$5)`, c.JudgeEndpoint, c.JudgeModel, c.RubricDigest, c.GoldenDigest, string(c.Result))
	return err
}

// LatestCalibration returns the newest calibration for exactly this judge,
// rubric and golden set, or ErrNotFound.
func (s *Store) LatestCalibration(ctx context.Context, endpoint, model, rubricDigest, goldenDigest string) (*Calibration, error) {
	c := &Calibration{JudgeEndpoint: endpoint, JudgeModel: model, RubricDigest: rubricDigest, GoldenDigest: goldenDigest}
	var result string
	err := s.pool.QueryRow(ctx, `SELECT created_at, result FROM calibrations
		WHERE judge_endpoint = $1 AND judge_model = $2 AND rubric_digest = $3 AND golden_digest = $4
		ORDER BY created_at DESC LIMIT 1`, endpoint, model, rubricDigest, goldenDigest).Scan(&c.CreatedAt, &result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	c.Result = []byte(result)
	return c, err
}

// PurgeTrace removes a trace's text everywhere: its payload, candidate
// answers, member detail and pending work. Counts stay. The purge is logged
// so it can be reapplied after a restore from backup.
func (s *Store) PurgeTrace(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := erase(ctx, tx, `$1::uuid`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO purges (trace_id) VALUES ($1) ON CONFLICT (trace_id) DO UPDATE SET at = now()`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// erase does what a purge does to each trace whose ID traces yields, a
// parameter or a subquery: it deletes the payload and the text derived from
// it, ends pending members unless a worker holds the lease, and deletes
// unleased work. A judge call's result stays: it is the parsed verdict, a
// winner and reason codes, and holds no text. It writes only rows that still
// hold something to remove, so erasing the same traces again writes nothing.
func erase(ctx context.Context, tx pgx.Tx, traces string, args ...any) error {
	for _, q := range []string{
		`DELETE FROM trace_payloads WHERE trace_id IN (` + traces + `)`,
		`UPDATE answers a SET answer = NULL FROM run_members m
			WHERE m.trace_id IN (` + traces + `) AND a.run_id = m.run_id AND a.trace_id = m.trace_id AND a.answer IS NOT NULL`,
		`UPDATE run_members SET detail = NULL WHERE detail IS NOT NULL AND trace_id IN (` + traces + `)`,
		// Each work row is locked before its member's attempts and member row,
		// the order of Sweep and of the workers' fenced writes: the other
		// order deadlocks against them. A locked row is skipped, because the
		// sweep or another purge is ending that member, or a worker is
		// claiming or writing it. As in Sweep, a call that was sent and never
		// settled may have been billed.
		`WITH dead AS (
				SELECT w.run_id, w.trace_id,
					EXISTS (SELECT 1 FROM attempts a WHERE a.run_id = w.run_id AND a.trace_id = w.trace_id AND a.status = 'dispatched') AS dangling
				FROM work w
				WHERE (w.lease_expires_at IS NULL OR w.lease_expires_at < now()) AND w.trace_id IN (` + traces + `)
				FOR UPDATE OF w SKIP LOCKED
			), unk AS (
				UPDATE attempts a SET status = 'unknown', finished_at = now()
				FROM dead d WHERE a.run_id = d.run_id AND a.trace_id = d.trace_id AND a.status = 'dispatched'
			), upd AS (
				UPDATE run_members m SET
					outcome = CASE WHEN d.dangling THEN 'unresolved' ELSE 'not_run' END,
					reason = CASE WHEN d.dangling THEN 'unknown_dispatch' ELSE 'purged' END,
					finished_at = now()
				FROM dead d WHERE m.run_id = d.run_id AND m.trace_id = d.trace_id AND m.outcome IS NULL
			)
			DELETE FROM work w USING dead d WHERE w.run_id = d.run_id AND w.trace_id = d.trace_id`,
	} {
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

// PurgedTraces returns those of the given trace IDs that were purged by hand,
// in the order given.
func (s *Store) PurgedTraces(ctx context.Context, ids []string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT i.id::text FROM unnest($1::uuid[]) WITH ORDINALITY AS i(id, n)
		JOIN purges g ON g.trace_id = i.id ORDER BY i.n`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Purged is what one cleanup pass did.
type Purged struct {
	// PartitionsDropped counts day partitions removed whole. Their rows are
	// not counted.
	PartitionsDropped int
	PartitionsCreated int
	// Rows counts expired payloads deleted one by one from the default
	// partition.
	Rows int64
}

// PurgeExpired reapplies logged purges, removes the text derived from
// expired payloads, drops the payload partitions whose day is over, keeps
// partitions ready for the days a payload captured now can expire on, deletes
// expired rows that had no day partition, then trace metadata and snapshots
// older than the aggregate retention.
func (s *Store) PurgeExpired(ctx context.Context, payloads, aggregates time.Duration) (Purged, error) {
	var p Purged
	// First: a later step can fail on its lock timeout, and Sweep would end a
	// restored purged member as payload_expired instead of purged.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return p, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := erase(ctx, tx, `SELECT trace_id FROM purges`); err != nil {
		return p, err
	}
	if err := tx.Commit(ctx); err != nil {
		return p, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE answers a SET answer = NULL FROM trace_payloads p
		WHERE a.trace_id = p.trace_id AND p.expires_at <= now() AND a.answer IS NOT NULL`); err != nil {
		return p, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE run_members m SET detail = NULL FROM trace_payloads p
		WHERE m.trace_id = p.trace_id AND p.expires_at <= now() AND m.detail IS NOT NULL`); err != nil {
		return p, err
	}
	if err := s.payloadPartitions(ctx, payloads, &p); err != nil {
		return p, err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM trace_payloads_default WHERE expires_at <= now()`)
	if err != nil {
		return p, err
	}
	p.Rows = tag.RowsAffected()
	for _, q := range []string{
		`DELETE FROM traces WHERE captured_at < now() - $1::interval`,
		`DELETE FROM proxy_snapshots WHERE at < now() - $1::interval`,
		`DELETE FROM runs WHERE sealed_at < now() - $1::interval`,
	} {
		if _, err := s.pool.Exec(ctx, q, aggregates); err != nil {
			return p, err
		}
	}
	return p, s.Sweep(ctx)
}

// payloadPartitions creates and drops day partitions. Both need a lock that
// conflicts with captures or with readers of the payload table, so the call
// gives up after a few seconds instead of queueing captures behind a long
// query. The next cleanup run tries again.
func (s *Store) payloadPartitions(ctx context.Context, payloads time.Duration, p *Purged) error {
	// A payload captured now expires at most this many days from today (UTC),
	// with a day to spare for a cleanup run that is late.
	ahead := int(payloads/(24*time.Hour)) + 2
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT created, dropped FROM shadowlane_payload_partitions($1)`, ahead).Scan(&p.PartitionsCreated, &p.PartitionsDropped); err != nil {
		return fmt.Errorf("payload partitions: %w", err)
	}
	return tx.Commit(ctx)
}
