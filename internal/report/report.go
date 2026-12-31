// Package report turns a run's stored results into the shadowlane.report/v1
// evidence document. The JSON is content-free: it holds counts, timings and
// random trace IDs, never request or answer text.
package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

const (
	Schema     = "shadowlane.report/v1"
	confidence = 0.95
	resamples  = 2000
)

type Report struct {
	Schema      string     `json:"schema"`
	GeneratedAt time.Time  `json:"generatedAt"`
	Identity    Identity   `json:"identity"`
	Provenance  Provenance `json:"provenance"`
	Evidence    Evidence   `json:"evidence"`
	Validity    Validity   `json:"validity"`
	Advisory    *Advisory  `json:"advisory,omitempty"`
	Cases       []Case     `json:"cases"`
}

type Arm struct {
	Endpoint string `json:"endpoint,omitempty"`
	Model    string `json:"model,omitempty"`
	Revision string `json:"revision"`
	// RevisionStatus is "declared": shadowlane records what the operator
	// said is deployed and does not verify it.
	RevisionStatus string `json:"revisionStatus"`
}

type Identity struct {
	RunID          string         `json:"runId"`
	Name           string         `json:"name"`
	Mode           string         `json:"mode"`
	Status         string         `json:"status"`
	CreatedAt      time.Time      `json:"createdAt"`
	ClosedAt       *time.Time     `json:"closedAt"`
	SealedAt       *time.Time     `json:"sealedAt"`
	Deadline       time.Time      `json:"deadline"`
	Source         *config.Source `json:"source"`
	Stable         Arm            `json:"stable"`
	Candidate      Arm            `json:"candidate"`
	SpecDigest     string         `json:"specDigest"`
	ManifestDigest *string        `json:"manifestDigest"`
	// CohortDigest covers the ordered member trace IDs.
	CohortDigest string `json:"cohortDigest"`
	// Imported is set for an import run: the file the pairs came from and
	// how many of its lines were left out.
	Imported *config.Imported `json:"imported,omitempty"`
	// Rescored is set for a rescore run: the run whose answers it scored
	// again.
	Rescored *config.Rescored `json:"rescored,omitempty"`
}

type JudgeIdentity struct {
	Endpoint        string `json:"endpoint"`
	Model           string `json:"model"`
	Rubric          string `json:"rubric"`
	RubricDigest    string `json:"rubricDigest"`
	GoldenSet       string `json:"goldenSet"`
	GoldenDigest    string `json:"goldenDigest"`
	MaxOutputTokens int    `json:"maxOutputTokens"`
}

type Provenance struct {
	Build          string           `json:"build"`
	Traffic        string           `json:"traffic"`
	Route          string           `json:"route"`
	PolicyRevision string           `json:"policyRevision"`
	Treatment      config.Treatment `json:"treatment"`
	Seed           int64            `json:"seed"`
	Scoring        string           `json:"scoring"`
	Judge          *JudgeIdentity   `json:"judge"`
	Prices         config.Prices    `json:"prices"`
	Limits         config.Limits    `json:"limits"`
}

// Rate is k of n with a Wilson interval. The rate and bounds are null when n is zero.
type Rate struct {
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	Rate        *float64 `json:"rate"`
	CILow       *float64 `json:"ciLow"`
	CIHigh      *float64 `json:"ciHigh"`
}

func fp(v float64) *float64 { return &v }

func rate(k, n int) Rate {
	r := Rate{Numerator: k, Denominator: n}
	if lo, hi, ok := eval.Wilson(k, n, confidence); ok {
		r.Rate, r.CILow, r.CIHigh = fp(float64(k)/float64(n)), &lo, &hi
	}
	return r
}

type Funnel struct {
	// Available is false when no proxy snapshot covers the window.
	Available bool      `json:"available"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Proxies   int       `json:"proxies"`
	// Events maps event to size bucket to count, in funnel order.
	Events []FunnelEvent `json:"events"`
	Note   string        `json:"note"`
}

type FunnelEvent struct {
	Event    string           `json:"event"`
	Total    int64            `json:"total"`
	BySizeKB map[string]int64 `json:"bySizeBucket"`
}

type Outcomes struct {
	Selected          int            `json:"selected"`
	Regressions       int            `json:"regressions"`
	Improvements      int            `json:"improvements"`
	Ties              int            `json:"ties"`
	Unresolved        int            `json:"unresolved"`
	CandidateFailures int            `json:"candidateFailures"`
	NotRun            int            `json:"notRun"`
	Pending           int            `json:"pending"`
	Reasons           map[string]int `json:"reasons"`
	// BySource splits evaluated pairs by what decided them.
	BySource        map[string]int `json:"bySource"`
	RegressionCodes map[string]int `json:"regressionCodes"`
}

func (o Outcomes) Evaluated() int { return o.Regressions + o.Improvements + o.Ties }

type Direction struct {
	Regressions  int      `json:"regressions"`
	Improvements int      `json:"improvements"`
	PValue       *float64 `json:"pValue"`
	Method       string   `json:"method"`
}

type Regression struct {
	Rate
	Method     string   `json:"method"`
	Confidence float64  `json:"confidence"`
	Coverage   *float64 `json:"coverage"`
	// The sensitivity range is what the rate would be if every unclassified
	// member were fine (low) or were a regression (high).
	SensitivityLow  *float64  `json:"sensitivityLow"`
	SensitivityHigh *float64  `json:"sensitivityHigh"`
	Direction       Direction `json:"direction"`
}

type JudgeStats struct {
	// Pairs is the number of members where both orders returned a result.
	Pairs             int `json:"pairs"`
	Agreed            int `json:"agreed"`
	SwapDisagreements int `json:"swapDisagreements"`
	Abstentions       int `json:"abstentions"`
	Invalid           int `json:"invalid"`
	// OrderAgreement is Agreed / Pairs.
	OrderAgreement *float64 `json:"orderAgreement"`
	// FirstPositionRate is the share of decisive single calls that chose the
	// answer shown first. Near 0.5 means no position preference.
	FirstPositionRate *float64 `json:"firstPositionRate"`
	Calls             int      `json:"calls"`
	FailedCalls       int      `json:"failedCalls"`
}

type Stratum struct {
	Dimension string `json:"dimension"`
	Value     string `json:"value"`
	Selected  int    `json:"selected"`
	Rate
	// Flagged marks a stratum whose whole interval lies above the overall rate.
	Flagged bool `json:"flagged"`
}

type NoiseFloor struct {
	Run    string `json:"run"`
	Status string `json:"status"`
	Rate
	// Excess is the run's regression rate minus this rate. Null when either
	// run has no evaluated pair.
	Excess *Excess `json:"excess"`
}

type Excess struct {
	Delta  float64 `json:"delta"`
	CILow  float64 `json:"ciLow"`
	CIHigh float64 `json:"ciHigh"`
}

type Calibration struct {
	CreatedAt time.Time        `json:"createdAt"`
	Sets      []eval.SetResult `json:"sets"`
}

type Quantile struct {
	Stable    float64 `json:"stable"`
	Candidate float64 `json:"candidate"`
	Delta     float64 `json:"delta"`
	CILow     float64 `json:"ciLow"`
	CIHigh    float64 `json:"ciHigh"`
}

type LatencyMetric struct {
	Metric string `json:"metric"`
	Unit   string `json:"unit"`
	// Pairs have the metric on both arms. Missing counts successful candidate
	// answers without a matched value.
	Pairs   int       `json:"pairs"`
	Missing int       `json:"missing"`
	P50     *Quantile `json:"p50"`
	P95     *Quantile `json:"p95"`
}

type Latency struct {
	Metrics    []LatencyMetric `json:"metrics"`
	QueueP50Ms *float64        `json:"queueP50Ms"`
	QueueP95Ms *float64        `json:"queueP95Ms"`
	Interval   string          `json:"interval"`
	Notes      []string        `json:"notes"`
}

type TokenTotals struct {
	Pairs               int   `json:"pairs"`
	StablePrompt        int64 `json:"stablePrompt"`
	StableCompletion    int64 `json:"stableCompletion"`
	CandidatePrompt     int64 `json:"candidatePrompt"`
	CandidateCompletion int64 `json:"candidateCompletion"`
}

type Cost struct {
	PriceRevision string `json:"priceRevision"`
	// PricedPairs reported token usage on both arms.
	PricedPairs       int   `json:"pricedPairs"`
	UnpricedPairs     int   `json:"unpricedPairs"`
	StableMicroUSD    int64 `json:"stableMicroUSD"`
	CandidateMicroUSD int64 `json:"candidateMicroUSD"`
	// Savings is one minus candidate over stable. Null if stable cost is zero.
	Savings *float64 `json:"savings"`
	// Experiment spend is what the run itself cost, failed calls included.
	BudgetMicroUSD         int64  `json:"budgetMicroUSD"`
	CandidateSpentMicroUSD int64  `json:"candidateSpentMicroUSD"`
	JudgeSpentMicroUSD     int64  `json:"judgeSpentMicroUSD"`
	FailedPaidMicroUSD     int64  `json:"failedPaidMicroUSD"`
	UnknownMicroUSD        int64  `json:"unknownMicroUSD"`
	Note                   string `json:"note"`
}

type Evidence struct {
	Funnel          Funnel       `json:"funnel"`
	Outcomes        Outcomes     `json:"outcomes"`
	Regression      Regression   `json:"regression"`
	Judge           *JudgeStats  `json:"judge"`
	Strata          []Stratum    `json:"strata"`
	Diagnostic      *Outcomes    `json:"diagnosticCohort"`
	NoiseFloor      *NoiseFloor  `json:"noiseFloor"`
	Calibration     *Calibration `json:"calibration"`
	Latency         Latency      `json:"latency"`
	Tokens          TokenTotals  `json:"tokens"`
	Cost            Cost         `json:"cost"`
	DuplicateInputs int          `json:"duplicateInputs"`
}

type Validity struct {
	// State is complete (sealed), incomplete or cancelled.
	State            string     `json:"state"`
	Warnings         []string   `json:"warnings"`
	Assumptions      []string   `json:"assumptions"`
	PayloadsExpire   *time.Time `json:"payloadsExpireAt"`
	PrivateDrilldown string     `json:"privateDrilldown"`
}

type Advisory struct {
	Label  string                `json:"label"`
	Status string                `json:"status"` // pass | fail | inconclusive
	Policy config.AdvisoryPolicy `json:"policy"`
	// Reasons explain the status in order of weight.
	Reasons []string `json:"reasons"`
	// AdditionalSamples is how many more evaluated pairs would clear the
	// limit if the observed rate held. Null when that cannot be estimated.
	AdditionalSamples *int `json:"additionalSamples"`
}

// Case is one member, content-free. Payload fields are filled only for a
// private HTML drill-down and are never serialized to JSON.
type Case struct {
	TraceID     string   `json:"traceId"`
	Ordinal     int      `json:"ordinal"`
	Cohort      string   `json:"cohort"`
	Outcome     string   `json:"outcome"`
	Reason      string   `json:"reason,omitempty"`
	Source      string   `json:"source,omitempty"`
	Codes       []string `json:"codes,omitempty"`
	Stream      bool     `json:"stream"`
	HasTools    bool     `json:"hasTools"`
	SizeBucket  string   `json:"sizeBucket"`
	StableTTFT  *float64 `json:"stableTtftMs"`
	CandTTFT    *float64 `json:"candidateTtftMs"`
	StableTotal *float64 `json:"stableTotalMs"`
	CandTotal   *float64 `json:"candidateTotalMs"`

	Task      string `json:"-"`
	Stable    string `json:"-"`
	Candidate string `json:"-"`
	Detail    string `json:"-"`
}

// Input is everything a report is computed from.
type Input struct {
	Run       *store.Run
	Members   []store.MemberRow
	Snapshots []store.Snapshot
	// Noise is the A/A run named by spec.noiseFloorRun, if it exists.
	Noise        *store.Run
	NoiseMembers []store.MemberRow
	Calibration  *store.Calibration
	Build        string
	Now          time.Time
}

func outcomeOf(m store.MemberRow) string {
	if m.Outcome == nil {
		return "pending"
	}
	return *m.Outcome
}

func tally(members []store.MemberRow, cohort string) Outcomes {
	o := Outcomes{Reasons: map[string]int{}, BySource: map[string]int{}, RegressionCodes: map[string]int{}}
	for _, m := range members {
		if m.Cohort != cohort {
			continue
		}
		o.Selected++
		out := outcomeOf(m)
		switch out {
		case store.OutcomeRegression:
			o.Regressions++
			for _, c := range m.Codes {
				o.RegressionCodes[c]++
			}
		case store.OutcomeImprovement:
			o.Improvements++
		case store.OutcomeTie:
			o.Ties++
		case store.OutcomeUnresolved:
			o.Unresolved++
		case store.OutcomeCandFailure:
			o.CandidateFailures++
		case store.OutcomeNotRun:
			o.NotRun++
		default:
			o.Pending++
		}
		switch out {
		case store.OutcomeRegression, store.OutcomeImprovement, store.OutcomeTie:
			o.BySource[m.Source]++
		case store.OutcomeUnresolved, store.OutcomeCandFailure, store.OutcomeNotRun:
			o.Reasons[out+"/"+m.Reason]++
		}
	}
	return o
}

func regression(o Outcomes) Regression {
	e, n := o.Evaluated(), o.Selected
	r := Regression{Rate: rate(o.Regressions, e), Method: "wilson", Confidence: confidence,
		Direction: Direction{Regressions: o.Regressions, Improvements: o.Improvements, Method: "exact two-sided binomial, ties dropped"}}
	if n > 0 {
		r.Coverage = fp(float64(e) / float64(n))
		r.SensitivityLow = fp(float64(o.Regressions) / float64(n))
		r.SensitivityHigh = fp(float64(o.Regressions+n-e) / float64(n))
	}
	if d := o.Regressions + o.Improvements; d > 0 {
		r.Direction.PValue = fp(eval.BinomTest(o.Regressions, d))
	}
	return r
}

func judgeStats(members []store.MemberRow) *JudgeStats {
	js := &JudgeStats{}
	decisive, first := 0, 0
	for _, m := range members {
		if m.Cohort != "primary" {
			continue
		}
		var res []eval.JudgeResult
		for _, a := range m.Attempts {
			if a.Kind != store.KindJudgeAB && a.Kind != store.KindJudgeBA {
				continue
			}
			js.Calls++
			var jr eval.JudgeResult
			if a.Status != store.AttemptOK || a.Result == nil || json.Unmarshal([]byte(*a.Result), &jr) != nil {
				js.FailedCalls++
				continue
			}
			res = append(res, jr)
			if jr.Winner == "stable" || jr.Winner == "candidate" {
				decisive++
				if jr.First {
					first++
				}
			}
		}
		if len(res) != 2 {
			continue
		}
		js.Pairs++
		switch _, reason, _ := eval.Combine(res[0], res[1]); reason {
		case "":
			js.Agreed++
		case "judge_disagreement":
			js.SwapDisagreements++
		case "judge_abstained":
			js.Abstentions++
		default:
			js.Invalid++
		}
	}
	if js.Calls == 0 {
		return nil
	}
	if js.Pairs > 0 {
		js.OrderAgreement = fp(float64(js.Agreed) / float64(js.Pairs))
	}
	if decisive > 0 {
		js.FirstPositionRate = fp(float64(first) / float64(decisive))
	}
	return js
}

func strata(members []store.MemberRow, overall Regression) []Stratum {
	type key struct{ dim, val string }
	groups := map[key][]store.MemberRow{}
	for _, m := range members {
		if m.Cohort != "primary" {
			continue
		}
		for _, k := range []key{
			{"stream", fmt.Sprint(m.Trace.Stream)},
			{"tools", fmt.Sprint(m.Trace.HasTools)},
			{"size", m.Trace.SizeBucket},
		} {
			groups[k] = append(groups[k], m)
		}
	}
	out := make([]Stratum, 0, len(groups))
	for k, ms := range groups {
		o := tally(ms, "primary")
		s := Stratum{Dimension: k.dim, Value: k.val, Selected: o.Selected, Rate: rate(o.Regressions, o.Evaluated())}
		s.Flagged = overall.Rate.Rate != nil && s.CILow != nil && s.Denominator >= 10 && *s.CILow > *overall.Rate.Rate
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dimension != out[j].Dimension {
			return out[i].Dimension < out[j].Dimension
		}
		return out[i].Value < out[j].Value
	})
	return out
}

func quantile(stable, cand []float64, p float64, seed int64) *Quantile {
	d := eval.PairedPercentileDelta(stable, cand, p, confidence, resamples, uint64(seed)+uint64(p))
	return &Quantile{Stable: d.Stable, Candidate: d.Candidate, Delta: d.Delta, CILow: d.Lo, CIHigh: d.Hi}
}

// latency keys its notes on where the answers came from, so a rescore keeps
// the caveats of the run it scored again.
func latency(members []store.MemberRow, s config.RunSpec) Latency {
	l := Latency{
		Interval: fmt.Sprintf("percentile bootstrap on matched pairs, %d resamples, seeded, %.0f%%", resamples, confidence*100),
		Notes: []string{
			"Percentiles are nearest-rank on matched pairs; delta is candidate minus stable.",
			"The candidate is called after the stable response completes, so the two arms did not run under the same load.",
			"Queue time is reported separately and is not part of inference latency.",
		},
	}
	switch {
	case s.Source != nil:
		l.Notes = append(l.Notes, "Stable timings are historical: they were recorded when the request was first served.")
	case s.Imported != nil:
		l.Notes = []string{"The pairs were imported without timings, so latency is not compared."}
	}
	type series struct{ s, c []float64 }
	metrics := []struct {
		name string
		get  func(m store.MemberRow) (s, c *float64)
	}{
		{"ttft", func(m store.MemberRow) (*float64, *float64) { return m.Trace.TTFTMs, m.Answer.TTFTMs }},
		{"total", func(m store.MemberRow) (*float64, *float64) { return &m.Trace.TotalMs, m.Answer.TotalMs }},
		{"first_byte", func(m store.MemberRow) (*float64, *float64) { return &m.Trace.FirstByteMs, m.Answer.FirstByteMs }},
	}
	data := make([]series, len(metrics))
	okAnswers := 0
	var queue []float64
	for _, m := range members {
		if m.Cohort != "primary" || m.Answer == nil || m.Answer.Status != "ok" {
			continue
		}
		okAnswers++
		if m.Answer.QueueMs != nil {
			queue = append(queue, *m.Answer.QueueMs)
		}
		for i, mt := range metrics {
			if s, c := mt.get(m); s != nil && c != nil {
				data[i].s, data[i].c = append(data[i].s, *s), append(data[i].c, *c)
			}
		}
	}
	for i, mt := range metrics {
		lm := LatencyMetric{Metric: mt.name, Unit: "ms", Pairs: len(data[i].s), Missing: okAnswers - len(data[i].s)}
		if lm.Pairs > 0 {
			lm.P50 = quantile(data[i].s, data[i].c, 50, s.Seed)
			lm.P95 = quantile(data[i].s, data[i].c, 95, s.Seed)
		}
		l.Metrics = append(l.Metrics, lm)
	}
	if len(queue) > 0 {
		sort.Float64s(queue)
		l.QueueP50Ms, l.QueueP95Ms = fp(eval.Percentile(queue, 50)), fp(eval.Percentile(queue, 95))
	}
	return l
}

func money(members []store.MemberRow, run *store.Run, prices config.Prices) (TokenTotals, Cost) {
	var t TokenTotals
	c := Cost{PriceRevision: prices.Revision, BudgetMicroUSD: run.Budget,
		Note: "Prices are declared by the operator in the run spec. For self-hosted models they are not provider bills, and infrastructure cost is not measured."}
	for _, m := range members {
		for _, a := range m.Attempts {
			switch {
			case a.Actual == nil:
				c.UnknownMicroUSD += a.Reserved
			case a.Kind == store.KindCandidate:
				c.CandidateSpentMicroUSD += *a.Actual
			default:
				c.JudgeSpentMicroUSD += *a.Actual
			}
			if a.Actual != nil && a.Status != store.AttemptOK {
				c.FailedPaidMicroUSD += *a.Actual
			}
		}
		if m.Cohort != "primary" || m.Answer == nil || m.Answer.Status != "ok" {
			continue
		}
		tr, an := m.Trace, m.Answer
		if tr.PromptTokens == nil || tr.CompletionTokens == nil || an.PromptTokens == nil || an.CompletionTokens == nil {
			c.UnpricedPairs++
			continue
		}
		t.Pairs++
		t.StablePrompt += int64(*tr.PromptTokens)
		t.StableCompletion += int64(*tr.CompletionTokens)
		t.CandidatePrompt += int64(*an.PromptTokens)
		t.CandidateCompletion += int64(*an.CompletionTokens)
		c.PricedPairs++
		c.StableMicroUSD += prices.Stable.MicroUSD(*tr.PromptTokens, *tr.CompletionTokens)
		c.CandidateMicroUSD += prices.Candidate.MicroUSD(*an.PromptTokens, *an.CompletionTokens)
	}
	if c.StableMicroUSD > 0 {
		c.Savings = fp(1 - float64(c.CandidateMicroUSD)/float64(c.StableMicroUSD))
	}
	return t, c
}

// funnelFrom differences each proxy's cumulative counters across the window.
func funnelFrom(snaps []store.Snapshot, from, to time.Time) Funnel {
	f := Funnel{From: from, To: to,
		Note: "Differences of cumulative proxy counters, snapshotted about every 10 s, so the window edges are approximate. Counts cover every chat request the proxies saw, not only this run."}
	type counters = map[string]map[string]int64
	base, last := map[string]counters{}, map[string]counters{}
	for _, s := range snaps {
		var c counters
		if json.Unmarshal(s.Counters, &c) != nil {
			continue
		}
		if s.At.Before(from) {
			base[s.BootID] = c
		} else {
			last[s.BootID] = c
		}
	}
	f.Proxies = len(last)
	f.Available = f.Proxies > 0
	for _, ev := range funnel.EventNames() {
		fe := FunnelEvent{Event: ev, BySizeKB: map[string]int64{}}
		for boot, c := range last {
			for _, b := range funnel.BucketNames() {
				d := c[ev][b] - base[boot][ev][b]
				fe.BySizeKB[b] += d
				fe.Total += d
			}
		}
		f.Events = append(f.Events, fe)
	}
	return f
}

var assumptions = []string{
	"The interval assumes requests are independent and representative of the traffic you care about.",
	"Repeated turns of one conversation, duplicate prompts, selective capture loss and systematic judge error all break that assumption.",
	"The sensitivity range is missing-data uncertainty and is separate from the sampling interval.",
	"The window and sample size should be fixed before the run; looking early and stopping on a good number invalidates the interval.",
}

// Compute builds the report.
func Compute(in Input) (*Report, error) {
	spec := &config.Run{}
	if err := json.Unmarshal(in.Run.Spec, spec); err != nil {
		return nil, fmt.Errorf("run %s: frozen spec: %w", in.Run.Name, err)
	}
	s, run := spec.Spec, in.Run
	ids := make([]string, len(in.Members))
	for i, m := range in.Members {
		ids[i] = m.TraceID
	}
	r := &Report{
		Schema: Schema, GeneratedAt: in.Now.UTC(),
		Identity: Identity{
			RunID: run.ID, Name: run.Name, Mode: run.Mode, Status: run.Status, CreatedAt: run.CreatedAt,
			ClosedAt: run.ClosedAt, SealedAt: run.SealedAt, Deadline: run.Deadline, Source: s.Source, Imported: s.Imported,
			Rescored:   s.Rescored,
			Stable:     Arm{Revision: run.StableRevision, RevisionStatus: "declared"},
			Candidate:  Arm{Endpoint: s.Candidate.Endpoint, Model: s.Candidate.Model, Revision: s.Candidate.Revision, RevisionStatus: "declared"},
			SpecDigest: run.SpecDigest, ManifestDigest: run.ManifestDigest, CohortDigest: config.Digest(ids),
		},
		Provenance: Provenance{
			Build: in.Build, Traffic: s.Traffic, Route: run.Route, PolicyRevision: run.PolicyRevision,
			Treatment: s.Candidate.Treatment, Seed: s.Seed,
			Scoring: "deterministic contract checks, then a blind pairwise judge in both orders; only matching results count",
			Prices:  s.Prices, Limits: s.Limits,
		},
		Validity: Validity{State: "incomplete", Assumptions: assumptions, Warnings: []string{},
			PrivateDrilldown: "shadowlane report --run " + run.Name + " --embed-payloads --html <file>"},
	}
	if j := s.Judge; j != nil {
		r.Provenance.Judge = &JudgeIdentity{Endpoint: j.Endpoint, Model: j.Model, Rubric: j.Rubric, RubricDigest: j.RubricDigest,
			GoldenSet: j.GoldenSet, GoldenDigest: j.GoldenDigest, MaxOutputTokens: j.MaxOutputTokens}
	}
	warn := func(format string, a ...any) {
		r.Validity.Warnings = append(r.Validity.Warnings, fmt.Sprintf(format, a...))
	}
	switch run.Status {
	case "sealed":
		r.Validity.State = "complete"
	case "cancelled":
		r.Validity.State = "cancelled"
		warn("The run was cancelled; members that had not started are counted as not run.")
	default:
		warn("The run is not sealed yet: %d members are still pending and every number can change.", run.Pending)
	}

	ev := &r.Evidence
	from, to := run.CreatedAt, in.Now
	if run.ClosedAt != nil {
		to = *run.ClosedAt
	}
	if s.Source != nil {
		from, to = s.Source.From, s.Source.To
	}
	if rs := s.Rescored; rs != nil {
		warn("This run scored the answers of run %q again and called neither model.", rs.Run)
	}
	switch im := s.Imported; {
	case im != nil:
		ev.Funnel = funnelFrom(nil, from, to)
		ev.Funnel.Note = "The pairs were imported, so there is no capture funnel."
		warn("The pairs were imported from a file: shadowlane did not see the traffic and cannot say how the requests were chosen or which are missing.")
		skipped, reasons := 0, make([]string, 0, len(im.Skipped))
		for reason := range im.Skipped {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		for i, reason := range reasons {
			skipped += im.Skipped[reason]
			reasons[i] = fmt.Sprintf("%d %s", im.Skipped[reason], reason)
		}
		if skipped > 0 {
			warn("%d of the file's %d lines were not imported (%s).", skipped, im.Lines, strings.Join(reasons, ", "))
		}
	case s.Rescored != nil:
		ev.Funnel = funnelFrom(nil, from, to)
		ev.Funnel.Note = fmt.Sprintf("The answers come from run %q, so this run has no capture funnel of its own. That run's report has it.", s.Rescored.Run)
	default:
		ev.Funnel = funnelFrom(in.Snapshots, from, to)
		if !ev.Funnel.Available {
			warn("No proxy counter snapshot covers the capture window, so the capture funnel is unknown: requests dropped before storage cannot be ruled out.")
		}
	}
	ev.Outcomes = tally(in.Members, "primary")
	ev.Regression = regression(ev.Outcomes)
	if d := tally(in.Members, "diagnostic"); d.Selected > 0 {
		ev.Diagnostic = &d
	}
	ev.Judge = judgeStats(in.Members)
	ev.Strata = strata(in.Members, ev.Regression)
	ev.Latency = latency(in.Members, s)
	ev.Tokens, ev.Cost = money(in.Members, run, s.Prices)
	seen := map[string]bool{}
	for _, m := range in.Members {
		if seen[m.Trace.InputDigest] {
			ev.DuplicateInputs++
		}
		seen[m.Trace.InputDigest] = true
		if m.Trace.Request != nil || outcomeOf(m) == "pending" {
			if e := m.Trace.ExpiresAt; r.Validity.PayloadsExpire == nil || e.Before(*r.Validity.PayloadsExpire) {
				r.Validity.PayloadsExpire = &e
			}
		}
	}

	o := ev.Outcomes
	if o.Evaluated() == 0 {
		warn("No pair was evaluated, so there is no regression rate.")
	}
	switch s.Traffic {
	case "fixture":
		warn("Fixture traffic and scripted models: this report proves the pipeline works and says nothing about any real model.")
	case "synthetic":
		warn("Generated requests against real models: this report describes these models on this workload, not on anyone's production traffic.")
	}
	if n := o.Reasons["unresolved/no_judge"]; n > 0 {
		warn("%d pairs differ without breaking a contract and were not judged because the run has no judge.", n)
	}
	if ev.DuplicateInputs > 0 {
		warn("%d members repeat an earlier member's request. Duplicates make the interval too narrow.", ev.DuplicateInputs)
	}
	if ev.Cost.UnknownMicroUSD > 0 {
		warn("%d micro-USD of reservations could not be reconciled (ambiguous or unreported usage) and are counted at their ceiling.", ev.Cost.UnknownMicroUSD)
	}
	for _, st := range ev.Strata {
		if st.Flagged {
			warn("Stratum %s=%s has a regression rate whose whole interval is above the overall rate.", st.Dimension, st.Value)
		}
	}
	if ev.Judge != nil {
		if c := in.Calibration; c != nil {
			cal := &Calibration{CreatedAt: c.CreatedAt}
			if err := json.Unmarshal(c.Result, &cal.Sets); err == nil {
				ev.Calibration = cal
				for _, set := range cal.Sets {
					if set.LabelSource == "draft-labels" {
						warn("The %q golden set has draft labels that no human has reviewed yet; its agreement figure is provisional.", set.Name)
					}
				}
			}
		}
		if ev.Calibration == nil {
			warn("The judge has no calibration for this rubric and golden set: judged outcomes are uncalibrated.")
		}
	}
	switch {
	case in.Noise != nil:
		no := tally(in.NoiseMembers, "primary")
		ev.NoiseFloor = &NoiseFloor{Run: in.Noise.Name, Status: in.Noise.Status, Rate: rate(no.Regressions, no.Evaluated())}
		if d, lo, hi, ok := eval.DiffInterval(ev.Regression.Numerator, ev.Regression.Denominator, no.Regressions, no.Evaluated(), confidence); ok {
			ev.NoiseFloor.Excess = &Excess{Delta: d, CILow: lo, CIHigh: hi}
		}
		if in.Noise.Status != "sealed" {
			warn("The noise-floor run %q is not sealed.", in.Noise.Name)
		}
	case s.NoiseFloorRun != "":
		warn("The noise-floor run %q was not found.", s.NoiseFloorRun)
	default:
		warn("No A/A run was declared, so the noise floor of this pipeline was not measured.")
	}

	if p := s.AdvisoryPolicy; p != nil {
		// A fixed limit says nothing about the candidate when sampling and
		// judge noise alone exceed it.
		if nf := ev.NoiseFloor; !p.RelativeToNoiseFloor && nf != nil && nf.Rate.Rate != nil && *nf.Rate.Rate >= p.MaxRegressionRate {
			warn("The noise floor (%.1f%%) is at or above the %.1f%% regression limit: the stable model would not clear this limit against itself. Read the regression rate against the floor, or set advisoryPolicy.relativeToNoiseFloor.",
				*nf.Rate.Rate*100, p.MaxRegressionRate*100)
		}
		r.Advisory = advise(*p, r)
	}
	r.Cases = cases(in.Members)
	return r, nil
}

func advise(p config.AdvisoryPolicy, r *Report) *Advisory {
	a := &Advisory{Label: "advisory", Policy: p, Reasons: []string{}}
	ev := r.Evidence
	reg := ev.Regression
	var fail, hold []string
	failf := func(format string, v ...any) { fail = append(fail, fmt.Sprintf(format, v...)) }
	holdf := func(format string, v ...any) { hold = append(hold, fmt.Sprintf(format, v...)) }

	lo, hi, ok := eval.Wilson(reg.Numerator, reg.Denominator, p.Confidence)
	passed := fmt.Sprintf("regression rate upper bound %.1f%% is within the %.1f%% limit", hi*100, p.MaxRegressionRate*100)
	switch nf := ev.NoiseFloor; {
	case !ok:
		holdf("no pair was evaluated")
	case p.RelativeToNoiseFloor && nf == nil:
		holdf("the limit is relative to the noise floor, and the noise floor was not measured")
	case p.RelativeToNoiseFloor:
		d, dlo, dhi, ok := eval.DiffInterval(reg.Numerator, reg.Denominator, nf.Numerator, nf.Denominator, p.Confidence)
		passed = fmt.Sprintf("the regression rate exceeds the noise floor by at most %.1f points, within the %.1f-point limit", dhi*100, p.MaxRegressionRate*100)
		switch {
		case !ok:
			holdf("no pair was evaluated in the noise-floor run")
		case dlo > p.MaxRegressionRate:
			failf("the regression rate exceeds the noise floor by %.1f points, and the lower bound of %.1f points is above the %.1f-point limit", d*100, dlo*100, p.MaxRegressionRate*100)
		case dhi > p.MaxRegressionRate:
			holdf("the regression rate exceeds the noise floor by %.1f points, and the upper bound of %.1f points is above the %.1f-point limit", d*100, dhi*100, p.MaxRegressionRate*100)
		}
		if nf.Status != "sealed" {
			holdf("the noise-floor run is not sealed")
		}
	case lo > p.MaxRegressionRate:
		failf("regression rate lower bound %.1f%% is above the %.1f%% limit", lo*100, p.MaxRegressionRate*100)
	case hi > p.MaxRegressionRate:
		holdf("regression rate upper bound %.1f%% is above the %.1f%% limit", hi*100, p.MaxRegressionRate*100)
		if need := eval.SamplesToClear(*reg.Rate.Rate, p.MaxRegressionRate, p.Confidence); need > reg.Denominator {
			more := need - reg.Denominator
			a.AdditionalSamples = &more
		}
	}
	if r.Validity.State != "complete" {
		holdf("the run is %s", r.Validity.State)
	}
	if reg.Coverage == nil || *reg.Coverage < p.MinCoverage {
		holdf("coverage is below the %.0f%% minimum", p.MinCoverage*100)
	}
	if ev.Judge != nil && p.MinJudgeAgreement > 0 {
		agreement := -1.0
		if ev.Calibration != nil {
			for _, set := range ev.Calibration.Sets {
				if set.Name == "human" {
					agreement = set.Agreement
				}
			}
		}
		switch {
		case agreement < 0:
			holdf("the judge is uncalibrated")
		case agreement < p.MinJudgeAgreement:
			holdf("judge agreement with the labelled set is %.0f%%, below the %.0f%% minimum", agreement*100, p.MinJudgeAgreement*100)
		}
	}
	if limit := p.MaxP95TTFTIncreaseMs; limit != nil {
		var q *Quantile
		for _, m := range ev.Latency.Metrics {
			if m.Metric == "ttft" {
				q = m.P95
			}
		}
		switch {
		case q == nil:
			holdf("no matched TTFT pairs to check the latency limit")
		case q.CILow > *limit:
			failf("p95 TTFT increase of %.0f ms is above the %.0f ms limit across its whole interval", q.Delta, *limit)
		case q.CIHigh > *limit:
			holdf("p95 TTFT increase may exceed the %.0f ms limit (interval up to %.0f ms)", *limit, q.CIHigh)
		}
	}
	if limit := p.MaxCostIncreasePct; limit != nil {
		switch s := ev.Cost.Savings; {
		case s == nil:
			holdf("cost could not be compared: no pair was priced on both arms")
		case -*s*100 > *limit:
			failf("cost increase of %.1f%% is above the %.1f%% limit", -*s*100, *limit)
		}
	}
	switch {
	case len(fail) > 0:
		a.Status, a.Reasons = "fail", append(fail, hold...)
		a.AdditionalSamples = nil
	case len(hold) > 0:
		a.Status, a.Reasons = "inconclusive", hold
	default:
		a.Status = "pass"
		a.Reasons = []string{passed + " and every other limit holds"}
	}
	return a
}

var outcomeOrder = map[string]int{
	store.OutcomeRegression: 0, store.OutcomeCandFailure: 1, store.OutcomeUnresolved: 2,
	store.OutcomeImprovement: 3, "pending": 4, store.OutcomeNotRun: 5, store.OutcomeTie: 6,
}

func cases(members []store.MemberRow) []Case {
	out := make([]Case, 0, len(members))
	for _, m := range members {
		c := Case{
			TraceID: m.TraceID, Ordinal: m.Ordinal, Cohort: m.Cohort, Outcome: outcomeOf(m), Reason: m.Reason,
			Source: m.Source, Codes: m.Codes, Stream: m.Trace.Stream, HasTools: m.Trace.HasTools, SizeBucket: m.Trace.SizeBucket,
			StableTTFT: m.Trace.TTFTMs, StableTotal: &m.Trace.TotalMs,
		}
		if m.Answer != nil {
			c.CandTTFT, c.CandTotal = m.Answer.TTFTMs, m.Answer.TotalMs
		}
		fillPayload(&c, m)
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := outcomeOrder[out[i].Outcome], outcomeOrder[out[j].Outcome]; a != b {
			return a < b
		}
		return out[i].Ordinal < out[j].Ordinal
	})
	return out
}
