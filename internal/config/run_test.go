package config

import (
	"strings"
	"testing"
)

func TestRelativeLimitNeedsANoiseFloorRun(t *testing.T) {
	const run = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: r1}
spec:
  mode: shadow
  candidate: {endpoint: cand, model: m, revision: c1}
  limits: {deadline: 1h, maxMembers: 100, requestsPerMinute: 60, maxOutputTokens: 100}
  prices: {revision: free}
  advisoryPolicy: {maxRegressionRate: 0.05, relativeToNoiseFloor: true}
`
	if _, err := ParseRun([]byte(run)); err == nil || !strings.Contains(err.Error(), "relativeToNoiseFloor") {
		t.Fatalf("without noiseFloorRun: %v", err)
	}
	if _, err := ParseRun([]byte(run + "  noiseFloorRun: aa\n")); err != nil {
		t.Fatalf("with noiseFloorRun: %v", err)
	}
}

func TestImportSpec(t *testing.T) {
	const run = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: r1}
spec:
  mode: import
  imported: {stableRevision: s1}
  candidate: {model: m, revision: c1}
  limits: {deadline: 1h, maxMembers: 100, requestsPerMinute: 60}
  prices: {revision: free}
`
	if _, err := ParseRun([]byte(run)); err != nil {
		t.Fatalf("a minimal import spec: %v", err)
	}
	for name, c := range map[string][2]string{
		"no stable revision":     {"  imported: {stableRevision: s1}\n", ""},
		"a candidate endpoint":   {"candidate: {", "candidate: {endpoint: cand, "},
		"a treatment":            {"revision: c1}", "revision: c1, treatment: {systemPrompt: x}}"},
		"a candidate call limit": {"requestsPerMinute: 60}", "requestsPerMinute: 60, maxOutputTokens: 100}"},
		"a candidate price":      {"{revision: free}", "{revision: p1, candidate: {inputUSDPerMTok: 1}}\n  limits: {maxSpendMicroUSD: 5}"},
		"a replay source":        {"prices:", "source: {from: 2026-12-01T00:00:00Z, to: 2026-12-02T00:00:00Z, limit: 5}\n  prices:"},
	} {
		if !strings.Contains(run, c[0]) {
			t.Fatalf("%s: the base spec has no %q", name, c[0])
		}
		if _, err := ParseRun([]byte(strings.Replace(run, c[0], c[1], 1))); err == nil {
			t.Errorf("an import spec with %s was accepted", name)
		}
	}
	shadow := strings.NewReplacer("mode: import", "mode: shadow", "candidate: {", "candidate: {endpoint: cand, ", "requestsPerMinute: 60}", "requestsPerMinute: 60, maxOutputTokens: 100}").Replace(run)
	if _, err := ParseRun([]byte(shadow)); err == nil || !strings.Contains(err.Error(), "spec.imported is only valid for import") {
		t.Fatalf("a shadow spec with spec.imported: %v", err)
	}
}

func TestRescoreSpec(t *testing.T) {
	const run = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: r2}
spec:
  mode: rescore
  rescored: {run: r1}
  judge: {endpoint: judge, model: m}
  limits: {deadline: 1h, maxMembers: 100, requestsPerMinute: 60}
  prices: {revision: free}
`
	r, err := ParseRun([]byte(run))
	if err != nil {
		t.Fatalf("a minimal rescore spec: %v", err)
	}
	if r.Spec.Traffic != "" || !r.Spec.AnswersGiven() {
		t.Fatalf("traffic %q, answers given %v: a rescore takes its traffic from the run it scores", r.Spec.Traffic, r.Spec.AnswersGiven())
	}
	paid := strings.NewReplacer("{revision: free}", "{revision: p1, judge: {inputUSDPerMTok: 1}}", "requestsPerMinute: 60}", "requestsPerMinute: 60, maxSpendMicroUSD: 5}").Replace(run)
	if _, err := ParseRun([]byte(paid)); err != nil {
		t.Fatalf("a rescore with a judge price: %v", err)
	}
	for name, c := range map[string][3]string{
		"no source run":                {"  rescored: {run: r1}\n", "", "spec.rescored.run is required"},
		"a source that is no run name": {"{run: r1}", "{run: R1}", "spec.rescored.run is required"},
		"a replay source":              {"prices:", "source: {from: 2026-12-01T00:00:00Z, to: 2026-12-02T00:00:00Z, limit: 5}\n  prices:", "spec.source is only valid for replay"},
		"imported pairs":               {"prices:", "imported: {stableRevision: s1}\n  prices:", "spec.imported is only valid for import"},
		"a candidate":                  {"prices:", "candidate: {model: m, revision: c1}\n  prices:", "spec.candidate: a rescore takes"},
		"a candidate endpoint":         {"prices:", "candidate: {endpoint: cand}\n  prices:", "spec.candidate: a rescore takes"},
		"traffic":                      {"prices:", "traffic: real\n  prices:", "spec.traffic: a rescore takes"},
		"a candidate call limit":       {"requestsPerMinute: 60}", "requestsPerMinute: 60, maxOutputTokens: 100}", "and rescore makes none"},
		"a stable price":               {"{revision: free}", "{revision: p1, stable: {inputUSDPerMTok: 1}}", "rescore prices only the judge"},
		"a candidate price":            {"{revision: free}", "{revision: p1, candidate: {inputUSDPerMTok: 1}}", "rescore prices only the judge"},
	} {
		if !strings.Contains(run, c[0]) {
			t.Fatalf("%s: the base spec has no %q", name, c[0])
		}
		if _, err := ParseRun([]byte(strings.Replace(run, c[0], c[1], 1))); err == nil || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("a rescore spec with %s: %v, want an error with %q", name, err, c[2])
		}
	}
	shadow := strings.NewReplacer("mode: rescore", "mode: shadow", "prices:", "candidate: {endpoint: cand, model: m, revision: c1}\n  prices:", "requestsPerMinute: 60}", "requestsPerMinute: 60, maxOutputTokens: 100}").Replace(run)
	if _, err := ParseRun([]byte(shadow)); err == nil || !strings.Contains(err.Error(), "spec.rescored is only valid for rescore") {
		t.Fatalf("a shadow spec with spec.rescored: %v", err)
	}
}
