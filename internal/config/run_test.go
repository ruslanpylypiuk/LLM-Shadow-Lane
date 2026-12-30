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
