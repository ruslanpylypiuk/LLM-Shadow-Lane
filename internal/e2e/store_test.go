package e2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// seed opens a shadow run with the given spend limit and stores n exact
// traces, which are admitted to it.
func seed(t *testing.T, st *store.Store, name string, n int, maxSpend int64) (*config.Config, []string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.Parse([]byte(`
apiVersion: shadowlane.dev/v1alpha1
kind: Config
serving:
  stable: {baseURL: "http://127.0.0.1:1", revision: s1}
endpoints:
  cand: {baseURL: "http://127.0.0.1:1"}
`))
	if err != nil {
		t.Fatal(err)
	}
	run, err := plan.Freeze(cfg, runSpec(t, fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: %s}
spec:
  mode: shadow
  candidate: {endpoint: cand, model: m, revision: c1}
  limits: {deadline: 10m, maxMembers: 1000, concurrency: 8, requestsPerMinute: 60000, maxOutputTokens: 100, maxSpendMicroUSD: %d}
  prices: {revision: p, candidate: {inputUSDPerMTok: 1, outputUSDPerMTok: 1}}
`, name, maxSpend)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, run, nil); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range fixture.Corpus(1, n) {
		tr := &store.Trace{ID: store.NewID(), CapturedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Route: "chat",
			StableRevision: "s1", PolicyRevision: "p1", Model: "m", Fidelity: "exact", SizeBucket: "lt4k", InputDigest: c.ID,
			Request: chat.Marshal(c.Request), Answer: chat.Marshal(c.Answer)}
		admitted, err := st.StoreTrace(ctx, tr)
		if err != nil || admitted != 1 {
			t.Fatalf("StoreTrace: admitted %d, err %v", admitted, err)
		}
		ids = append(ids, tr.ID)
	}
	return cfg, ids
}

func outcomes(t *testing.T, st *store.Store, name string) map[string]int {
	t.Helper()
	run, err := st.Run(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.Members(context.Background(), run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, m := range rows {
		if m.Outcome == nil {
			out["pending"]++
		} else {
			out[*m.Outcome+"/"+m.Reason]++
		}
	}
	return out
}

func TestLeaseFencing(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	seed(t, st, "r", 1, 1000)
	old, err := st.Claim(ctx, "a", 500*time.Millisecond, nil)
	if err != nil || old == nil {
		t.Fatalf("claim: %v, %v", old, err)
	}
	if l, err := st.Claim(ctx, "b", time.Minute, nil); l != nil || err != nil {
		t.Fatalf("a live lease was claimed twice: %+v, %v", l, err)
	}
	time.Sleep(600 * time.Millisecond)
	cur, err := st.Claim(ctx, "b", time.Minute, nil)
	if err != nil || cur == nil || cur.Token != old.Token+1 {
		t.Fatalf("reclaim after expiry: %+v, %v", cur, err)
	}
	// The first worker wakes up late. Nothing it writes may land.
	if err := st.Dispatch(ctx, old, store.KindCandidate, 10); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale dispatch: %v", err)
	}
	if err := st.Finish(ctx, old, store.Verdict{Outcome: store.OutcomeTie}); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale finish: %v", err)
	}
	if err := st.Renew(ctx, old, time.Minute); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale renew: %v", err)
	}
	if err := st.Dispatch(ctx, cur, store.KindCandidate, 10); err != nil {
		t.Fatal(err)
	}
	// A second dispatch of the same call is refused: at most once.
	if err := st.Dispatch(ctx, cur, store.KindCandidate, 10); err == nil {
		t.Fatal("the same call was dispatched twice")
	}
}

func TestBudgetIsNeverOverspent(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	seed(t, st, "r", 40, 100)
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				l, err := st.Claim(ctx, "w", time.Minute, nil)
				if err != nil {
					t.Error(err)
					return
				}
				if l == nil {
					return
				}
				switch err := st.Dispatch(ctx, l, store.KindCandidate, 7); {
				case err == nil:
					ok.Add(1)
					// Half the calls report usage; the others stay at the ceiling.
					st2 := store.Settlement{Kind: store.KindCandidate, Status: store.AttemptOK}
					if ok.Load()%2 == 0 {
						actual := int64(3)
						st2.Actual = &actual
					}
					if err := st.Settle(ctx, l, st2); err != nil {
						t.Error(err)
					}
					st.Finish(ctx, l, store.Verdict{Outcome: store.OutcomeTie}) //nolint:errcheck
				case errors.Is(err, store.ErrBudget):
					refused.Add(1)
					st.Finish(ctx, l, store.Verdict{Outcome: store.OutcomeNotRun, Reason: "budget_exhausted"}) //nolint:errcheck
				default:
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	run, _ := st.Run(ctx, "r")
	if run.Reserved+run.Spent > run.Budget || ok.Load()+refused.Load() != 40 || refused.Load() == 0 {
		t.Fatalf("budget %d, reserved %d, spent %d, dispatched %d, refused %d", run.Budget, run.Reserved, run.Spent, ok.Load(), refused.Load())
	}
	if run.Pending != 0 {
		t.Fatalf("%d members left pending", run.Pending)
	}
}

func TestUnknownDispatchCancelAndPurge(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	_, ids := seed(t, st, "r", 4, 1000)

	// A worker dispatches and dies. The call may have been billed.
	l, _ := st.Claim(ctx, "dead", 5*time.Millisecond, nil)
	if err := st.Dispatch(ctx, l, store.KindCandidate, 50); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	// A purge removes one waiting member's text and its work.
	var victim string
	for _, id := range ids {
		if id != l.TraceID {
			victim = id
			break
		}
	}
	if err := st.PurgeTrace(ctx, victim); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	got := outcomes(t, st, "r")
	want := map[string]int{"unresolved/unknown_dispatch": 1, "not_run/purged": 1, "not_run/cancelled": 2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("outcomes = %v, want %v", got, want)
	}
	run, _ := st.Run(ctx, "r")
	if run.Status != "cancelled" || run.SealedAt == nil || run.Reserved != 50 || run.Spent != 0 {
		t.Fatalf("run = %+v", run)
	}
	if l, _ := st.Claim(ctx, "late", time.Minute, nil); l != nil {
		t.Fatal("a cancelled run still hands out work")
	}
	rows, _ := st.Members(ctx, run.ID, true)
	for _, m := range rows {
		if m.TraceID == victim && m.Trace.Request != nil {
			t.Fatal("purged payload is still readable")
		}
	}
	if err := st.CloseRun(ctx, "r"); !errors.Is(err, store.ErrState) {
		t.Fatalf("closing a cancelled run: %v", err)
	}
}

// A worker sends a call and dies. A purge of that trace must not end the
// member as not_run: the call may have been billed.
func TestPurgeKeepsAnUnsettledCallCounted(t *testing.T) {
	for name, lease := range map[string]time.Duration{
		"the lease ran out before the purge":           5 * time.Millisecond,
		"the lease ran out before the cleanup reapply": 300 * time.Millisecond,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := newStore(t)
			seed(t, st, "r", 1, 1000)
			l, err := st.Claim(ctx, "dead", lease, nil)
			if err != nil || l == nil {
				t.Fatal(l, err)
			}
			if err := st.Dispatch(ctx, l, store.KindCandidate, 50); err != nil {
				t.Fatal(err)
			}
			if lease < 100*time.Millisecond {
				time.Sleep(4 * lease)
			}
			if err := st.PurgeTrace(ctx, l.TraceID); err != nil {
				t.Fatal(err)
			}
			if lease >= 100*time.Millisecond {
				if got := outcomes(t, st, "r"); got["pending"] != 1 {
					t.Fatalf("outcomes while the worker holds the lease = %v, want 1 pending", got)
				}
				time.Sleep(lease + 50*time.Millisecond)
				if _, err := st.PurgeExpired(ctx, time.Hour, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			if got := outcomes(t, st, "r"); got["unresolved/unknown_dispatch"] != 1 || len(got) != 1 {
				t.Errorf("outcomes = %v, want 1 unresolved/unknown_dispatch", got)
			}
			run, _ := st.Run(ctx, "r")
			rows, _ := st.Members(ctx, run.ID, false)
			if a := rows[0].Attempts; len(a) != 1 || a[0].Status != store.AttemptUnknown {
				t.Errorf("attempts = %+v, want one with status unknown", a)
			}
			if run.Reserved != 50 || run.Spent != 0 {
				t.Errorf("reserved %d, spent %d, want 50 and 0", run.Reserved, run.Spent)
			}
			if l, _ := st.Claim(ctx, "late", time.Minute, nil); l != nil {
				t.Error("the purged member is still handed out")
			}
		})
	}
}

// A purge and the sweep end the same member at the same moment. Both must
// finish: neither may be aborted as the loser of a deadlock.
func TestPurgeAndSweepEndTheSameMember(t *testing.T) {
	ctx := context.Background()
	st, u := newDB(t)
	_, ids := seed(t, st, "r", 2, 1000)
	victim := ids[0]

	// The first transaction to delete work waits for the gate before it takes
	// a work row. Any other passes. The purge goes first and the sweep runs
	// while it waits, which is the overlap that a production database gets
	// by chance.
	hold, watch := openPayloadDB(t, u.String()), openPayloadDB(t, u.String())
	for _, q := range []string{
		`CREATE FUNCTION gate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF pg_try_advisory_xact_lock(2) THEN PERFORM pg_advisory_xact_lock(1); END IF;
			RETURN NULL; END $$`,
		`CREATE TRIGGER gate BEFORE DELETE ON work FOR EACH STATEMENT EXECUTE FUNCTION gate()`,
		`SELECT pg_advisory_lock(1)`,
	} {
		if _, err := hold.conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	waiting := func() int {
		t.Helper()
		var n int
		if err := watch.conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %s", what)
			}
		}
	}
	purged, cancelled := make(chan error, 1), make(chan error, 1)
	go func() { purged <- st.PurgeTrace(ctx, victim) }()
	until("the purge waits at the gate", func() bool { return waiting() == 1 })
	go func() { cancelled <- st.CancelRun(ctx, "r") }()
	until("the sweep is done or waits for the purge", func() bool { return len(cancelled) == 1 || waiting() == 2 })
	if _, err := hold.conn.Exec(ctx, `SELECT pg_advisory_unlock(1)`); err != nil {
		t.Fatal(err)
	}
	if err := <-purged; err != nil {
		t.Errorf("purging the trace: %v", err)
	}
	if err := <-cancelled; err != nil {
		t.Errorf("cancelling the run: %v", err)
	}
	if err := st.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	got := outcomes(t, st, "r")
	if got["pending"] != 0 || got["not_run/cancelled"]+got["not_run/purged"] != 2 {
		t.Errorf("outcomes = %v, want 2 not_run, cancelled or purged", got)
	}
	if n := watch.text(`SELECT count(*)::text FROM trace_payloads WHERE trace_id = $1`, victim); n != "0" {
		t.Errorf("the purged trace has %s payload rows", n)
	}
}

func TestExpiredPayloadsAreNotRun(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	seed(t, st, "r", 2, 1000)
	tr := &store.Trace{ID: store.NewID(), CapturedAt: time.Now(), ExpiresAt: time.Now().Add(30 * time.Millisecond), Route: "chat",
		StableRevision: "s1", PolicyRevision: "p1", Model: "m", Fidelity: "exact", SizeBucket: "lt4k", InputDigest: "x",
		Request: []byte(`{}`), Answer: []byte(`{}`)}
	if n, err := st.StoreTrace(ctx, tr); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	time.Sleep(60 * time.Millisecond)
	// The payload stays on disk until its day's partition is dropped. It is
	// expired all the same, and its member must not run.
	if _, err := st.PurgeExpired(ctx, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := outcomes(t, st, "r"); got["not_run/payload_expired"] != 1 || got["pending"] != 2 {
		t.Fatalf("outcomes = %v", got)
	}
}

// Two open runs admit the same captures while workers spend from both. Every
// capture and every worker write takes locks on the runs rows, so this is
// where a lock-order mistake shows up as a deadlock.
func TestTwoOpenRunsUnderConcurrentCaptureAndWork(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	seed(t, st, "a", 0, 1_000_000)
	seed(t, st, "b", 0, 1_000_000)
	const total = 400
	var (
		wg       sync.WaitGroup
		stored   atomic.Int64
		finished atomic.Int64
		failed   atomic.Int64
		capDone  = make(chan struct{})
	)
	fail := func(what string, err error) {
		if failed.Add(1) == 1 {
			t.Errorf("%s: %v", what, err)
		}
	}
	var captures sync.WaitGroup
	for g := range 8 {
		captures.Go(func() {
			for i := range total / 8 {
				tr := &store.Trace{ID: store.NewID(), CapturedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Route: "chat",
					StableRevision: "s1", PolicyRevision: "p1", Model: "m", Fidelity: "exact", SizeBucket: "lt4k",
					InputDigest: fmt.Sprint(g, "-", i), Request: []byte(`{}`), Answer: []byte(`{}`)}
				if n, err := st.StoreTrace(ctx, tr); err != nil || n != 2 {
					fail("StoreTrace", fmt.Errorf("admitted to %d runs: %w", n, err))
					return
				}
				stored.Add(1)
			}
		})
	}
	go func() { captures.Wait(); close(capDone) }()
	for range 8 {
		wg.Go(func() {
			for failed.Load() == 0 {
				l, err := st.Claim(ctx, "w", time.Minute, nil)
				if err != nil {
					fail("Claim", err)
					return
				}
				if l == nil {
					select {
					case <-capDone:
						if finished.Load() == 2*stored.Load() {
							return
						}
					default:
					}
					time.Sleep(2 * time.Millisecond)
					continue
				}
				actual := int64(3)
				if err := st.Dispatch(ctx, l, store.KindCandidate, 9); err != nil {
					fail("Dispatch", err)
					return
				}
				if err := st.Settle(ctx, l, store.Settlement{Kind: store.KindCandidate, Status: store.AttemptOK, Actual: &actual}); err != nil {
					fail("Settle", err)
					return
				}
				if err := st.Finish(ctx, l, store.Verdict{Outcome: store.OutcomeTie}); err != nil {
					fail("Finish", err)
					return
				}
				finished.Add(1)
			}
		})
	}
	wg.Wait()
	<-capDone
	for _, name := range []string{"a", "b"} {
		run, err := st.Run(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if run.Admitted != total || run.Pending != 0 || run.Spent != 3*total || run.Reserved != 0 {
			t.Fatalf("run %s: admitted %d, pending %d, spent %d, reserved %d", name, run.Admitted, run.Pending, run.Spent, run.Reserved)
		}
	}
}
