package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const (
	traceID = "6f0d1c1e-8a3b-4c5d-9e7f-001122334455"
	parent  = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
)

func recorder(opts ...sdktrace.TracerProviderOption) (trace.Tracer, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	return Tracer(NewProvider(append(opts, sdktrace.WithSpanProcessor(rec))...), "test"), rec
}

func TestCaptureSpanHasTheDerivedIdentityAndLinksToTheCaller(t *testing.T) {
	tr, rec := recorder()
	at := time.Now().Add(-time.Second)
	Capture(context.Background(), tr, traceID, parent, at, "stored")
	Capture(context.Background(), tr, traceID, "not a traceparent", at, "stored")
	spans := rec.Ended()
	if len(spans) != 2 {
		t.Fatalf("%d spans, want 2", len(spans))
	}
	want := CaptureSpanContext(traceID)
	for _, s := range spans {
		if got := s.SpanContext(); got.TraceID() != want.TraceID() || got.SpanID() != want.SpanID() {
			t.Fatalf("identity %s/%s, want %s/%s", got.TraceID(), got.SpanID(), want.TraceID(), want.SpanID())
		}
		if s.Parent().IsValid() || !s.StartTime().Equal(at) || s.Name() != SpanCapture {
			t.Fatalf("span %q: parent %v, start %v", s.Name(), s.Parent(), s.StartTime())
		}
	}
	if l := spans[0].Links(); len(l) != 1 || l[0].SpanContext.TraceID().String() != "0af7651916cd43dd8448eb211c80319c" || l[0].SpanContext.SpanID().String() != "b7ad6b7169203331" {
		t.Fatalf("links = %+v", l)
	}
	if l := spans[1].Links(); len(l) != 0 {
		t.Fatalf("a malformed header produced a link: %+v", l)
	}
}

func TestMemberLinksToCaptureAndCallsAreItsChildren(t *testing.T) {
	tr, rec := recorder()
	ctx, member := StartMember(context.Background(), tr, "run-id", "run-name", traceID)
	cctx, call := StartCall(ctx, "candidate", "m1")
	header := map[string]string{}
	Inject(cctx, func(k, v string) { header[k] = v })
	in, out := 12, 34
	EndCall(call, "timeout", &in, &out)
	Outcome(ctx, "tie", "identical")
	member.End()

	spans := rec.Ended()
	if len(spans) != 2 {
		t.Fatalf("%d spans, want 2", len(spans))
	}
	c, m := spans[0], spans[1]
	if l := m.Links(); len(l) != 1 || !l[0].SpanContext.Equal(CaptureSpanContext(traceID)) {
		t.Fatalf("member links = %+v", l)
	}
	if m.Parent().IsValid() || m.SpanContext().TraceID() == CaptureSpanContext(traceID).TraceID() {
		t.Fatal("the member span must be the root of its own trace")
	}
	if c.Parent().SpanID() != m.SpanContext().SpanID() || c.SpanKind() != trace.SpanKindClient || c.Name() != "chat m1" {
		t.Fatalf("call span %q: parent %v, kind %v", c.Name(), c.Parent().SpanID(), c.SpanKind())
	}
	if want := "00-" + c.SpanContext().TraceID().String() + "-" + c.SpanContext().SpanID().String() + "-01"; header["traceparent"] != want {
		t.Fatalf("injected %q, want %q", header["traceparent"], want)
	}
	attrs := map[string]string{}
	for _, s := range spans {
		for _, kv := range s.Attributes() {
			attrs[string(kv.Key)] = kv.Value.String()
		}
	}
	for k, want := range map[string]string{
		"gen_ai.operation.name": "chat", "gen_ai.request.model": "m1", "gen_ai.usage.input_tokens": "12", "gen_ai.usage.output_tokens": "34",
		"error.type": "timeout", AttrRole: "candidate", AttrOutcome: "tie", AttrReason: "identical", AttrRunName: "run-name",
	} {
		if attrs[k] != want {
			t.Errorf("attribute %s = %q, want %q", k, attrs[k], want)
		}
	}
}

func TestWithoutATracerNothingIsRecordedOrInjected(t *testing.T) {
	Capture(context.Background(), nil, traceID, parent, time.Now(), "stored")
	ctx, member := StartMember(context.Background(), nil, "run-id", "run-name", traceID)
	cctx, call := StartCall(ctx, "judge", "m1")
	Inject(cctx, func(k, v string) { t.Fatalf("injected %s=%s without a tracer", k, v) })
	EndCall(call, "", nil, nil)
	Outcome(ctx, "tie", "identical")
	member.End()
	if call.SpanContext().IsValid() || member.SpanContext().IsValid() {
		t.Fatal("spans exist without a tracer")
	}
}

// A ratio sampler decides from the trace ID, so derived IDs must be spread
// evenly. An ID copied from a UUID would not be: its variant bits are fixed.
func TestDerivedTraceIDsWorkWithARatioSampler(t *testing.T) {
	tr, rec := recorder(sdktrace.WithSampler(sdktrace.TraceIDRatioBased(0.25)))
	const n = 4000
	for i := range n {
		Capture(context.Background(), tr, traceID+string(rune('a'+i%26))+time.Duration(i).String(), "", time.Now(), "stored")
	}
	if got := len(rec.Ended()); got < n*20/100 || got > n*30/100 {
		t.Fatalf("a 25%% sampler recorded %d of %d capture spans", got, n)
	}
}

func TestSetupExportsOverOTLP(t *testing.T) {
	for _, tc := range []struct{ env, want string }{{"", "svc-default"}, {"svc-from-env", "svc-from-env"}} {
		var mu sync.Mutex
		var bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			if r.URL.Path == "/v1/traces" && r.Header.Get("Content-Type") == "application/x-protobuf" {
				bodies = append(bodies, b)
			}
		}))
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
		t.Setenv("OTEL_SERVICE_NAME", tc.env)
		tr, stop, err := Setup(context.Background(), "svc-default", "v")
		if err != nil || tr == nil {
			t.Fatalf("Setup = %v, %v", tr, err)
		}
		Capture(context.Background(), tr, traceID, parent, time.Now(), "stored")
		if err := stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		mu.Lock()
		if len(bodies) != 1 || !bytes.Contains(bodies[0], []byte(SpanCapture)) || !bytes.Contains(bodies[0], []byte(tc.want)) {
			t.Fatalf("OTEL_SERVICE_NAME=%q: %d trace exports, or the export lacks the span or the service name %q", tc.env, len(bodies), tc.want)
		}
		mu.Unlock()
	}
}

func TestSetupIsOffWithoutAnEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	tr, stop, err := Setup(context.Background(), "svc", "v")
	if err != nil || tr != nil || stop(context.Background()) != nil {
		t.Fatalf("Setup = %v, %v", tr, err)
	}
}
