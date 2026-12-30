package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The dashboard is a file nobody compiles. This keeps its queries on metric
// names the code still declares.
func TestDashboardUsesDeclaredMetrics(t *testing.T) {
	raw, err := os.ReadFile("../../charts/shadowlane/dashboards/shadowlane.json")
	if err != nil {
		t.Fatal(err)
	}
	var dash struct {
		Panels []struct {
			Targets []struct{ Expr string }
		}
	}
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	for _, root := range []string{".", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			source.Write(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	name := regexp.MustCompile(`shadowlane_[a-z_]+`)
	seen := 0
	for _, p := range dash.Panels {
		for _, target := range p.Targets {
			for _, m := range name.FindAllString(target.Expr, -1) {
				seen++
				if !strings.Contains(source.String(), `"`+strings.TrimSuffix(m, "_bucket")+`"`) {
					t.Errorf("the dashboard queries %s, which the code does not declare", m)
				}
			}
		}
	}
	if seen < 10 {
		t.Fatalf("found only %d metric references in the dashboard", seen)
	}
}
