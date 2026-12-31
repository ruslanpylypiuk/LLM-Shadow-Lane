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
