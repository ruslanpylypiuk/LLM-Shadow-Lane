package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

func schema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	s, err := c.Compile("../../schemas/report.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validate(t *testing.T, s *jsonschema.Schema, doc []byte) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(v)
}

const spec = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: r1}
spec:
  mode: shadow
  candidate: {endpoint: cand, model: m, revision: c1}
  limits: {deadline: 1h, maxMembers: 1000, requestsPerMinute: 60, maxOutputTokens: 100, maxSpendMicroUSD: 1000000}
  prices: {revision: p1, stable: {inputUSDPerMTok: 2, outputUSDPerMTok: 2}, candidate: {inputUSDPerMTok: 1, outputUSDPerMTok: 1}}
  seed: 3
  advisoryPolicy: {maxRegressionRate: %v, minCoverage: 0.9, maxP95TTFTIncreaseMs: 50}
`

// input builds a sealed run with the given number of members per outcome.
func input(t *testing.T, limit float64, regressions, improvements, ties, failures int) Input {
	t.Helper()
	r, err := config.ParseRun(fmt.Appendf(nil, spec, limit))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(r)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	sealed := now.Add(-time.Minute)
	in := Input{
		Run: &store.Run{ID: "00000000-0000-4000-8000-000000000001", Name: "r1", Mode: "shadow", Status: "sealed", Spec: raw,
			SpecDigest: config.Digest(r), StableRevision: "s1", PolicyRevision: "p1", Route: "chat",
			CreatedAt: now.Add(-time.Hour), ClosedAt: &sealed, SealedAt: &sealed, Deadline: now, Budget: 1000000},
		Build: "test", Now: now,
	}
	add := func(n int, outcome, reason string, ok bool) {
		for range n {
			i := len(in.Members)
			o := outcome
			pt, ct := 100, 20
			ttft, cttft := 20.0+float64(i%7), 30.0+float64(i%5)
			actual := int64(120)
			m := store.MemberRow{
				TraceID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Ordinal: i + 1, Cohort: "primary", Outcome: &o, Reason: reason,
				Trace: store.Trace{ID: fmt.Sprintf("t%d", i), Stream: true, SizeBucket: "lt4k", InputDigest: fmt.Sprint(i),
					TTFTMs: &ttft, TotalMs: 50, FirstByteMs: 10, PromptTokens: &pt, CompletionTokens: &ct, ExpiresAt: now.Add(time.Hour),
					Request: []byte(`{"model":"m","messages":[{"role":"user","content":"<script>alert(1)</script> secret prompt"}]}`),
					Answer:  []byte(`{"content":"stable text","finish_reason":"stop"}`)},
				Attempts: []store.Attempt{{Kind: store.KindCandidate, Status: store.AttemptOK, Reserved: 200, Actual: &actual}},
			}
			if ok {
				total := 60.0
				m.Source = "deterministic"
				m.Answer = &store.Answer{Status: "ok", TTFTMs: &cttft, TotalMs: &total, FirstByteMs: &cttft, PromptTokens: &pt, CompletionTokens: &ct,
					Answer: []byte(`{"content":"candidate text","finish_reason":"stop"}`)}
			} else {
				m.Answer = &store.Answer{Status: "failed", ErrorClass: reason}
				m.Attempts[0].Status, m.Attempts[0].Actual = store.AttemptFailed, nil
			}
			if outcome == store.OutcomeRegression {
				m.Codes = []string{"format"}
			}
			in.Members = append(in.Members, m)
		}
	}
	add(regressions, store.OutcomeRegression, "", true)
	add(improvements, store.OutcomeImprovement, "", true)
	add(ties, store.OutcomeTie, "", true)
	add(failures, store.OutcomeCandFailure, "timeout", false)
	return in
}

func near(a *float64, b float64) bool { return a != nil && math.Abs(*a-b) < 1e-9 }

func TestComputeNumbers(t *testing.T) {
	r, err := Compute(input(t, 0.05, 3, 1, 86, 10))
	if err != nil {
		t.Fatal(err)
	}
	reg := r.Evidence.Regression
	// N = 100, E = 90, R = 3.
	if reg.Numerator != 3 || reg.Denominator != 90 || !near(reg.Rate.Rate, 3.0/90) || !near(reg.Coverage, 0.9) {
		t.Fatalf("regression = %+v", reg)
	}
	// If the 10 unclassified members were all fine, or all regressions.
	if !near(reg.SensitivityLow, 0.03) || !near(reg.SensitivityHigh, 0.13) {
		t.Fatalf("sensitivity = %v..%v", *reg.SensitivityLow, *reg.SensitivityHigh)
	}
	// 3 worse against 1 better: two-sided exact p = 2 * (C(4,3) + C(4,4)) / 16 = 0.625.
	if !near(reg.Direction.PValue, 0.625) {
		t.Fatalf("direction p = %v", *reg.Direction.PValue)
	}
	c := r.Evidence.Cost
	// 90 priced pairs at 120 tokens: stable 240, candidate 120 micro-USD each.
	if c.PricedPairs != 90 || c.StableMicroUSD != 90*240 || c.CandidateMicroUSD != 90*120 || !near(c.Savings, 0.5) {
		t.Fatalf("cost = %+v", c)
	}
	if c.CandidateSpentMicroUSD != 90*120 || c.UnknownMicroUSD != 10*200 {
		t.Fatalf("spend = %+v", c)
	}
	ttft := r.metric("ttft")
	if ttft.Pairs != 90 || ttft.P95 == nil || ttft.P95.Delta <= 0 || ttft.P95.CILow > ttft.P95.Delta || ttft.P95.CIHigh < ttft.P95.Delta {
		t.Fatalf("ttft = %+v", ttft)
	}
	again, _ := Compute(input(t, 0.05, 3, 1, 86, 10))
	if *again.metric("ttft").P95 != *ttft.P95 {
		t.Fatal("the bootstrap interval is not reproducible")
	}
	if r.Evidence.Funnel.Available || !strings.Contains(strings.Join(r.Validity.Warnings, "\n"), "funnel is unknown") {
		t.Fatal("a missing funnel must be reported as unknown")
	}
}

func TestAdvisory(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		limit                     float64
		reg, imp, ties, fail      int
		status                    string
		wantSamples, sealedStatus bool
	}{
		{"upper bound within the limit", 0.05, 1, 0, 299, 0, "pass", false, true},
		{"lower bound above the limit", 0.05, 30, 0, 70, 0, "fail", false, true},
		{"interval straddles the limit", 0.05, 3, 0, 97, 0, "inconclusive", true, true},
		{"coverage too low", 0.05, 0, 0, 80, 20, "inconclusive", false, true},
		{"not sealed", 0.05, 1, 0, 299, 0, "inconclusive", false, false},
		{"nothing evaluated", 0.05, 0, 0, 0, 5, "inconclusive", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t, tc.limit, tc.reg, tc.imp, tc.ties, tc.fail)
			if !tc.sealedStatus {
				in.Run.Status, in.Run.SealedAt = "closed", nil
			}
			r, err := Compute(in)
			if err != nil {
				t.Fatal(err)
			}
			if r.Advisory.Status != tc.status || (r.Advisory.AdditionalSamples != nil) != tc.wantSamples {
				t.Fatalf("advisory = %+v", r.Advisory)
			}
		})
	}
	// An A/A run noisier than the limit is called out, because the verdict
	// does not subtract it.
	noisy, quiet := input(t, 0.05, 30, 0, 70, 0), input(t, 0.05, 30, 0, 70, 0)
	noisy.Noise, noisy.NoiseMembers = noisy.Run, input(t, 0.05, 20, 0, 80, 0).Members
	quiet.Noise, quiet.NoiseMembers = quiet.Run, input(t, 0.05, 1, 0, 99, 0).Members
	for in, want := range map[*Input]bool{&noisy: true, &quiet: false} {
		r, err := Compute(*in)
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, w := range r.Validity.Warnings {
			got = got || strings.Contains(w, "noise floor (")
		}
		if got != want {
			t.Errorf("noise floor %d/%d: warning present = %t, want %t", r.Evidence.NoiseFloor.Numerator, r.Evidence.NoiseFloor.Denominator, got, want)
		}
	}
	// With relativeToNoiseFloor the limit applies to the excess over the A/A
	// rate. The first case has the counts of the recorded CPU run.
	for _, tc := range []struct {
		name                              string
		reg, imp, ties, nReg, nImp, nTies int
		noNoise, unsealedNoise            bool
		status                            string
	}{
		{"excess interval straddles the limit", 13, 6, 39, 7, 8, 45, false, false, "inconclusive"},
		{"excess clearly above the limit", 40, 0, 60, 5, 0, 95, false, false, "fail"},
		{"excess within the limit", 3, 0, 297, 3, 0, 297, false, false, "pass"},
		{"noise floor not measured", 3, 0, 297, 0, 0, 0, true, false, "inconclusive"},
		{"noise-floor run not sealed", 3, 0, 297, 3, 0, 297, false, true, "inconclusive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t, 0.05, tc.reg, tc.imp, tc.ties, 0)
			var s config.Run
			if err := json.Unmarshal(in.Run.Spec, &s); err != nil {
				t.Fatal(err)
			}
			s.Spec.NoiseFloorRun, s.Spec.AdvisoryPolicy.RelativeToNoiseFloor = "aa", true
			in.Run.Spec, _ = json.Marshal(s)
			if !tc.noNoise {
				noise := *in.Run
				noise.Name = "aa"
				if tc.unsealedNoise {
					noise.Status = "closed"
				}
				in.Noise, in.NoiseMembers = &noise, input(t, 0.05, tc.nReg, tc.nImp, tc.nTies, 0).Members
			}
			r, err := Compute(in)
			if err != nil {
				t.Fatal(err)
			}
			if r.Advisory.Status != tc.status {
				t.Fatalf("advisory = %+v", r.Advisory)
			}
			for _, w := range r.Validity.Warnings {
				if strings.Contains(w, "noise floor (") {
					t.Errorf("a relative limit needs no warning about the fixed one: %s", w)
				}
			}
		})
	}
	// A latency limit that is clearly broken fails even with no regressions.
	in := input(t, 0.05, 0, 0, 300, 0)
	for i := range in.Members {
		slow := *in.Members[i].Answer.TTFTMs + 500
		in.Members[i].Answer.TTFTMs = &slow
	}
	if r, _ := Compute(in); r.Advisory.Status != "fail" {
		t.Fatalf("advisory with +500 ms TTFT = %+v", r.Advisory)
	}
}

func TestReportMatchesSchemaAndCarriesNoContent(t *testing.T) {
	s := schema(t)
	r, err := Compute(input(t, 0.05, 3, 1, 86, 10))
	if err != nil {
		t.Fatal(err)
	}
	var js, page, private bytes.Buffer
	if err := r.JSON(&js); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, s, js.Bytes()); err != nil {
		t.Fatalf("generated report does not match the schema: %v", err)
	}
	if err := r.HTML(&page, false); err != nil {
		t.Fatal(err)
	}
	if err := r.HTML(&private, true); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"secret prompt", "stable text", "candidate text"} {
		if strings.Contains(js.String(), text) || strings.Contains(page.String(), text) {
			t.Fatalf("content-free output contains %q", text)
		}
		if !strings.Contains(private.String(), text) {
			t.Fatalf("private drill-down is missing %q", text)
		}
	}
	if strings.Contains(private.String(), "<script>alert") {
		t.Fatal("request text is not escaped in the HTML")
	}

	valid, err := os.ReadFile("../../schemas/examples/report.valid.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(t, s, valid); err != nil {
		t.Fatalf("the valid example is rejected: %v", err)
	}
	invalid, err := os.ReadFile("../../schemas/examples/report.invalid.json")
	if err != nil {
		t.Fatal(err)
	}
	err = validate(t, s, invalid)
	if err == nil {
		t.Fatal("the invalid example is accepted")
	}
	for _, where := range []string{"/evidence/regression/rate", "/advisory/status", "/validity"} {
		if !strings.Contains(fmt.Sprintf("%#v", err), where) {
			t.Errorf("the invalid example should be rejected at %s: %v", where, err)
		}
	}
}
