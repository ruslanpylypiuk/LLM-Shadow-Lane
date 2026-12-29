package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/capture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

type memSink struct {
	mu     sync.Mutex
	traces []*store.Trace
	block  chan struct{} // when set, StoreTrace waits for it or for ctx
	err    error
}

func (m *memSink) StoreTrace(ctx context.Context, t *store.Trace) (int, error) {
	if m.block != nil {
		select {
		case <-m.block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if m.err != nil {
		return 0, m.err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.traces = append(m.traces, t)
	return 0, nil
}

func (m *memSink) all() []*store.Trace {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*store.Trace(nil), m.traces...)
}

type env struct {
	t        *testing.T
	upstream *httptest.Server
	proxy    *httptest.Server
	sink     *memSink
	counters *funnel.Counters
	p        *Proxy
	seen     chan http.Header
	stop     func()
}

func newEnv(t *testing.T, fx fixture.Options, mutate func(*config.Config)) *env {
	t.Helper()
	e := &env{t: t, sink: &memSink{}, counters: &funnel.Counters{}, seen: make(chan http.Header, 1024)}
	fx.Profile = "model"
	if fx.Cases == nil {
		fx.Cases = fixture.Corpus(1, 20)
	}
	srv := fixture.NewServer(fx)
	e.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case e.seen <- r.Header.Clone():
		default:
		}
		srv.ServeHTTP(w, r)
	}))
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
apiVersion: shadowlane.dev/v1alpha1
kind: Config
serving:
  stable: {baseURL: %q, revision: fixture-stable}
capture: {enabled: true, sampleFraction: 1, slots: {count: 4, requestBytes: 4096, responseBytes: 16384}}
`, e.upstream.URL)))
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cfg)
	}
	proc := capture.NewProcessor(capture.Options{
		Route: "chat", StableRevision: cfg.Serving.Stable.Revision, PolicyRevision: cfg.Capture.PolicyRevision,
		Retention: time.Hour, Policy: privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn),
		StoreTimeout: 200 * time.Millisecond, BreakerThreshold: 2, BreakerCooldown: time.Minute,
	}, e.sink, e.counters)
	e.p, err = New(cfg, proc, e.counters, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.p.Run(ctx); close(done) }()
	e.proxy = httptest.NewServer(e.p)
	e.stop = sync.OnceFunc(func() {
		e.proxy.Close()
		cancel()
		<-done
		e.upstream.Close()
	})
	t.Cleanup(e.stop)
	return e
}

func (e *env) post(url string, body []byte, hdr map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, b
}

// drain stops the proxy, which finishes every capture already handed off.
func (e *env) drain() { e.stop() }

func TestByteFidelityAndCapture(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	e := newEnv(t, fixture.Options{Cases: cases}, nil)
	for _, c := range cases {
		body := chat.Marshal(c.Request)
		direct, want := e.post(e.upstream.URL, body, nil)
		viaProxy, got := e.post(e.proxy.URL, body, nil)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: body through the proxy differs from direct", c.ID)
		}
		if viaProxy.StatusCode != direct.StatusCode || viaProxy.Header.Get("Content-Type") != direct.Header.Get("Content-Type") {
			t.Fatalf("%s: status or content type differs", c.ID)
		}
	}
	e.drain()
	traces := e.sink.all()
	if len(traces) != len(cases) {
		t.Fatalf("stored %d traces, want %d; counters: %v", len(traces), len(cases), e.counters.Snapshot())
	}
	byTask := map[string]*store.Trace{}
	for _, tr := range traces {
		req, _, err := chat.ParseRequest(tr.Request)
		if err != nil {
			t.Fatal(err)
		}
		byTask[strings.SplitN(req.Messages[len(req.Messages)-1].Content.String(), ".", 2)[0]] = tr
	}
	for _, c := range cases {
		tr := byTask[strings.SplitN(c.Prompt(), ".", 2)[0]]
		if tr == nil {
			t.Fatalf("%s: no trace", c.ID)
		}
		wantFidelity := "exact"
		wantAnswer := string(chat.Marshal(c.Answer))
		if c.Kind == "pii" {
			wantFidelity = "transformed"
			if strings.Contains(string(tr.Request)+string(tr.Answer), "@example.com") {
				t.Fatalf("%s: email survived sanitization", c.ID)
			}
		} else if string(tr.Answer) != wantAnswer {
			t.Fatalf("%s: captured answer\n got %s\nwant %s", c.ID, tr.Answer, wantAnswer)
		}
		if tr.Fidelity != wantFidelity || tr.Stream != c.Request.Stream {
			t.Fatalf("%s: fidelity=%s stream=%v", c.ID, tr.Fidelity, tr.Stream)
		}
		if c.Request.Stream && len(c.Answer.ToolCalls) == 0 && tr.TTFTMs == nil {
			t.Fatalf("%s: streamed text answer without TTFT", c.ID)
		}
	}
	if got := e.counters.Get(funnel.Transformed); got != 2 {
		t.Fatalf("transformed = %d, want 2", got)
	}
}

// The first content chunk must reach the client long before the stream ends.
func TestStreamIsNotBuffered(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	c := cases[9] // a streamed text answer long enough to span many chunks
	e := newEnv(t, fixture.Options{Cases: cases, TokenInterval: 40 * time.Millisecond}, nil)
	req, _ := http.NewRequest(http.MethodPost, e.proxy.URL+"/v1/chat/completions", bytes.NewReader(chat.Marshal(c.Request)))
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	var first time.Duration
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break
		}
		if first == 0 && strings.Contains(line, `"content":"H`) {
			first = time.Since(start)
		}
	}
	total := time.Since(start)
	if first == 0 || total < 200*time.Millisecond || first > total/3 {
		t.Fatalf("first content after %v of %v: the stream was buffered", first, total)
	}
}

func TestOptOutAndHeaders(t *testing.T) {
	e := newEnv(t, fixture.Options{}, nil)
	body := chat.Marshal(fixture.Corpus(1, 20)[0].Request)
	e.post(e.proxy.URL, body, map[string]string{
		"X-Shadowlane-Opt-Out": "true", "Authorization": "Bearer client-secret-token", "X-Forwarded-For": "6.6.6.6",
	})
	h := <-e.seen
	if h.Get("X-Shadowlane-Opt-Out") != "" {
		t.Error("control header reached the upstream")
	}
	if h.Get("Authorization") != "Bearer client-secret-token" {
		t.Error("client credential must reach the stable upstream unchanged")
	}
	if strings.Contains(h.Get("X-Forwarded-For"), "6.6.6.6") {
		t.Error("spoofed forwarding header reached the upstream")
	}
	// An ambiguous value still opts out.
	e.post(e.proxy.URL, body, map[string]string{"X-Shadowlane-Opt-Out": "maybe"})
	e.post(e.proxy.URL, body, map[string]string{"Authorization": "Bearer client-secret-token"})
	e.drain()
	if n := e.counters.Get(funnel.OptedOut); n != 2 {
		t.Fatalf("opted_out = %d, want 2", n)
	}
	traces := e.sink.all()
	if len(traces) != 1 {
		t.Fatalf("stored %d traces, want 1", len(traces))
	}
	if strings.Contains(string(traces[0].Request)+string(traces[0].Answer), "client-secret-token") {
		t.Fatal("client credential was captured")
	}
}

// A store that never answers must not slow or fail a single client request.
func TestHungStoreDoesNotTouchClients(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	e := newEnv(t, fixture.Options{Cases: cases}, func(c *config.Config) { c.Capture.Workers = 1 })
	e.sink.block = make(chan struct{})
	start := time.Now()
	for i := range 40 {
		c := cases[i%len(cases)]
		resp, got := e.post(e.proxy.URL, chat.Marshal(c.Request), nil)
		if resp.StatusCode != 200 || len(got) == 0 {
			t.Fatalf("request %d failed with %d", i, resp.StatusCode)
		}
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("40 requests took %v with a hung store", d)
	}
	close(e.sink.block)
	e.drain()
	snap := e.counters
	if snap.Get(funnel.SlotUnavailable)+snap.Get(funnel.CircuitOpen)+snap.Get(funnel.StoreError) == 0 {
		t.Fatalf("expected shed or failed captures to be counted: %v", snap.Snapshot())
	}
	if got := snap.Get(funnel.Sampled); got != 40 {
		t.Fatalf("sampled = %d, want 40", got)
	}
	lost := snap.Get(funnel.SlotUnavailable) + snap.Get(funnel.CircuitOpen) + snap.Get(funnel.StoreError) +
		snap.Get(funnel.Stored) + snap.Get(funnel.Partial)
	if lost != 40 {
		t.Fatalf("every sampled request must be accounted for, got %d of 40: %v", lost, snap.Snapshot())
	}
}

func TestClientDisconnectIsPartial(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	e := newEnv(t, fixture.Options{Cases: cases, TokenInterval: 30 * time.Millisecond}, nil)
	var c fixture.Case
	for _, k := range cases {
		if k.Kind == "json" && k.Request.Stream {
			c = k
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.proxy.URL+"/v1/chat/completions", bytes.NewReader(chat.Marshal(c.Request)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	resp.Body.Read(buf) //nolint:errcheck
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for e.counters.Get(funnel.Partial) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	e.drain()
	if e.counters.Get(funnel.Partial) != 1 || len(e.sink.all()) != 0 {
		t.Fatalf("a cut stream must be counted partial and not stored: %v", e.counters.Snapshot())
	}
}

func TestLimitsAndErrors(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	e := newEnv(t, fixture.Options{Cases: cases, Faults: map[string]fixture.Fault{"c-000": fixture.FaultHTTP500}}, nil)

	// Stable errors are passed through and not stored.
	resp, _ := e.post(e.proxy.URL, chat.Marshal(cases[0].Request), nil)
	if resp.StatusCode != 500 {
		t.Fatalf("status = %d, want the upstream's 500", resp.StatusCode)
	}
	// A request over the slot cap is served and not captured.
	big := cases[3].Request
	big.Messages = append([]chat.Message{{Role: "system", Content: chat.Content{Text: strings.Repeat("x", 8000)}}}, big.Messages...)
	resp, got := e.post(e.proxy.URL, chat.Marshal(big), nil)
	if resp.StatusCode != 200 || len(got) == 0 {
		t.Fatalf("oversized request failed: %d", resp.StatusCode)
	}
	// Other paths pass through, uncaptured.
	r2, err := http.Get(e.proxy.URL + "/v1/models")
	if err != nil || r2.StatusCode != 200 {
		t.Fatalf("passthrough failed: %v %v", r2, err)
	}
	r2.Body.Close()
	// A malformed request is forwarded untouched; the upstream answers it.
	resp, _ = e.post(e.proxy.URL, []byte(`{"nope":`), nil)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want the upstream's 400", resp.StatusCode)
	}
	e.drain()
	c := e.counters
	if c.Get(funnel.StableStatus) != 2 || c.Get(funnel.RequestTooLarge) != 1 || c.Get(funnel.Incoming) != 3 || len(e.sink.all()) != 0 {
		t.Fatalf("counters: %v", c.Snapshot())
	}
}

func TestUpstreamDownIsBadGateway(t *testing.T) {
	e := newEnv(t, fixture.Options{}, nil)
	e.upstream.Close()
	resp, body := e.post(e.proxy.URL, chat.Marshal(fixture.Corpus(1, 20)[0].Request), nil)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "shadowlane_bad_gateway") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
}

func TestInjectStreamUsage(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	e := newEnv(t, fixture.Options{Cases: cases}, func(c *config.Config) { c.Serving.InjectStreamUsage = true })
	_, got := e.post(e.proxy.URL, chat.Marshal(cases[1].Request), nil)
	if !strings.Contains(string(got), `"usage"`) {
		t.Fatal("no usage chunk")
	}
	_, got = e.post(e.proxy.URL, chat.Marshal(cases[0].Request), nil)
	if strings.Contains(string(got), "stream_options") {
		t.Fatal("non-stream request was changed")
	}
	e.drain()
	for _, tr := range e.sink.all() {
		if tr.PromptTokens == nil || tr.CompletionTokens == nil {
			t.Fatalf("trace without usage: stream=%v", tr.Stream)
		}
	}
}

func TestSampling(t *testing.T) {
	n := 0
	for i := range 20000 {
		if sampled(7, fmt.Sprintf("id-%d", i), 0.2) {
			n++
		}
	}
	if n < 3700 || n > 4300 {
		t.Fatalf("sampled %d of 20000 at 0.2", n)
	}
	if sampled(7, "x", 0) || !sampled(7, "x", 1) {
		t.Fatal("0 and 1 must be exact")
	}
	if a, b := sampled(7, "abc", 0.5), sampled(7, "abc", 0.5); a != b {
		t.Fatal("sampling must be deterministic")
	}
}
