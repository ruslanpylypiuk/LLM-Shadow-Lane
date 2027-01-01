package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// responseBody is a chat completion response as another system would have
// recorded it.
func responseBody(a chat.Answer) []byte {
	msg := map[string]any{"role": "assistant", "content": a.Content}
	if len(a.ToolCalls) > 0 {
		msg["content"] = nil
		msg["tool_calls"] = a.ToolCalls
	}
	return chat.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": a.FinishReason}},
		"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 5},
	})
}

func pairLine(c fixture.Case, stable, candidate chat.Answer) string {
	return string(chat.Marshal(map[string]any{
		"request": c.Request, "stable": responseBodyRaw(stable), "candidate": responseBodyRaw(candidate),
	}))
}

type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) { return r, nil }

func responseBodyRaw(a chat.Answer) rawJSON { return rawJSON(responseBody(a)) }

const importSpec = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: import-1}
spec:
  mode: import
  traffic: fixture
  imported: {stableRevision: fixture-stable}
  candidate: {model: fixture, revision: other-system-candidate}
  judge: {endpoint: judge, model: scripted}
  limits: {deadline: 10m, maxMembers: 100, concurrency: 4, requestsPerMinute: 60000, maxSpendMicroUSD: 1000000}
  prices: {revision: test-1, judge: {inputUSDPerMTok: 0.1, outputUSDPerMTok: 0.1}}
  seed: 7
`

// Pairs from a file are sanitized, scored by the checks and the judge, and
// reported, without a call to either model.
func TestImportedPairsAreScored(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	c := w.cases
	wrong := chat.Answer{Content: "something else", FinishReason: "stop"}
	lines := []string{
		pairLine(c[0], c[0].Answer, c[0].Answer), // 1: identical text, a tie without the judge
		pairLine(c[3], c[3].Answer, wrong),       // 2: the judge prefers the stable answer
		pairLine(c[6], wrong, c[6].Answer),       // 3: the judge prefers the candidate's
		pairLine(c[1], c[1].Answer, chat.Answer{Content: `{"order_id":"ORD-1"}`, FinishReason: "stop"}), // 4: breaks the request's JSON schema
		pairLine(c[2], c[2].Answer, c[2].Answer),                                                        // 5: identical tool call
		pairLine(c[9], c[9].Answer, c[9].Answer),                                                        // 6: carries an email, so it is masked and diagnostic
		`not json`,                                                                                      // 7
		pairLine(c[8], c[8].Answer, chat.Answer{Content: "use sk-abcdefghijklmnopqrstuvwx for that", FinishReason: "stop"}),          // 8: a credential
		`{"request":` + string(chat.Marshal(c[10].Request)) + `,"stable":` + string(responseBody(c[10].Answer)) + `,"candidate":{}}`, // 9
		``,
		`{"id":"x","request":{},"stable":{},"candidate":{}}`, // 11: a field the format does not have
	}
	data := []byte(strings.Join(lines, "\n") + "\n")

	run, res, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, importSpec), data)
	if err != nil {
		t.Fatal(err)
	}
	if res.Lines != 10 || res.Primary != 5 || res.Diagnostic != 1 || run.Admitted != 6 || run.Status != "closed" || run.Mode != "import" {
		t.Fatalf("import = %+v, run = %+v", res, run)
	}
	want := []plan.Skip{{Line: 7, Reason: "malformed_line"}, {Line: 8, Reason: "secret"}, {Line: 9, Reason: "unreadable_candidate"}, {Line: 11, Reason: "malformed_line"}}
	if len(res.Skipped) != len(want) {
		t.Fatalf("skipped = %+v", res.Skipped)
	}
	for i, s := range res.Skipped {
		if s != want[i] {
			t.Fatalf("skipped[%d] = %+v, want %+v", i, s, want[i])
		}
	}
	again, res2, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, importSpec), data)
	if err != nil || res2 != nil || again.ID != run.ID {
		t.Fatalf("importing the same file twice: %v, %v, %v", again, res2, err)
	}
	if _, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, importSpec), []byte(lines[0]+"\n")); !errors.Is(err, store.ErrState) {
		t.Fatalf("a different file under the same run name returned %v, want ErrState", err)
	}
	small := strings.Replace(importSpec, "import-1", "import-small", 1)
	if _, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, strings.Replace(small, "maxSpendMicroUSD: 1000000", "maxSpendMicroUSD: 10", 1)), data); !errors.Is(err, plan.ErrBudget) {
		t.Fatalf("an import over budget returned %v, want ErrBudget", err)
	}
	if _, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, small), []byte("not json\n")); err == nil {
		t.Fatal("a file with no usable line was imported")
	}

	// Imported traces declare the deployment's own stable revision here, and
	// a replay over the same window still does not pick them up.
	from, to := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	m, _, err := plan.Build(ctx, w.st, w.cfg, runSpec(t, `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: replay-after-import}
spec:
  mode: replay
  traffic: fixture
  source: {from: "`+from+`", to: "`+to+`", limit: 100, includeTransformed: true}
  candidate: {endpoint: fixed, model: fixture, revision: fixture-fixed}
  limits: {deadline: 10m, maxMembers: 1000, requestsPerMinute: 60000, maxOutputTokens: 256}
  prices: {revision: free}
`))
	if err == nil || m.Eligible != 0 {
		t.Fatalf("a replay plan found %d imported traces (%v)", m.Eligible, err)
	}

	w.work("import-1")
	rows, err := w.st.Members(ctx, run.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	ordinals := map[int]string{}
	for _, row := range rows {
		ordinals[row.Ordinal] = *row.Outcome + "/" + row.Source + "/" + row.Cohort
		for _, a := range row.Attempts {
			if a.Kind == store.KindCandidate {
				t.Fatalf("line %d has a candidate attempt: an import must not call the candidate", row.Ordinal)
			}
		}
		if strings.Contains(string(row.Trace.Request), "example.com") || strings.Contains(string(row.Answer.Answer), "example.com") {
			t.Fatalf("line %d was stored with an unmasked email", row.Ordinal)
		}
	}
	for line, outcome := range map[int]string{
		1: "tie/deterministic/primary", 2: "regression/judge/primary", 3: "improvement/judge/primary",
		4: "regression/deterministic/primary", 5: "tie/deterministic/primary", 6: "tie/deterministic/diagnostic",
	} {
		if ordinals[line] != outcome {
			t.Fatalf("line %d: %q, want %q (all: %v)", line, ordinals[line], outcome, ordinals)
		}
	}
	if n := w.stable.ChatRequests(); n != 0 {
		t.Fatalf("the stable upstream received %d requests during an import", n)
	}
	if p := w.fixedPeak.Load(); p != 0 {
		t.Fatal("a candidate endpoint was called during an import")
	}

	r := buildReport(t, w.reader, "import-1", false)
	if o := r.Evidence.Outcomes; o.Selected != 5 || o.Regressions != 2 || o.Improvements != 1 || o.Ties != 2 || o.Pending != 0 {
		t.Fatalf("outcomes = %+v", o)
	}
	if d := r.Evidence.Diagnostic; d == nil || d.Selected != 1 || d.Ties != 1 {
		t.Fatalf("diagnostic cohort = %+v", d)
	}
	if j := r.Evidence.Judge; j == nil || j.Pairs != 2 || j.Calls != 4 {
		t.Fatalf("judge stats = %+v", j)
	}
	id := r.Identity
	if id.Mode != "import" || id.Stable.Revision != "fixture-stable" || id.Candidate.Endpoint != "" || id.Imported == nil ||
		id.Imported.Lines != 10 || id.Imported.Skipped["malformed_line"] != 2 || id.ManifestDigest == nil || *id.ManifestDigest != id.Imported.FileDigest {
		t.Fatalf("identity = %+v, imported = %+v", id, id.Imported)
	}
	if r.Evidence.Funnel.Available || r.Validity.State != "complete" {
		t.Fatalf("funnel available %v, state %s", r.Evidence.Funnel.Available, r.Validity.State)
	}
	warnings := strings.Join(r.Validity.Warnings, "\n")
	for _, want := range []string{"imported from a file", "4 of the file's 10 lines were not imported (2 malformed_line, 1 secret, 1 unreadable_candidate)"} {
		if !strings.Contains(warnings, want) {
			t.Fatalf("no warning with %q in:\n%s", want, warnings)
		}
	}
	for _, lm := range r.Evidence.Latency.Metrics {
		if lm.Pairs != 0 {
			t.Fatalf("latency metric %s has %d pairs from an import", lm.Metric, lm.Pairs)
		}
	}
	if c := r.Evidence.Cost; c.CandidateSpentMicroUSD != 0 || c.JudgeSpentMicroUSD == 0 {
		t.Fatalf("cost = %+v", c)
	}

	var js bytes.Buffer
	if err := r.JSON(&js); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(js.String(), "Task ") || strings.Contains(js.String(), "something else") {
		t.Fatal("the content-free report carries text from the imported file")
	}
	var page bytes.Buffer
	if err := r.HTML(&page, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page.String(), "The pairs were imported, so there is no capture funnel.") || strings.Contains(page.String(), "endpoint <code></code>") {
		t.Fatal("the HTML report does not describe an import: it lacks the funnel note or names an empty endpoint")
	}
	schema, err := jsonschema.NewCompiler().Compile("../../schemas/report.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(js.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("the report of an import does not match the schema: %v", err)
	}
}

// recorder passes requests to a fixture server and keeps the body of every
// chat completion request in the order it arrived.
type recorder struct {
	next   http.Handler
	mu     sync.Mutex
	bodies []string
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/chat/completions" {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.bodies = append(rec.bodies, string(b))
		rec.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	rec.next.ServeHTTP(w, r)
}

// judgedPairs is a file of one pair for each text case of the corpus. One
// answer of each pair is wrong, so the checks pass it and the judge decides.
func judgedPairs(cases []fixture.Case) []byte {
	wrong := chat.Answer{Content: "something else", FinishReason: "stop"}
	var lines []string
	for _, c := range cases {
		if c.Kind != "text" {
			continue
		}
		if len(lines)%2 == 0 {
			lines = append(lines, pairLine(c, c.Answer, wrong))
		} else {
			lines = append(lines, pairLine(c, wrong, c.Answer))
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// userPrompt is the last message of a chat completion request body.
func userPrompt(t *testing.T, body string) string {
	t.Helper()
	req, _, err := chat.ParseRequest([]byte(body))
	if err != nil || len(req.Messages) == 0 {
		t.Fatalf("a judge request that is not a chat completion request: %v", err)
	}
	return req.Messages[len(req.Messages)-1].Content.String()
}

// The same file under the same run spec, imported into two empty databases,
// sends the judge the same prompts in the same sequence.
func TestImportIsJudgedInTheSameSequence(t *testing.T) {
	ctx := context.Background()
	var sequences [2][]string
	for i := range sequences {
		w := newWorld(t, nil)
		rec := &recorder{next: fixture.NewServer(fixture.Options{Profile: "judge", Cases: w.cases})}
		w.cfg.Endpoints["recorded"] = config.Endpoint{BaseURL: serve(t, rec), Timeout: config.Duration(10 * time.Second)}
		spec := strings.NewReplacer("import-1", "same-file", "endpoint: judge", "endpoint: recorded").Replace(importSpec)
		run, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, spec), judgedPairs(w.cases))
		if err != nil {
			t.Fatal(err)
		}
		// One goroutine, as worker.concurrency defaults to, works the
		// members one at a time in the order the store hands them out.
		w.workWith("same-file", 1)
		got := verdicts(t, w.st, run.ID)
		if len(got) != 16 {
			t.Fatalf("%d members, want the 16 text cases: %v", len(got), got)
		}
		for line, v := range got {
			if want := []string{"regression/", "improvement/"}[(line-1)%2]; !strings.HasPrefix(v, want) || !strings.HasSuffix(v, "/judge") {
				t.Fatalf("line %d: %q, want a %s decided by the judge", line, v, want)
			}
		}
		sequences[i] = rec.bodies
	}
	a, b := sequences[0], sequences[1]
	if len(a) != 32 || len(b) != 32 {
		t.Fatalf("the judge received %d and %d requests, want 2 orders for each of 16 pairs", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("judge request %d of 32 differs between the two imports:\n%s\n%s", i+1, userPrompt(t, a[i]), userPrompt(t, b[i]))
		}
	}
}

// Another run name imports the same file next to the first. The same name
// again, after the run row is gone but while its traces are stored, is
// refused with a reason.
func TestImportTraceIDsFollowTheRunName(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	data := judgedPairs(w.cases)
	named := func(name string) *config.Run { return runSpec(t, strings.Replace(importSpec, "import-1", name, 1)) }
	first, _, err := plan.Import(ctx, w.st, w.cfg, named("first"), data)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := plan.Import(ctx, w.st, w.cfg, named("second"), data)
	if err != nil || second.Admitted != first.Admitted {
		t.Fatalf("the same file under another run name: %+v, %v", second, err)
	}

	conn, err := pgx.Connect(ctx, w.db.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DELETE FROM runs WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = plan.Import(ctx, w.st, w.cfg, named("first"), data)
	if !errors.Is(err, store.ErrState) || !strings.Contains(err.Error(), `the traces of an earlier import of these lines under run name "first" are still stored`) {
		t.Fatalf("importing again while the earlier traces are stored: %v, want ErrState that says so", err)
	}
	if _, err := w.st.Run(ctx, "first"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused import created a run: %v", err)
	}
}

// A purge lasts longer than the trace it names. The same line under the same
// run name gets the same trace ID, so importing it again is refused.
func TestImportRefusesAPurgedLine(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	data := judgedPairs(w.cases)
	spec := func() *config.Run { return runSpec(t, importSpec) }
	run, _, err := plan.Import(ctx, w.st, w.cfg, spec(), data)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, w.db.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var victim string
	if err := conn.QueryRow(ctx, `SELECT trace_id::text FROM run_members WHERE run_id = $1 AND ordinal = 3`, run.ID).Scan(&victim); err != nil {
		t.Fatal(err)
	}
	if err := w.st.PurgeTrace(ctx, victim); err != nil {
		t.Fatal(err)
	}
	// What retention does once the traces and the run are old enough.
	for _, q := range []string{`DELETE FROM traces WHERE route = 'import/' || $1`, `DELETE FROM runs WHERE name = $1`} {
		if _, err := conn.Exec(ctx, q, run.Name); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = plan.Import(ctx, w.st, w.cfg, spec(), data)
	if !errors.Is(err, store.ErrState) || !strings.HasSuffix(err.Error(), "stay purged under it: 3") {
		t.Fatalf("importing a purged line again: %v, want ErrState that names line 3", err)
	}
	if _, err := w.st.Run(ctx, run.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused import created a run: %v", err)
	}
}
