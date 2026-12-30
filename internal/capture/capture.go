// Package capture turns the raw bytes of one served request into a sanitized
// trace and writes it to the store. It runs in a fixed background pool inside
// the proxy process, never on the serving path.
package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/telemetry"
)

// Raw is what the proxy observed. Its byte slices point into a capture slot
// and are valid only until Process returns.
type Raw struct {
	TraceID         string
	At              time.Time
	Status          int
	ContentType     string
	ContentEncoding string
	Req, Resp       []byte
	Marks           []chat.Mark
	FirstByte       time.Duration
	Total           time.Duration
	Bucket          funnel.Bucket
	// TraceParent is the request's traceparent header, if any.
	TraceParent string
}

// Sink is the only thing the capture pool can do to the store.
type Sink interface {
	StoreTrace(ctx context.Context, t *store.Trace) (admitted int, err error)
}

type Options struct {
	Route          string
	StableRevision string
	PolicyRevision string
	Retention      time.Duration
	Policy         privacy.Policy
	StoreTimeout   time.Duration
	// BreakerThreshold consecutive store failures open the circuit for
	// BreakerCooldown, so a dead database costs one timeout, not one per capture.
	BreakerThreshold int
	BreakerCooldown  time.Duration
	// Tracer is optional. Without it no spans are made.
	Tracer trace.Tracer
}

type Processor struct {
	opts     Options
	sink     Sink
	counters *funnel.Counters

	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

func NewProcessor(o Options, sink Sink, c *funnel.Counters) *Processor {
	if o.StoreTimeout == 0 {
		o.StoreTimeout = 2 * time.Second
	}
	if o.BreakerThreshold == 0 {
		o.BreakerThreshold = 5
	}
	if o.BreakerCooldown == 0 {
		o.BreakerCooldown = 10 * time.Second
	}
	return &Processor{opts: o, sink: sink, counters: c}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Build parses and sanitizes a raw capture. The returned event says why a
// capture was not kept; it is funnel.Stored when a trace is returned.
func (p *Processor) Build(raw *Raw) (*store.Trace, funnel.Event) {
	if raw.Status != 200 {
		return nil, funnel.StableStatus
	}
	if enc := strings.ToLower(raw.ContentEncoding); enc != "" && enc != "identity" {
		return nil, funnel.Encoded
	}
	req, reason, err := chat.ParseRequest(raw.Req)
	if err != nil {
		return nil, funnel.MalformedRequest
	}
	if reason != "" {
		return nil, funnel.Ineligible
	}
	var (
		answer chat.Answer
		usage  *chat.Usage
		ttft   *float64
	)
	stream := strings.HasPrefix(strings.ToLower(raw.ContentType), "text/event-stream")
	if stream {
		s, err := chat.ParseStream(raw.Resp, raw.Marks)
		switch {
		case errors.Is(err, chat.ErrUnsupported):
			return nil, funnel.Ineligible
		case err != nil:
			return nil, funnel.MalformedResponse
		case !s.Complete():
			return nil, funnel.IncompleteStream
		}
		answer, usage = s.Answer, s.Usage
		if s.TTFT != nil {
			v := ms(*s.TTFT)
			ttft = &v
		}
	} else {
		answer, usage, err = chat.ParseResponse(raw.Resp)
		switch {
		case errors.Is(err, chat.ErrUnsupported):
			return nil, funnel.Ineligible
		case err != nil:
			return nil, funnel.MalformedResponse
		}
	}

	sess := p.opts.Policy.NewSession()
	sess.Request(req)
	sess.Answer(&answer)
	if sess.Secret() {
		return nil, funnel.Secret
	}
	fidelity := "exact"
	if sess.Changed() {
		fidelity = "transformed"
	}
	// The worker sets its own stream options; the client's are not part of the task.
	req.StreamOptions = nil
	reqJSON := chat.Marshal(req)
	sum := sha256.Sum256(reqJSON)

	t := &store.Trace{
		ID:             raw.TraceID,
		CapturedAt:     raw.At,
		ExpiresAt:      raw.At.Add(p.opts.Retention),
		Route:          p.opts.Route,
		StableRevision: p.opts.StableRevision,
		PolicyRevision: p.opts.PolicyRevision,
		Model:          req.Model,
		Stream:         stream,
		Fidelity:       fidelity,
		SizeBucket:     raw.Bucket.String(),
		HasTools:       len(req.Tools) > 0,
		RequestBytes:   len(raw.Req),
		InputDigest:    "sha256:" + hex.EncodeToString(sum[:]),
		FirstByteMs:    ms(raw.FirstByte),
		TTFTMs:         ttft,
		TotalMs:        ms(raw.Total),
		Request:        reqJSON,
		Answer:         chat.Marshal(answer),
	}
	if usage != nil {
		t.PromptTokens, t.CompletionTokens = &usage.PromptTokens, &usage.CompletionTokens
	}
	return t, funnel.Stored
}

func (p *Processor) circuitOpen() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.openUntil)
}

func (p *Processor) record(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		p.failures = 0
		return
	}
	p.failures++
	if p.failures >= p.opts.BreakerThreshold {
		p.openUntil = time.Now().Add(p.opts.BreakerCooldown)
		p.failures = 0
	}
}

// Process builds and stores one capture, counting whatever happens to it.
func (p *Processor) Process(ctx context.Context, raw *Raw) {
	t, ev := p.Build(raw)
	admitted := 0
	switch {
	case t == nil:
	case p.circuitOpen():
		ev = funnel.CircuitOpen
	default:
		sctx, cancel := context.WithTimeout(ctx, p.opts.StoreTimeout)
		n, err := p.sink.StoreTrace(sctx, t)
		cancel()
		p.record(err)
		ev, admitted = funnel.Stored, n
		if err != nil {
			ev = funnel.StoreError
		}
	}
	p.counters.Inc(ev, raw.Bucket)
	if ev == funnel.Stored {
		if t.Fidelity == "transformed" {
			p.counters.Inc(funnel.Transformed, raw.Bucket)
		}
		if admitted > 0 {
			p.counters.Inc(funnel.Admitted, raw.Bucket)
		}
	}
	if p.opts.Tracer != nil {
		attrs := []attribute.KeyValue{attribute.String(telemetry.AttrRoute, p.opts.Route), attribute.Int(telemetry.AttrAdmittedRuns, admitted)}
		if t != nil {
			attrs = append(attrs, telemetry.Model(t.Model))
		}
		telemetry.Capture(ctx, p.opts.Tracer, raw.TraceID, raw.TraceParent, raw.At, ev.String(), attrs...)
	}
}
