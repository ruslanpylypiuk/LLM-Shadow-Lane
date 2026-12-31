package e2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

func rescoreSpec(name, source, judge string) string {
	return fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: %s}
spec:
  mode: rescore
  rescored: {run: %s}
  judge: {endpoint: %s, model: scripted}
  limits: {deadline: 10m, maxMembers: 100, concurrency: 4, requestsPerMinute: 60000, maxSpendMicroUSD: 1000000}
  prices: {revision: test-2, judge: {inputUSDPerMTok: 0.1, outputUSDPerMTok: 0.1}}
  seed: 7
`, name, source, judge)
}

// addAbstainer adds a judge endpoint that abstains on every comparison, so a
// member it judges cannot end the way the scripted judge decided it.
func (w *world) addAbstainer() *fixture.Server {
	j := fixture.NewServer(fixture.Options{Profile: "judge"})
	w.cfg.Endpoints["abstainer"] = config.Endpoint{BaseURL: serve(w.t, j), Timeout: config.Duration(10 * time.Second)}
	return j
}

// verdicts maps each member's ordinal to outcome/reason/source.
func verdicts(t *testing.T, st *store.Store, runID string) map[int]string {
	t.Helper()
	rows, err := st.Members(context.Background(), runID, false)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	for _, row := range rows {
		out[row.Ordinal] = "pending"
		if row.Outcome != nil {
			out[row.Ordinal] = *row.Outcome + "/" + row.Reason + "/" + row.Source
		}
	}
	return out
}

func candidateAttempts(t *testing.T, st *store.Store, runID string) int {
	t.Helper()
	rows, err := st.Members(context.Background(), runID, false)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, row := range rows {
		for _, a := range row.Attempts {
			if a.Kind == store.KindCandidate {
				n++
			}
		}
	}
	return n
}

// A sealed import is scored again by a judge that answers differently. The
// new run follows the new judge, the source keeps its outcomes, and neither
// model is called.
func TestRescoreOfAnImport(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	abstainer := w.addAbstainer()
	c := w.cases
	wrong := chat.Answer{Content: "something else", FinishReason: "stop"}
	data := []byte(strings.Join([]string{
		pairLine(c[0], c[0].Answer, c[0].Answer), // 1: identical, a tie without the judge
		pairLine(c[3], c[3].Answer, wrong),       // 2: the scripted judge prefers the stable answer
		pairLine(c[6], wrong, c[6].Answer),       // 3: the scripted judge prefers the candidate's
		pairLine(c[1], c[1].Answer, chat.Answer{Content: `{"order_id":"ORD-1"}`, FinishReason: "stop"}), // 4: breaks the request's JSON schema
	}, "\n"))
	src, imported, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, strings.Replace(importSpec, "import-1", "source", 1)), data)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, rescoreSpec("early", "source", "abstainer"))); !errors.Is(err, store.ErrState) || !strings.Contains(err.Error(), `run "source" is closed`) {
		t.Fatalf("a source that is not sealed: %v, want ErrState naming its status", err)
	}
	if _, _, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, rescoreSpec("orphan", "no-such-run", "abstainer"))); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a source that does not exist: %v, want ErrNotFound", err)
	}
	w.work("source")
	before := verdicts(t, w.st, src.ID)

	spec := rescoreSpec("rescore-1", "source", "abstainer")
	run, res, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, spec))
	if err != nil {
		t.Fatal(err)
	}
	// The judge, rubric and prices are the import's, so the worst case is too.
	if res.Members != 4 || res.Scorable != 4 || res.WorstCaseMicroUSD != imported.WorstCaseMicroUSD || res.EarliestExpiry == nil {
		t.Fatalf("rescored = %+v, the import's worst case was %d", res, imported.WorstCaseMicroUSD)
	}
	if run.Mode != "rescore" || run.Status != "closed" || run.Admitted != 4 || run.StableRevision != src.StableRevision || run.Route != src.Route {
		t.Fatalf("run = %+v", run)
	}
	again, res2, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, spec))
	if err != nil || res2 != nil || again.ID != run.ID || again.Admitted != 4 {
		t.Fatalf("creating the same rescore twice: %+v, %+v, %v", again, res2, err)
	}
	if _, _, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, rescoreSpec("rescore-1", "source", "judge"))); !errors.Is(err, store.ErrState) {
		t.Fatalf("a different judge under the same run name: %v, want ErrState", err)
	}
	small := rescoreSpec("rescore-small", "source", "abstainer")
	if _, _, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, strings.Replace(small, "maxSpendMicroUSD: 1000000", "maxSpendMicroUSD: 10", 1))); !errors.Is(err, plan.ErrBudget) {
		t.Fatalf("a rescore over budget: %v, want ErrBudget", err)
	}
	if _, _, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, strings.Replace(small, "maxMembers: 100", "maxMembers: 3", 1))); err == nil || !strings.Contains(err.Error(), "maxMembers") {
		t.Fatalf("a source with more members than maxMembers: %v", err)
	}
	if _, err := w.st.Run(ctx, "rescore-small"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused rescore created a run: %v", err)
	}

	w.work("rescore-1")
	if !strings.HasPrefix(before[2], "regression/") || !strings.HasPrefix(before[3], "improvement/") {
		t.Fatalf("the scripted judge did not decide lines 2 and 3 of the source: %v", before)
	}
	after := verdicts(t, w.st, run.ID)
	for line, want := range map[int]string{
		1: before[1], 4: before[4], // decided by the contract checks, which do not depend on the judge
		2: "unresolved/judge_abstained/judge", 3: "unresolved/judge_abstained/judge",
	} {
		if after[line] != want {
			t.Fatalf("line %d: %q, want %q (source %v, rescore %v)", line, after[line], want, before, after)
		}
	}
	if !strings.HasSuffix(before[1], "/deterministic") || !strings.HasSuffix(before[4], "/deterministic") {
		t.Fatalf("lines 1 and 4 of the source were not decided by the checks: %v", before)
	}
	if got := verdicts(t, w.st, src.ID); !maps.Equal(got, before) {
		t.Fatalf("the source's outcomes changed: %v, were %v", got, before)
	}
	if n := abstainer.ChatRequests(); n != 4 {
		t.Fatalf("the new judge received %d requests, want 2 orders for each of 2 pairs", n)
	}
	if n := candidateAttempts(t, w.st, run.ID); n != 0 || w.stable.ChatRequests() != 0 || w.faulty.ChatRequests() != 0 || w.fixedPeak.Load() != 0 {
		t.Fatalf("a model was called: %d candidate attempts, stable %d, faulty %d", n, w.stable.ChatRequests(), w.faulty.ChatRequests())
	}
}

// A rescore of a replay keeps the source's candidate endpoint in its frozen
// spec and calls it for no member: not for one whose answer failed, and not
// for one with no stored answer.
func TestRescoreOfAReplay(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, map[string]fixture.Fault{"c-006": fixture.FaultHTTP500, "c-008": fixture.FaultWrongText})
	w.addAbstainer()
	w.send()
	wait(t, "captures to be stored", func() bool { return w.counters.Get(funnel.Stored) == 40 })
	w.snapshot()
	from, to := w.started.Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	replay := fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: replay-src}
spec:
  mode: replay
  traffic: fixture
  source: {from: %q, to: %q, limit: 100, includeTransformed: true}
  candidate: {endpoint: faulty, model: fixture, revision: fixture-faulty}
  judge: {endpoint: judge, model: scripted}
  limits: {deadline: 10m, maxMembers: 1000, concurrency: 4, requestsPerMinute: 60000, maxOutputTokens: 256}
  prices: {revision: free}
  seed: 7
`, from, to)
	m, _, err := plan.Build(ctx, w.st, w.cfg, runSpec(t, replay))
	if err != nil {
		t.Fatal(err)
	}
	src, err := plan.Apply(ctx, w.st, w.cfg, runSpec(t, replay), m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	w.work("replay-src")

	rows, err := w.st.Members(ctx, src.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var failed, missing *store.MemberRow
	for i, row := range rows {
		switch {
		case row.Answer != nil && row.Answer.Status == "failed":
			failed = &rows[i]
		case missing == nil && row.Cohort == "primary" && row.Answer != nil:
			missing = &rows[i]
		}
	}
	if failed == nil || missing == nil {
		t.Fatal("the replay has no failed answer, or no answer to remove")
	}
	// A member can end with no answer row, as when its payload expired before
	// the candidate call. Removing one row stands in for that.
	conn, err := pgx.Connect(ctx, w.db.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DELETE FROM answers WHERE run_id = $1 AND trace_id = $2`, src.ID, missing.TraceID); err != nil {
		t.Fatal(err)
	}
	before, calls := verdicts(t, w.st, src.ID), w.faulty.ChatRequests()

	run, res, err := plan.Rescore(ctx, w.st, w.cfg, runSpec(t, rescoreSpec("rescore-replay", "replay-src", "abstainer")))
	if err != nil {
		t.Fatal(err)
	}
	if res.Members != 40 || res.Scorable != 38 || run.Admitted != 40 || run.Route != src.Route || run.StableRevision != src.StableRevision {
		t.Fatalf("rescored = %+v, run = %+v", res, run)
	}

	w.work("rescore-replay")
	after, judged := verdicts(t, w.st, run.ID), 0
	for _, row := range rows {
		want := before[row.Ordinal]
		switch {
		case row.TraceID == missing.TraceID:
			want = "not_run/no_stored_answer/"
		case row.TraceID == failed.TraceID:
			want = "candidate_failure/http_status/"
		case strings.HasSuffix(want, "/judge"):
			judged++
			want = "unresolved/judge_abstained/judge"
		}
		if after[row.Ordinal] != want {
			t.Fatalf("member %d: %q, want %q (source: %q)", row.Ordinal, after[row.Ordinal], want, before[row.Ordinal])
		}
	}
	if judged == 0 {
		t.Fatalf("the scripted judge decided no member of the source: %v", before)
	}
	if got := verdicts(t, w.st, src.ID); !maps.Equal(got, before) {
		t.Fatalf("the source's outcomes changed: %v, were %v", got, before)
	}
	if n := candidateAttempts(t, w.st, run.ID); n != 0 || w.faulty.ChatRequests() != calls {
		t.Fatalf("the source's candidate endpoint was called: %d attempts, %d requests", n, w.faulty.ChatRequests()-calls)
	}
}
