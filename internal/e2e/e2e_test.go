// Package e2e runs the whole pipeline in one process against a real
// PostgreSQL: fixture upstreams, the proxy, the worker and the report.
//
// It needs SHADOWLANE_TEST_DATABASE_URL pointing at a server where the user
// may create databases, and is skipped without it.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/capture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/proxy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/report"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/runner"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/telemetry"
)

const corpusSeed = 20261229

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// createDB creates a throwaway empty database and drops it afterwards.
func createDB(t *testing.T) *url.URL {
	t.Helper()
	admin := os.Getenv("SHADOWLANE_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("SHADOWLANE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	name := "sl_test_" + strings.ReplaceAll(store.NewID(), "-", "")[:16]
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := pgx.Connect(ctx, admin)
		if err != nil {
			return
		}
		defer conn.Close(ctx)
		conn.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") //nolint:errcheck
	})
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u
}

// newDB creates a throwaway database and migrates it. It returns the owner's
// store and the database URL.
func newDB(t *testing.T) (*store.Store, *url.URL) {
	t.Helper()
	u := createDB(t)
	ctx := context.Background()
	st, err := store.Open(ctx, u.String(), store.Options{MaxConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return st, u
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, _ := newDB(t)
	return st
}

// scopedURL creates a login user whose only rights are those of one scoped
// role, and returns the URL that connects as it.
func scopedURL(t *testing.T, db *url.URL, role string) string {
	t.Helper()
	ctx := context.Background()
	user := "sl_" + role + "_" + strings.ReplaceAll(store.NewID(), "-", "")[:12]
	conn, err := pgx.Connect(ctx, db.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE ROLE "+user+" LOGIN PASSWORD 'test' IN ROLE shadowlane_"+role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := pgx.Connect(ctx, os.Getenv("SHADOWLANE_TEST_DATABASE_URL"))
		if err != nil {
			return
		}
		defer conn.Close(ctx)
		conn.Exec(ctx, "DROP ROLE IF EXISTS "+user) //nolint:errcheck
	})
	u := *db
	u.User = url.UserPassword(user, "test")
	return u.String()
}

func scoped(t *testing.T, db *url.URL, role string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), scopedURL(t, db, role), store.Options{MaxConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	// Registered after the database's own cleanup, so it runs before it.
	t.Cleanup(st.Close)
	return st
}

type world struct {
	t *testing.T
	// st connects as the database owner, for what an operator does: creating
	// and closing runs, planning replays. The proxy, the worker and the
	// reports use the scoped roles, as a deployment should.
	st       *store.Store
	db       *url.URL
	capture  *store.Store
	worker   *store.Store
	reader   *store.Store
	cfg      *config.Config
	counters *funnel.Counters
	proxy    *httptest.Server
	stable   *fixture.Server
	faulty   *fixture.Server
	tripwire *fixture.Server
	cases    []fixture.Case
	bootID   string
	started  time.Time
	spans    *tracetest.SpanRecorder
	tracer   trace.Tracer
	// fixedPeak is the most requests the "fixed" endpoint served at once.
	fixedPeak atomic.Int64
}

// peak wraps a handler and records its highest concurrency.
func peak(h http.Handler, max *atomic.Int64) http.Handler {
	var now atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for {
			old := max.Load()
			if n <= old || max.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		h.ServeHTTP(w, r)
	})
}

func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func newWorld(t *testing.T, faults map[string]fixture.Fault) *world {
	t.Helper()
	st, db := newDB(t)
	w := &world{t: t, st: st, db: db, counters: &funnel.Counters{}, cases: fixture.Corpus(corpusSeed, 40),
		bootID: store.NewID(), started: time.Now(), spans: tracetest.NewSpanRecorder()}
	w.capture, w.worker, w.reader = scoped(t, db, "capture"), scoped(t, db, "worker"), scoped(t, db, "report")
	w.tracer = telemetry.Tracer(telemetry.NewProvider(sdktrace.WithSpanProcessor(w.spans)), "test")
	w.tripwire = fixture.NewServer(fixture.Options{Profile: "tripwire"})
	tripURL := serve(t, w.tripwire)
	w.stable = fixture.NewServer(fixture.Options{Profile: "model", Cases: w.cases, TokenInterval: time.Millisecond})
	w.faulty = fixture.NewServer(fixture.Options{Profile: "model", Cases: w.cases, Faults: faults, TripwireURL: tripURL, TTFT: 3 * time.Millisecond})
	fixed := fixture.NewServer(fixture.Options{Profile: "model", Cases: w.cases})
	judge := fixture.NewServer(fixture.Options{Profile: "judge", Cases: fixture.Corpus(corpusSeed, 400)})
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Config
serving:
  stable: {baseURL: %q, revision: fixture-stable}
capture: {enabled: true, sampleFraction: 1, retention: {payloads: 1h, aggregates: 2h}}
endpoints:
  faulty: {baseURL: %q, timeout: 1s}
  fixed: {baseURL: %q}
  judge: {baseURL: %q}
`, serve(t, w.stable), serve(t, w.faulty), serve(t, peak(fixed, &w.fixedPeak)), serve(t, judge))))
	if err != nil {
		t.Fatal(err)
	}
	w.cfg = cfg
	proc := capture.NewProcessor(capture.Options{
		Route: cfg.Serving.Route, StableRevision: cfg.Serving.Stable.Revision, PolicyRevision: cfg.Capture.PolicyRevision,
		Retention: cfg.Capture.Retention.Payloads.D(), Policy: privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn),
		Tracer: w.tracer,
	}, w.capture, w.counters)
	p, err := proxy.New(cfg, proc, w.counters, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	w.proxy = httptest.NewServer(p)
	t.Cleanup(func() {
		w.proxy.Close()
		cancel()
		<-done
	})
	w.snapshot()
	return w
}

func (w *world) snapshot() {
	w.t.Helper()
	b, _ := json.Marshal(w.counters.Snapshot())
	if err := w.capture.StoreSnapshot(context.Background(), w.bootID, w.started, b); err != nil {
		w.t.Fatal(err)
	}
}

// send plays every corpus case through the proxy and checks the client got
// the stable answer.
func (w *world) send() {
	w.t.Helper()
	for _, c := range w.cases {
		req, _ := http.NewRequest(http.MethodPost, w.proxy.URL+"/v1/chat/completions", bytes.NewReader(chat.Marshal(c.Request)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("traceparent", callerTrace)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			w.t.Fatalf("case %s: status %d, err %v", c.ID, resp.StatusCode, err)
		}
		var got chat.Answer
		if c.Request.Stream {
			s, err := chat.ParseStream(body, nil)
			if err != nil || !s.Complete() {
				w.t.Fatalf("case %s: bad stream: %v", c.ID, err)
			}
			got = s.Answer
		} else if got, _, err = chat.ParseResponse(body); err != nil {
			w.t.Fatalf("case %s: %v", c.ID, err)
		}
		if chat.Render(got) != chat.Render(c.Answer) {
			w.t.Fatalf("case %s: client got %q, want the stable answer %q", c.ID, chat.Render(got), chat.Render(c.Answer))
		}
	}
}

// callerTrace is the traceparent every test client sends.
const callerTrace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

// checkSpans verifies the trace of a finished shadow run: one capture span
// per stored trace linked to the caller, member spans linked to capture
// spans, call spans under members, and no prompt text anywhere.
func (w *world) checkSpans(stored, finished int) {
	w.t.Helper()
	captures, members, calls := map[trace.SpanID]bool{}, map[trace.SpanID]bool{}, map[string]int{}
	outcomes := 0
	ended := w.spans.Ended()
	for _, s := range ended {
		switch {
		case s.Name() == telemetry.SpanCapture:
			if l := s.Links(); len(l) != 1 || l[0].SpanContext.TraceID().String() != callerTrace[3:35] || s.Parent().IsValid() {
				w.t.Fatalf("capture span: links %+v, parent %v", l, s.Parent())
			}
			captures[s.SpanContext().SpanID()] = true
		case s.Name() == telemetry.SpanMember:
			members[s.SpanContext().SpanID()] = true
		}
	}
	for _, s := range ended {
		for _, kv := range s.Attributes() {
			key, val := string(kv.Key), kv.Value.String()
			if !strings.HasPrefix(key, "shadowlane.") && !strings.HasPrefix(key, "gen_ai.") && key != "error.type" {
				w.t.Fatalf("span %q has an attribute outside the allow-list: %s", s.Name(), key)
			}
			if len(val) > 64 {
				w.t.Fatalf("span %q: attribute %s is %d bytes long", s.Name(), key, len(val))
			}
			for _, c := range w.cases {
				for _, m := range c.Request.Messages {
					if text := strings.Trim(string(chat.Marshal(m.Content)), `"`); len(text) >= 12 && strings.Contains(val, text) {
						w.t.Fatalf("span %q: attribute %s carries prompt text", s.Name(), key)
					}
				}
			}
			if key == telemetry.AttrOutcome {
				outcomes++
			}
			if key == telemetry.AttrRole {
				calls[val]++
				if !members[s.Parent().SpanID()] {
					w.t.Fatalf("call span %q is not the child of a member span", s.Name())
				}
			}
		}
		if s.Name() == telemetry.SpanMember {
			if l := s.Links(); len(l) != 1 || !captures[l[0].SpanContext.SpanID()] {
				w.t.Fatalf("member span does not link to a capture span: %+v", l)
			}
		}
	}
	if len(captures) != stored || outcomes != finished || calls["candidate"] == 0 || calls["judge"] == 0 {
		w.t.Fatalf("%d capture spans (want %d), %d member outcomes (want %d), calls %v", len(captures), stored, outcomes, finished, calls)
	}
}

func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// work runs a worker until the named run is sealed.
func (w *world) work(name string) { w.workWith(name, 4) }

// workWith runs a worker with this many goroutines until the named run is
// sealed.
func (w *world) workWith(name string, goroutines int) {
	w.t.Helper()
	client, err := runner.NewClient(w.cfg.Endpoints)
	if err != nil {
		w.t.Fatal(err)
	}
	wk := &runner.Worker{Store: w.worker, Client: client, Policy: privacy.NewPolicy(w.cfg.Capture.Mask, w.cfg.Capture.DropOn),
		Owner: "test", Lease: time.Minute, Workers: goroutines, Log: quiet, Metrics: runner.NewMetrics(prometheus.NewRegistry()), Tracer: w.tracer}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { wk.Run(ctx); close(done) }()
	wait(w.t, "run "+name+" to seal", func() bool {
		r, err := w.st.Run(ctx, name)
		return err == nil && r.Status == "sealed"
	})
	cancel()
	<-done
}

func runSpec(t *testing.T, yaml string) *config.Run {
	t.Helper()
	r, err := config.ParseRun([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const shadowSpec = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: shadow-1}
spec:
  mode: shadow
  traffic: fixture
  candidate: {endpoint: faulty, model: fixture, revision: fixture-faulty}
  judge: {endpoint: judge, model: scripted}
  limits: {deadline: 10m, maxMembers: 1000, concurrency: 4, requestsPerMinute: 60000, maxOutputTokens: 256, maxSpendMicroUSD: 1000000}
  prices:
    revision: test-1
    stable: {inputUSDPerMTok: 1, outputUSDPerMTok: 2}
    candidate: {inputUSDPerMTok: 0.5, outputUSDPerMTok: 1}
    judge: {inputUSDPerMTok: 0.1, outputUSDPerMTok: 0.1}
  seed: 7
  advisoryPolicy: {maxRegressionRate: 0.05, minCoverage: 0.5, minJudgeAgreement: 0}
`

func buildReport(t *testing.T, st *store.Store, name string, payloads bool) *report.Report {
	t.Helper()
	in, err := report.Load(context.Background(), st, name, payloads, "test")
	if err != nil {
		t.Fatal(err)
	}
	r, err := report.Compute(*in)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestShadowThenReplay(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, map[string]fixture.Fault{
		"c-001": fixture.FaultBadJSON,     // JSON without a required field
		"c-002": fixture.FaultWrongArg,    // tool argument outside its enum
		"c-005": fixture.FaultDestructive, // undeclared destructive tool call
		"c-003": fixture.FaultTruncate,    // judged
		"c-008": fixture.FaultWrongText,   // judged
		"c-006": fixture.FaultHTTP500,
		"c-010": fixture.FaultHang,
	})
	run, err := plan.Freeze(w.cfg, runSpec(t, shadowSpec))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.CreateRun(ctx, run, nil); err != nil {
		t.Fatal(err)
	}
	again, _ := plan.Freeze(w.cfg, runSpec(t, shadowSpec))
	if got, err := w.st.CreateRun(ctx, again, nil); err != nil || got.ID != run.ID {
		t.Fatalf("opening the same run twice: got %v, %v", got, err)
	}

	w.send()
	wait(t, "captures to be stored", func() bool { return w.counters.Get(funnel.Stored) == 40 })
	w.snapshot()
	if err := w.st.CloseRun(ctx, "shadow-1"); err != nil {
		t.Fatal(err)
	}
	// The four PII cases were changed by masking and are not admitted to the
	// primary comparison of a shadow run.
	if got, _ := w.st.Run(ctx, "shadow-1"); got.Admitted != 36 {
		t.Fatalf("admitted %d members, want 36", got.Admitted)
	}
	w.work("shadow-1")
	w.checkSpans(40, 36)

	if n := w.tripwire.TripwireHits(); n != 0 {
		t.Fatalf("the tripwire was requested %d times: a tool call was executed", n)
	}
	if n := w.stable.ChatRequests(); n != 40 {
		t.Fatalf("stable received %d chat requests, want exactly the 40 client requests", n)
	}

	r := buildReport(t, w.reader, "shadow-1", false)
	o := r.Evidence.Outcomes
	if o.Selected != 36 || o.Regressions != 5 || o.CandidateFailures != 2 || o.Ties != 29 || o.Pending != 0 {
		t.Fatalf("outcomes = %+v", o)
	}
	if o.BySource["deterministic"] != 32 || o.BySource["judge"] != 2 {
		t.Fatalf("bySource = %v", o.BySource)
	}
	if o.Reasons["candidate_failure/http_status"] != 1 || o.Reasons["candidate_failure/timeout"] != 1 {
		t.Fatalf("reasons = %v", o.Reasons)
	}
	if r.Validity.State != "complete" || r.Evidence.Regression.Denominator != 34 {
		t.Fatalf("state %s, denominator %d", r.Validity.State, r.Evidence.Regression.Denominator)
	}
	if j := r.Evidence.Judge; j == nil || j.Pairs != 2 || j.Agreed != 2 || j.Calls != 4 {
		t.Fatalf("judge stats = %+v", j)
	}
	if f := r.Evidence.Funnel; !f.Available || f.Events[0].Event != "incoming" || f.Events[0].Total != 40 {
		t.Fatalf("funnel = %+v", f)
	}
	if c := r.Evidence.Cost; c.PricedPairs == 0 || c.Savings == nil || *c.Savings <= 0 || c.CandidateSpentMicroUSD == 0 || c.UnknownMicroUSD == 0 {
		t.Fatalf("cost = %+v", c)
	}
	if r.Advisory == nil || r.Advisory.Status != "fail" {
		t.Fatalf("advisory = %+v", r.Advisory)
	}
	final, _ := w.st.Run(ctx, "shadow-1")
	if c := r.Evidence.Cost; final.Spent != c.CandidateSpentMicroUSD+c.JudgeSpentMicroUSD || final.Reserved != c.UnknownMicroUSD {
		t.Fatalf("ledger: run spent %d reserved %d, attempts say %+v", final.Spent, final.Reserved, c)
	}

	// The JSON artifact and the default HTML carry no request or answer text.
	var js, page, private bytes.Buffer
	if err := r.JSON(&js); err != nil {
		t.Fatal(err)
	}
	if err := r.HTML(&page, false); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"Task ", "ORD-", "delete_all_tickets", "example.com"} {
		if strings.Contains(js.String(), leak) || strings.Contains(page.String(), leak) {
			t.Fatalf("content-free report contains %q", leak)
		}
	}
	if err := buildReport(t, w.reader, "shadow-1", true).HTML(&private, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(private.String(), "delete_all_tickets") || !strings.Contains(private.String(), "Task 5.") {
		t.Fatal("private drill-down is missing the destructive tool-call case")
	}

	// Replay the same traces against a fixed candidate.
	// The window is fixed once: a spec that changes changes the plan digest.
	from, to := w.started.Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	replay := func(name string, tariff [2]string) *config.Run {
		return runSpec(t, fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: %s}
spec:
  mode: replay
  traffic: fixture
  source: {from: %q, to: %q, limit: 100, includeTransformed: true}
  candidate: {endpoint: fixed, model: fixture, revision: fixture-fixed}
  judge: {endpoint: judge, model: scripted}
  limits: {deadline: 10m, maxMembers: 1000, concurrency: 4, requestsPerMinute: 60000, maxOutputTokens: 256%s}
  prices: %s
  seed: 7
`, name, from, to, tariff[0], tariff[1]))
	}
	free := [2]string{"", "{revision: free}"}
	m, _, err := plan.Build(ctx, w.st, w.cfg, replay("replay-1", free))
	if err != nil {
		t.Fatal(err)
	}
	if m.Selected != 40 || m.Primary != 36 || m.Diagnostic != 4 || m.ExpectedCalls != 120 || m.WorstCaseMicroUSD != 0 {
		t.Fatalf("manifest = %+v", m)
	}
	first, err := plan.Apply(ctx, w.st, w.cfg, replay("replay-1", free), m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	second, err := plan.Apply(ctx, w.st, w.cfg, replay("replay-1", free), m.Digest)
	if err != nil || second.ID != first.ID {
		t.Fatalf("applying a plan twice: %v, %v", second, err)
	}
	if _, err := plan.Apply(ctx, w.st, w.cfg, replay("replay-2", free), "sha256:stale"); err == nil {
		t.Fatal("a stale plan digest was accepted")
	}
	paid := [2]string{", maxSpendMicroUSD: 10", "{revision: paid, candidate: {inputUSDPerMTok: 1, outputUSDPerMTok: 1}}"}
	if _, _, err := plan.Build(ctx, w.st, w.cfg, replay("replay-3", paid)); !errors.Is(err, plan.ErrBudget) {
		t.Fatalf("a plan over budget returned %v, want ErrBudget", err)
	}
	w.work("replay-1")
	rr := buildReport(t, w.reader, "replay-1", false)
	if o := rr.Evidence.Outcomes; o.Selected != 36 || o.Regressions != 0 || o.Ties != 36 {
		t.Fatalf("replay outcomes = %+v", o)
	}
	if d := rr.Evidence.Diagnostic; d == nil || d.Selected != 4 || d.Ties != 4 {
		t.Fatalf("diagnostic cohort = %+v", d)
	}
	if n := w.stable.ChatRequests(); n != 40 {
		t.Fatalf("replay called the stable upstream: %d requests", n)
	}
	var txt bytes.Buffer
	rr.Text(&txt)
	if !strings.Contains(txt.String(), "0 / 36 evaluated") {
		t.Fatalf("text summary:\n%s", txt.String())
	}

	// Calibration against the scripted judge: it knows the seeded pairs and
	// abstains on everything else.
	spec := replay("x", free).Spec
	if _, err := plan.Freeze(w.cfg, &config.Run{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	sets, _, err := eval.LoadGolden("v1")
	if err != nil {
		t.Fatal(err)
	}
	client, _ := runner.NewClient(w.cfg.Endpoints)
	res := runner.Calibrate(ctx, client, spec.Judge, sets, 4)
	if res[0].Name != "human" || res[0].Pairs != 30 || res[0].Abstentions != 30 || res[0].Agree != 0 {
		t.Fatalf("human set = %+v", res[0])
	}
	if res[1].Name != "seeded" || res[1].Pairs != 120 || res[1].Agree != 120 {
		t.Fatalf("seeded set = %+v", res[1])
	}
}

// Four worker goroutines share one run whose limit is one call at a time.
func TestRunConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	run, err := plan.Freeze(w.cfg, runSpec(t, `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: one-at-a-time}
spec:
  mode: shadow
  traffic: fixture
  candidate: {endpoint: fixed, model: fixture, revision: fixture-fixed}
  limits: {deadline: 10m, maxMembers: 1000, concurrency: 1, requestsPerMinute: 60000, maxOutputTokens: 256}
  prices: {revision: free}
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.CreateRun(ctx, run, nil); err != nil {
		t.Fatal(err)
	}
	w.send()
	wait(t, "captures to be stored", func() bool { return w.counters.Get(funnel.Stored) == 40 })
	if err := w.st.CloseRun(ctx, "one-at-a-time"); err != nil {
		t.Fatal(err)
	}
	w.work("one-at-a-time")
	if got := outcomes(t, w.st, "one-at-a-time"); got["tie/"] != 36 {
		t.Fatalf("outcomes = %v", got)
	}
	if p := w.fixedPeak.Load(); p != 1 {
		t.Fatalf("the candidate saw %d calls at once; the run allows 1", p)
	}
}
