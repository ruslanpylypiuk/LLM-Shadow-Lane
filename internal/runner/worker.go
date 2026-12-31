package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/telemetry"
)

// Metrics has bounded labels only: no run IDs, no trace IDs.
type Metrics struct {
	Outcomes  *prometheus.CounterVec
	Calls     *prometheus.CounterVec
	Duration  *prometheus.HistogramVec
	TTFT      prometheus.Histogram
	Queue     prometheus.Histogram
	LeaseLost prometheus.Counter
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	buckets := []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120}
	m := &Metrics{
		Outcomes:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "shadowlane_member_outcomes_total", Help: "Members by terminal outcome and reason."}, []string{"outcome", "reason"}),
		Calls:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "shadowlane_inference_calls_total", Help: "Outbound inference calls by role and result."}, []string{"role", "result"}),
		Duration:  prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "shadowlane_inference_duration_seconds", Help: "Completion latency of outbound calls.", Buckets: buckets}, []string{"role"}),
		TTFT:      prometheus.NewHistogram(prometheus.HistogramOpts{Name: "shadowlane_candidate_ttft_seconds", Help: "Candidate time to first text token.", Buckets: buckets}),
		Queue:     prometheus.NewHistogram(prometheus.HistogramOpts{Name: "shadowlane_queue_delay_seconds", Help: "Time from admission to candidate dispatch.", Buckets: buckets}),
		LeaseLost: prometheus.NewCounter(prometheus.CounterOpts{Name: "shadowlane_lease_lost_total", Help: "Writes rejected because another worker took the lease."}),
	}
	reg.MustRegister(m.Outcomes, m.Calls, m.Duration, m.TTFT, m.Queue, m.LeaseLost)
	return m
}

type Worker struct {
	Store   *store.Store
	Client  *Client
	Policy  privacy.Policy
	Owner   string
	Lease   time.Duration
	Workers int
	Log     *slog.Logger
	Metrics *Metrics
	// Tracer is optional. Without it no spans are made.
	Tracer trace.Tracer

	mu   sync.Mutex
	runs map[string]*runState
}

// runState enforces one run's concurrency and request rate inside this
// process. With more than one worker replica the limits apply per replica,
// which is why the chart defaults to one.
type runState struct {
	spec     *config.Run
	inflight int
	next     time.Time
}

func ms(d time.Duration) *float64 {
	v := float64(d) / float64(time.Millisecond)
	return &v
}

// Run processes work until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	w.runs = map[string]*runState{}
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			if err := w.Store.Sweep(ctx); err != nil && ctx.Err() == nil {
				w.Log.Warn("sweep failed", "error", err.Error())
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	for range w.Workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				worked, err := w.step(ctx)
				if err != nil && ctx.Err() == nil {
					w.Log.Warn("worker step failed", "error", err.Error())
				}
				if !worked || err != nil {
					select {
					case <-ctx.Done():
					case <-time.After(500 * time.Millisecond):
					}
				}
			}
		})
	}
	wg.Wait()
}

// busyRuns lists runs that are at their concurrency limit.
func (w *Worker) busyRuns() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for id, rs := range w.runs {
		if rs.spec != nil && rs.inflight >= rs.spec.Spec.Limits.Concurrency {
			out = append(out, id)
		}
	}
	return out
}

func (w *Worker) state(runID string) *runState {
	w.mu.Lock()
	defer w.mu.Unlock()
	rs := w.runs[runID]
	if rs == nil {
		rs = &runState{}
		w.runs[runID] = rs
	}
	return rs
}

// specOf returns the run's frozen spec, parsing it once per process.
func (w *Worker) specOf(rs *runState, run *store.Run) (*config.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if rs.spec == nil {
		spec := &config.Run{}
		if err := json.Unmarshal(run.Spec, spec); err != nil {
			return nil, fmt.Errorf("run %s: frozen spec: %w", run.Name, err)
		}
		rs.spec = spec
	}
	return rs.spec, nil
}

// pace blocks until the run's request rate allows another outbound call.
func (w *Worker) pace(ctx context.Context, rs *runState) error {
	w.mu.Lock()
	interval := time.Minute / time.Duration(rs.spec.Spec.Limits.RequestsPerMinute)
	now := time.Now()
	at := rs.next
	if at.Before(now) {
		at = now
	}
	rs.next = at.Add(interval)
	w.mu.Unlock()
	if d := time.Until(at); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

func (w *Worker) step(ctx context.Context) (bool, error) {
	l, err := w.Store.Claim(ctx, w.Owner, w.Lease, w.busyRuns())
	if err != nil || l == nil {
		return false, err
	}
	// A member in hand is carried to a durable state even during shutdown:
	// abandoning it after dispatch would turn a paid call into an unknown.
	ctx = context.WithoutCancel(ctx)
	err = w.handle(ctx, l)
	if errors.Is(err, store.ErrLeaseLost) {
		w.Metrics.LeaseLost.Inc()
		return true, nil
	}
	if err != nil {
		// Give the member back instead of sitting on the lease. If a call
		// was already dispatched, the next attempt finds it unsettled and
		// records unknown_dispatch rather than sending it again.
		if derr := w.Store.Defer(ctx, l, 2*time.Second); derr != nil {
			w.Log.Warn("could not release a member after an error", "error", derr.Error())
		}
	}
	return true, err
}

func (w *Worker) handle(ctx context.Context, l *store.Lease) error {
	m, err := w.Store.LoadMember(ctx, l)
	if err != nil {
		return err
	}
	rs := w.state(l.RunID)
	spec, err := w.specOf(rs, m.Run)
	if err != nil {
		return err
	}
	// The claim could not know the run's limit before its spec was loaded,
	// and two workers can claim at once. The limit is enforced here.
	w.mu.Lock()
	over := rs.inflight >= spec.Spec.Limits.Concurrency
	if !over {
		rs.inflight++
	}
	w.mu.Unlock()
	if over {
		return w.Store.Defer(ctx, l, 200*time.Millisecond)
	}
	defer func() {
		w.mu.Lock()
		rs.inflight--
		w.mu.Unlock()
	}()
	ctx, span := telemetry.StartMember(ctx, w.Tracer, m.Run.ID, m.Run.Name, m.Trace.ID)
	defer span.End()
	err = w.process(ctx, l, rs, m, spec.Spec)
	if err != nil {
		span.SetStatus(codes.Error, "not finished")
	}
	return err
}

// durably retries a store write that records a call already made. Losing it
// to a transient database error would turn a known result into an unknown.
func durably(ctx context.Context, write func() error) error {
	var err error
	for attempt := range 4 {
		if err = write(); err == nil || errors.Is(err, store.ErrLeaseLost) || errors.Is(err, store.ErrState) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt+1) * 200 * time.Millisecond):
		}
	}
	return err
}

type judgeDetail struct {
	StableFirst bool             `json:"stableFirst"`
	First       eval.JudgeResult `json:"first"`
	Second      eval.JudgeResult `json:"second"`
}

type detail struct {
	Check eval.Check   `json:"check"`
	Judge *judgeDetail `json:"judge,omitempty"`
}

func (w *Worker) finish(ctx context.Context, l *store.Lease, v store.Verdict) error {
	if err := durably(ctx, func() error { return w.Store.Finish(ctx, l, v) }); err != nil {
		return err
	}
	w.Metrics.Outcomes.WithLabelValues(v.Outcome, v.Reason).Inc()
	telemetry.Outcome(ctx, v.Outcome, v.Reason)
	return nil
}

func endCall(span trace.Span, res Result) {
	var in, out *int
	if res.Usage != nil {
		in, out = &res.Usage.PromptTokens, &res.Usage.CompletionTokens
	}
	telemetry.EndCall(span, res.ErrClass, in, out)
}

func notRun(reason string) store.Verdict {
	return store.Verdict{Outcome: store.OutcomeNotRun, Reason: reason}
}

func unresolved(reason string) store.Verdict {
	return store.Verdict{Outcome: store.OutcomeUnresolved, Reason: reason}
}

// cost prices a finished call. It is nil when the cost is not known: a
// request was sent and the server reported no usage. A nil cost keeps the
// reservation at its ceiling.
func cost(p config.Price, res Result) *int64 {
	var v int64
	switch {
	case p == (config.Price{}) || !res.Sent:
	case res.Usage != nil:
		v = p.MicroUSD(res.Usage.PromptTokens, res.Usage.CompletionTokens)
	default:
		return nil
	}
	return &v
}

func (w *Worker) process(ctx context.Context, l *store.Lease, rs *runState, m *store.Member, spec config.RunSpec) error {
	// A call dispatched under an earlier lease and never settled may have
	// been billed. It is not sent again.
	for _, a := range m.Attempts {
		if a.Status == store.AttemptDispatched {
			if err := w.Store.MarkUnknown(ctx, l); err != nil {
				return err
			}
			return w.finish(ctx, l, unresolved("unknown_dispatch"))
		}
	}
	if m.Trace.Request == nil {
		return w.finish(ctx, l, notRun("payload_expired"))
	}
	req, _, err := chat.ParseRequest(m.Trace.Request)
	if err != nil {
		return w.finish(ctx, l, notRun("stored_request_unreadable"))
	}
	var stable chat.Answer
	if err := json.Unmarshal(m.Trace.Answer, &stable); err != nil {
		return w.finish(ctx, l, notRun("stored_answer_unreadable"))
	}

	var candidate chat.Answer
	switch {
	case m.Answer == nil && spec.AnswersGiven():
		// A rescore's frozen spec names its source's candidate endpoint. It
		// is never called: a member without an answer has nothing to score.
		return w.finish(ctx, l, notRun("no_stored_answer"))
	case m.Answer == nil:
		if !w.Client.Has(spec.Candidate.Endpoint) {
			return w.finish(ctx, l, notRun("unknown_endpoint"))
		}
		creq := CandidateRequest(req, spec.Candidate, spec.Limits.MaxOutputTokens)
		// One token is at least one byte, so the request size bounds the input.
		reserve := spec.Prices.Candidate.MicroUSD(len(chat.Marshal(creq)), spec.Limits.MaxOutputTokens)
		if err := w.pace(ctx, rs); err != nil {
			return err
		}
		if err := w.Store.Renew(ctx, l, w.Lease); err != nil {
			return err
		}
		if err := w.Store.Dispatch(ctx, l, store.KindCandidate, reserve); err != nil {
			if errors.Is(err, store.ErrBudget) {
				return w.finish(ctx, l, notRun("budget_exhausted"))
			}
			return err
		}
		queue := time.Since(m.AdmittedAt)
		cctx, span := telemetry.StartCall(ctx, "candidate", creq.Model)
		res := w.Client.Chat(cctx, spec.Candidate.Endpoint, creq)
		endCall(span, res)
		w.Metrics.Queue.Observe(queue.Seconds())
		ans := &store.Answer{Status: "ok", ErrorClass: res.ErrClass, HTTPStatus: res.HTTPStatus, QueueMs: ms(queue)}
		st := store.Settlement{Kind: store.KindCandidate, Status: store.AttemptOK, Actual: cost(spec.Prices.Candidate, res), ErrorClass: res.ErrClass, Answer: ans}
		if res.OK() {
			// The candidate's answer is sanitized before it is stored or
			// shown to a judge, exactly like the stable answer was.
			sess := w.Policy.NewSession()
			sess.Answer(&res.Answer)
			if sess.Secret() {
				res.ErrClass, ans.ErrorClass, st.ErrorClass = "secret_in_answer", "secret_in_answer", "secret_in_answer"
			}
		}
		if res.OK() {
			candidate = res.Answer
			ans.Answer = chat.Marshal(candidate)
			ans.FirstByteMs, ans.TotalMs = ms(res.FirstByte), ms(res.Total)
			if res.TTFT != nil {
				ans.TTFTMs = ms(*res.TTFT)
				w.Metrics.TTFT.Observe(res.TTFT.Seconds())
			}
			if res.Usage != nil {
				ans.PromptTokens, ans.CompletionTokens = &res.Usage.PromptTokens, &res.Usage.CompletionTokens
			}
			w.Metrics.Duration.WithLabelValues("candidate").Observe(res.Total.Seconds())
			w.Metrics.Calls.WithLabelValues("candidate", "ok").Inc()
		} else {
			ans.Status, st.Status = "failed", store.AttemptFailed
			w.Metrics.Calls.WithLabelValues("candidate", res.ErrClass).Inc()
		}
		if err := durably(ctx, func() error { return w.Store.Settle(ctx, l, st) }); err != nil {
			return err
		}
		if !res.OK() {
			return w.finish(ctx, l, store.Verdict{Outcome: store.OutcomeCandFailure, Reason: res.ErrClass})
		}
	case m.Answer.Status != "ok":
		return w.finish(ctx, l, store.Verdict{Outcome: store.OutcomeCandFailure, Reason: m.Answer.ErrorClass})
	case m.Answer.Answer == nil:
		return w.finish(ctx, l, notRun("payload_expired"))
	default:
		// Resume scoring from the committed answer without generating it again.
		if err := json.Unmarshal(m.Answer.Answer, &candidate); err != nil {
			return w.finish(ctx, l, notRun("stored_answer_unreadable"))
		}
	}

	d := detail{Check: eval.Deterministic(req, stable, candidate)}
	done := func(v store.Verdict) error {
		v.Detail, _ = json.Marshal(d)
		return w.finish(ctx, l, v)
	}
	if d.Check.Outcome != "" {
		return done(store.Verdict{Outcome: d.Check.Outcome, Reason: d.Check.Reason, Source: "deterministic", Codes: d.Check.Codes})
	}
	j := spec.Judge
	if j == nil {
		return done(unresolved("no_judge"))
	}
	if !w.Client.Has(j.Endpoint) {
		return done(unresolved("judge_unavailable"))
	}
	stableFirst := eval.StableFirst(spec.Seed, l.TraceID)
	d.Judge = &judgeDetail{StableFirst: stableFirst}
	orders := []struct {
		kind      string
		stableIsA bool
		out       *eval.JudgeResult
	}{
		{store.KindJudgeAB, stableFirst, &d.Judge.First},
		{store.KindJudgeBA, !stableFirst, &d.Judge.Second},
	}
	for _, o := range orders {
		if att := m.Attempts[o.kind]; att != nil {
			if att.Status == store.AttemptOK && att.Result != nil && json.Unmarshal([]byte(*att.Result), o.out) == nil {
				continue
			}
			return done(unresolved("judge_unavailable"))
		}
		a, b := stable, candidate
		if !o.stableIsA {
			a, b = candidate, stable
		}
		jreq := JudgeRequestFor(j, req, a, b)
		reserve := spec.Prices.Judge.MicroUSD(len(chat.Marshal(jreq)), j.MaxOutputTokens)
		if err := w.pace(ctx, rs); err != nil {
			return err
		}
		if err := w.Store.Renew(ctx, l, w.Lease); err != nil {
			return err
		}
		if err := w.Store.Dispatch(ctx, l, o.kind, reserve); err != nil {
			if errors.Is(err, store.ErrBudget) {
				return done(unresolved("budget_exhausted"))
			}
			return err
		}
		cctx, span := telemetry.StartCall(ctx, "judge", jreq.Model)
		res := w.Client.Chat(cctx, j.Endpoint, jreq)
		endCall(span, res)
		st := store.Settlement{Kind: o.kind, Status: store.AttemptOK, Actual: cost(spec.Prices.Judge, res), ErrorClass: res.ErrClass}
		if res.OK() {
			*o.out = eval.ParseJudge(res.Answer.Content, o.stableIsA)
			raw := string(chat.Marshal(o.out))
			st.Result = &raw
			w.Metrics.Duration.WithLabelValues("judge").Observe(res.Total.Seconds())
			w.Metrics.Calls.WithLabelValues("judge", "ok").Inc()
		} else {
			st.Status = store.AttemptFailed
			w.Metrics.Calls.WithLabelValues("judge", res.ErrClass).Inc()
		}
		if err := durably(ctx, func() error { return w.Store.Settle(ctx, l, st) }); err != nil {
			return err
		}
		if !res.OK() {
			return done(unresolved("judge_unavailable"))
		}
	}
	outcome, reason, codes := eval.Combine(d.Judge.First, d.Judge.Second)
	return done(store.Verdict{Outcome: outcome, Reason: reason, Source: "judge", Codes: codes})
}

// JudgeRequestFor builds one blind comparison for a run's judge.
func JudgeRequestFor(j *config.Judge, task *chat.Request, a, b chat.Answer) *chat.Request {
	return eval.JudgeRequest(j.Model, j.RubricText, task, a, b, j.MaxOutputTokens, j.StructuredOutput)
}
