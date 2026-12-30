// Package telemetry holds the optional OpenTelemetry tracing: provider
// setup, the identity of capture spans, and every span and attribute name.
// The GenAI semantic conventions are still in development, so a change in
// them should touch this file only.
//
// Spans carry identifiers, counts and outcomes. They never carry prompt or
// answer text.
package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const scope = "github.com/ruslanpylypiuk/LLM-Shadow-Lane"

const (
	SpanCapture = "shadowlane.capture"
	SpanMember  = "shadowlane.member"

	attrOperation    = "gen_ai.operation.name"
	attrModel        = "gen_ai.request.model"
	attrInputTokens  = "gen_ai.usage.input_tokens"
	attrOutputTokens = "gen_ai.usage.output_tokens"
	attrErrorType    = "error.type"

	AttrTraceID       = "shadowlane.trace.id"
	AttrRunID         = "shadowlane.run.id"
	AttrRunName       = "shadowlane.run.name"
	AttrRole          = "shadowlane.role"
	AttrOutcome       = "shadowlane.outcome"
	AttrReason        = "shadowlane.reason"
	AttrCaptureResult = "shadowlane.capture.result"
	AttrAdmittedRuns  = "shadowlane.capture.admitted_runs"
	AttrRoute         = "shadowlane.route"
)

var w3c = propagation.TraceContext{}

type fixedKey struct{}

// ids gives a root span the identity found in its context, and random
// identifiers otherwise.
type ids struct{}

func (ids) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	if sc, ok := ctx.Value(fixedKey{}).(trace.SpanContext); ok {
		return sc.TraceID(), sc.SpanID()
	}
	var tid trace.TraceID
	for !tid.IsValid() {
		binary.NativeEndian.PutUint64(tid[:8], rand.Uint64())
		binary.NativeEndian.PutUint64(tid[8:], rand.Uint64())
	}
	return tid, ids{}.NewSpanID(ctx, tid)
}

func (ids) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	var sid trace.SpanID
	for !sid.IsValid() {
		binary.NativeEndian.PutUint64(sid[:], rand.Uint64())
	}
	return sid
}

// NewProvider builds a tracer provider that can give capture spans their
// derived identity.
func NewProvider(opts ...sdktrace.TracerProviderOption) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(append(opts, sdktrace.WithIDGenerator(ids{}))...)
}

// Tracer returns the tracer of a provider under this project's scope.
func Tracer(tp trace.TracerProvider, version string) trace.Tracer {
	return tp.Tracer(scope, trace.WithInstrumentationVersion(version))
}

// Enabled reports whether the environment names an OTLP endpoint for traces.
func Enabled() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Setup returns a tracer and its shutdown. Without an OTLP endpoint in the
// environment the tracer is nil and nothing is traced. With one, spans leave
// in batches over OTLP/HTTP, and a full queue drops spans instead of
// blocking the caller. The sampler, the endpoint and its headers come from
// the standard OTEL_* variables.
func Setup(ctx context.Context, service, version string) (trace.Tracer, func(context.Context) error, error) {
	if !Enabled() {
		return nil, func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, nil, err
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", service), attribute.String("service.version", version)),
		resource.WithFromEnv())
	if err != nil {
		return nil, nil, err
	}
	tp := NewProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	return Tracer(tp, version), tp.Shutdown, nil
}

// CaptureSpanContext is the identity of the capture span of one stored
// trace. It is derived from the trace ID alone, so a worker can link to the
// capture span without the store carrying span identifiers.
func CaptureSpanContext(traceID string) trace.SpanContext {
	sum := sha256.Sum256([]byte("shadowlane capture span " + traceID))
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID(sum[:16]), SpanID: trace.SpanID(sum[16:24]),
		TraceFlags: trace.FlagsSampled, Remote: true,
	})
}

// Capture records one capture as a finished root span. It links to the
// caller's span when the request carried a valid traceparent header. It does
// not join the caller's trace, so serving traces gain no spans.
func Capture(ctx context.Context, t trace.Tracer, traceID, traceparent string, at time.Time, result string, attrs ...attribute.KeyValue) {
	if t == nil {
		return
	}
	opts := []trace.SpanStartOption{
		trace.WithNewRoot(), trace.WithTimestamp(at),
		trace.WithAttributes(attribute.String(AttrTraceID, traceID), attribute.String(AttrCaptureResult, result)),
		trace.WithAttributes(attrs...),
	}
	if traceparent != "" {
		parent := trace.SpanContextFromContext(w3c.Extract(context.Background(), propagation.MapCarrier{"traceparent": traceparent}))
		if parent.IsValid() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: parent}))
		}
	}
	_, span := t.Start(context.WithValue(ctx, fixedKey{}, CaptureSpanContext(traceID)), SpanCapture, opts...)
	span.End()
}

// Model is the attribute for a model name.
func Model(name string) attribute.KeyValue { return attribute.String(attrModel, name) }

// StartMember starts the span of one attempt to carry a run member forward.
// It is a new trace that links to the member's capture span.
func StartMember(ctx context.Context, t trace.Tracer, runID, runName, traceID string) (context.Context, trace.Span) {
	if t == nil {
		return ctx, noop.Span{}
	}
	return t.Start(ctx, SpanMember, trace.WithNewRoot(),
		trace.WithLinks(trace.Link{SpanContext: CaptureSpanContext(traceID)}),
		trace.WithAttributes(attribute.String(AttrRunID, runID), attribute.String(AttrRunName, runName), attribute.String(AttrTraceID, traceID)))
}

// Outcome records a member's terminal outcome on the span in ctx.
func Outcome(ctx context.Context, outcome, reason string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(AttrOutcome, outcome), attribute.String(AttrReason, reason))
}

// StartCall starts the client span of one inference call. role is candidate
// or judge.
func StartCall(ctx context.Context, role, model string) (context.Context, trace.Span) {
	return trace.SpanFromContext(ctx).TracerProvider().Tracer(scope).Start(ctx, "chat "+model, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String(attrOperation, "chat"), Model(model), attribute.String(AttrRole, role)))
}

// EndCall closes a call span. errClass is empty on success. Token counts are
// recorded when the server reported them.
func EndCall(span trace.Span, errClass string, inputTokens, outputTokens *int) {
	if errClass != "" {
		span.SetAttributes(attribute.String(attrErrorType, errClass))
		span.SetStatus(codes.Error, errClass)
	}
	if inputTokens != nil && outputTokens != nil {
		span.SetAttributes(attribute.Int(attrInputTokens, *inputTokens), attribute.Int(attrOutputTokens, *outputTokens))
	}
	span.End()
}

// Inject writes the traceparent of the span in ctx into outbound headers.
// Without a recording span it writes nothing.
func Inject(ctx context.Context, set func(key, value string)) {
	c := propagation.MapCarrier{}
	w3c.Inject(ctx, c)
	for k, v := range c {
		set(k, v)
	}
}
