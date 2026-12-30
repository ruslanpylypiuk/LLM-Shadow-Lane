// Package proxy is the inline reverse proxy. A client receives only the
// stable upstream's bytes or a proxy error. Capture copies bytes that are
// already flowing through into preallocated slots and never makes a request
// wait: when a slot, a byte cap or the capture pool is exhausted, the copy is
// abandoned and counted.
package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/capture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

const (
	chatPath = "/v1/chat/completions"
	maxMarks = 8192
	// maxInjectBytes bounds the request body the proxy will buffer to add
	// stream_options. Larger bodies are forwarded untouched.
	maxInjectBytes = 4 << 20
)

type slot struct {
	req, resp []byte
	marks     []chat.Mark
	raw       capture.Raw
}

// reqState follows one request through the proxy. Capture fields are guarded
// by mu because the transport may still read the request body after the
// handler has returned.
type reqState struct {
	start     time.Time
	cancel    context.CancelFunc
	idle      *time.Timer
	idleAfter time.Duration

	mu        sync.Mutex
	slot      *slot // nil when this request is not being captured
	reqEOF    bool
	respEOF   bool
	abandoned funnel.Event
	isAbandon bool
	firstByte time.Duration
	total     time.Duration
	status    int
	ctype     string
	cenc      string
}

func (st *reqState) abandon(e funnel.Event) {
	if !st.isAbandon {
		st.isAbandon, st.abandoned = true, e
	}
}

type stateKey struct{}

type Proxy struct {
	cfg      *config.Config
	rp       *httputil.ReverseProxy
	counters *funnel.Counters
	proc     *capture.Processor
	free     chan *slot
	handoff  chan *slot
	wg       sync.WaitGroup
	log      *slog.Logger
}

// New builds the proxy. proc may be nil only when capture is disabled.
func New(cfg *config.Config, proc *capture.Processor, counters *funnel.Counters, log *slog.Logger) (*Proxy, error) {
	target, err := url.Parse(cfg.Serving.Stable.BaseURL)
	if err != nil {
		return nil, err
	}
	p := &Proxy{cfg: cfg, counters: counters, proc: proc, log: log}
	if cfg.Capture.Enabled {
		if proc == nil {
			return nil, errors.New("capture is enabled but no processor was given")
		}
		n := cfg.Capture.Slots.Count
		p.free = make(chan *slot, n)
		p.handoff = make(chan *slot, n)
		for range n {
			p.free <- &slot{
				req:   make([]byte, 0, cfg.Capture.Slots.RequestBytes),
				resp:  make([]byte, 0, cfg.Capture.Slots.ResponseBytes),
				marks: make([]chat.Mark, 0, maxMarks),
			}
		}
	}
	dialer := &net.Dialer{Timeout: cfg.Serving.Timeouts.Connect.D(), KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: cfg.Serving.Timeouts.ResponseHeader.D(),
		TLSHandshakeTimeout:   cfg.Serving.Timeouts.Connect.D(),
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   512,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		// The proxy forwards bytes as they are. Asking for gzip on the
		// client's behalf would change what is captured.
		DisableCompression: true,
	}
	p.rp = &httputil.ReverseProxy{
		// Rewrite (not Director) drops inbound Forwarded and X-Forwarded-*
		// headers, so a client cannot spoof them to the upstream.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del(cfg.Capture.OptOutHeader)
		},
		Transport:     &stampTransport{base: transport},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			st, _ := resp.Request.Context().Value(stateKey{}).(*reqState)
			if st == nil {
				return nil
			}
			st.mu.Lock()
			st.firstByte = time.Since(st.start)
			st.status = resp.StatusCode
			st.ctype = resp.Header.Get("Content-Type")
			st.cenc = resp.Header.Get("Content-Encoding")
			st.mu.Unlock()
			// The idle clock starts with the response. Before that, the
			// response header timeout applies.
			st.idle = time.AfterFunc(st.idleAfter, st.cancel)
			resp.Body = &respBody{rc: resp.Body, st: st, respCap: cfg.Capture.Slots.ResponseBytes}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
				return // the client went away; there is nobody to answer
			}
			log.Warn("upstream error", "error", err.Error())
			http.Error(w, `{"error":{"message":"stable upstream unavailable","type":"shadowlane_bad_gateway"}}`, http.StatusBadGateway)
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	return p, nil
}

// stampTransport records when the request was dispatched upstream. All
// latencies are measured from this instant.
type stampTransport struct{ base http.RoundTripper }

func (t *stampTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if st, _ := r.Context().Value(stateKey{}).(*reqState); st != nil {
		st.mu.Lock()
		st.start = time.Now()
		st.mu.Unlock()
	}
	return t.base.RoundTrip(r)
}

// reqBody wraps every forwarded request body.
//
// It exists first to close a race in net/http. For a streamed response the
// server closes the incoming request body as soon as the handler writes to
// the client. The upstream transport, having sent Content-Length bytes, makes
// one more Read to check for excess data. If that Read lands after the close
// it fails, the transport treats it as a failed request write and closes the
// upstream connection, and the client's stream is cut mid-response. So once
// the declared length has been read, or EOF has been seen, reqBody answers
// EOF itself and never touches the underlying body again.
//
// When the request is being captured it also copies the bytes into the slot.
type reqBody struct {
	rc     io.ReadCloser
	st     *reqState
	left   int64 // bytes still expected; negative when the length is unknown
	done   bool
	reqCap int
}

func (b *reqBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	n, err := b.rc.Read(p)
	if b.left >= 0 {
		b.left -= int64(n)
	}
	if err == io.EOF || b.left == 0 {
		b.done = true
	}
	st := b.st
	st.mu.Lock()
	if s := st.slot; s != nil && !st.isAbandon {
		if len(s.req)+n > b.reqCap {
			st.abandon(funnel.RequestTooLarge)
		} else {
			s.req = append(s.req, p[:n]...)
		}
		if b.done {
			st.reqEOF = true
		}
	}
	st.mu.Unlock()
	return n, err
}

func (b *reqBody) Close() error { return b.rc.Close() }

// respBody copies the response into the slot with arrival marks, and enforces
// the stream idle timeout.
type respBody struct {
	rc      io.ReadCloser
	st      *reqState
	respCap int
}

func (b *respBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	st := b.st
	if st.idle != nil {
		st.idle.Reset(st.idleAfter)
	}
	st.mu.Lock()
	if s := st.slot; s != nil && !st.isAbandon {
		switch {
		case n > 0 && len(s.resp)+n > b.respCap:
			st.abandon(funnel.ResponseTooLarge)
		case n > 0 && len(s.marks) == cap(s.marks):
			st.abandon(funnel.ChunkIndexFull)
		case n > 0:
			s.resp = append(s.resp, p[:n]...)
			s.marks = append(s.marks, chat.Mark{End: len(s.resp), At: time.Since(st.start)})
		}
	}
	if err == io.EOF {
		st.respEOF = true
		st.total = time.Since(st.start)
	}
	st.mu.Unlock()
	return n, err
}

func (b *respBody) Close() error { return b.rc.Close() }

// sampled decides capture from the trace ID and the configured seed only.
// Prompt contents and client-supplied IDs never influence selection.
func sampled(seed int64, traceID string, fraction float64) bool {
	if fraction >= 1 {
		return true
	}
	if fraction <= 0 {
		return false
	}
	h := sha256.New()
	binary.Write(h, binary.BigEndian, seed) //nolint:errcheck
	h.Write([]byte(traceID))
	v := binary.BigEndian.Uint64(h.Sum(nil))
	return float64(v) < fraction*math.MaxUint64
}

// optedOut treats any value other than an explicit "false" as an opt-out: an
// ambiguous header must not result in a capture.
func optedOut(h http.Header, name string) bool {
	vals := h.Values(name)
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if strings.ToLower(strings.TrimSpace(v)) != "false" {
			return true
		}
	}
	return false
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isChat := r.Method == http.MethodPost && r.URL.Path == chatPath
	if !isChat && !*p.cfg.Serving.PassthroughOtherPaths {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	st := &reqState{start: time.Now(), cancel: cancel, idleAfter: p.cfg.Serving.Timeouts.StreamIdle.D()}
	defer func() {
		if st.idle != nil {
			st.idle.Stop()
		}
	}()
	r = r.WithContext(context.WithValue(ctx, stateKey{}, st))
	wrapBody := func() {
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &reqBody{rc: r.Body, st: st, left: r.ContentLength, reqCap: p.cfg.Capture.Slots.RequestBytes}
		}
	}
	if !isChat {
		wrapBody()
		p.rp.ServeHTTP(w, r)
		return
	}

	bucket := funnel.BucketOf(r.ContentLength)
	p.counters.Inc(funnel.Incoming, bucket)
	if p.cfg.Serving.InjectStreamUsage {
		injectStreamUsage(r)
	}
	var s *slot
	traceID := ""
	switch c := p.cfg.Capture; {
	case !c.Enabled:
		p.counters.Inc(funnel.CaptureDisabled, bucket)
	case optedOut(r.Header, c.OptOutHeader):
		p.counters.Inc(funnel.OptedOut, bucket)
	default:
		traceID = store.NewID()
		if !sampled(c.SamplingSeed, traceID, c.SampleFraction) {
			p.counters.Inc(funnel.NotSampled, bucket)
			break
		}
		p.counters.Inc(funnel.Sampled, bucket)
		select {
		case s = <-p.free:
		default:
			p.counters.Inc(funnel.SlotUnavailable, bucket)
		}
	}
	if s == nil {
		wrapBody()
		p.rp.ServeHTTP(w, r)
		return
	}

	st.slot = s
	at := time.Now()
	wrapBody()
	// ReverseProxy aborts the handler with a panic when the copy to the
	// client fails after headers were sent, so the slot is settled in a defer.
	defer p.settle(st, s, traceID, r.Header.Get("Traceparent"), at, bucket)
	p.rp.ServeHTTP(w, r)
}

// settle detaches the slot from the request and either hands it to the
// capture pool or returns it.
func (p *Proxy) settle(st *reqState, s *slot, traceID, traceparent string, at time.Time, bucket funnel.Bucket) {
	// Detach first, so a late transport read cannot touch the slot.
	st.mu.Lock()
	st.slot = nil
	ok := !st.isAbandon && st.reqEOF && st.respEOF
	ev := funnel.Partial
	if st.isAbandon {
		ev = st.abandoned
	}
	s.raw = capture.Raw{
		TraceID: traceID, At: at, Status: st.status, ContentType: st.ctype, ContentEncoding: st.cenc,
		Req: s.req, Resp: s.resp, Marks: s.marks, FirstByte: st.firstByte, Total: st.total, Bucket: bucket, TraceParent: traceparent,
	}
	st.mu.Unlock()
	if !ok {
		p.counters.Inc(ev, bucket)
		p.release(s)
		return
	}
	p.counters.Inc(funnel.HandedOff, bucket)
	// handoff has one place per slot, so this send cannot block.
	p.handoff <- s
}

func (p *Proxy) release(s *slot) {
	clear(s.req)
	clear(s.resp)
	s.req, s.resp, s.marks = s.req[:0], s.resp[:0], s.marks[:0]
	s.raw = capture.Raw{}
	p.free <- s
}

// Run starts the capture pool and blocks until ctx is done and the pool has
// drained what was already handed off.
func (p *Proxy) Run(ctx context.Context) {
	if !p.cfg.Capture.Enabled {
		<-ctx.Done()
		return
	}
	for range p.cfg.Capture.Workers {
		p.wg.Go(func() {
			for s := range p.handoff {
				// A capture in hand is finished even during shutdown; the
				// store timeout bounds how long that takes.
				p.proc.Process(context.WithoutCancel(ctx), &s.raw)
				p.release(s)
			}
		})
	}
	<-ctx.Done()
	close(p.handoff)
	p.wg.Wait()
}

// ActiveSlots reports how many capture slots are in use.
func (p *Proxy) ActiveSlots() int {
	if p.free == nil {
		return 0
	}
	return cap(p.free) - len(p.free)
}

// injectStreamUsage asks the stable upstream to report token usage on a
// stream. It is the one place the proxy changes a request, and it is opt-in:
// the client receives one extra usage chunk.
func injectStreamUsage(r *http.Request) {
	if r.ContentLength < 0 || r.ContentLength > maxInjectBytes {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInjectBytes+1))
	r.Body.Close() //nolint:errcheck
	restore := func(b []byte) {
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Del("Content-Length")
	}
	if err != nil {
		restore(body)
		return
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || string(bytes.TrimSpace(top["stream"])) != "true" {
		restore(body)
		return
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := top["stream_options"]; ok && json.Unmarshal(raw, &opts) != nil {
		restore(body)
		return
	}
	opts["include_usage"] = json.RawMessage("true")
	top["stream_options"], _ = json.Marshal(opts)
	out, err := json.Marshal(top)
	if err != nil {
		restore(body)
		return
	}
	restore(out)
}
