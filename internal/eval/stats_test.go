package eval

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

type goldens struct {
	Wilson []struct {
		K, N       int
		Confidence float64
		Lo, Hi     float64
	}
	Binom []struct {
		K, N int
		P    float64
	}
	Z []struct{ Confidence, Z float64 }
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

// The reference values come from SciPy (tools/gen_stats_goldens.py).
func TestAgainstSciPy(t *testing.T) {
	raw, err := os.ReadFile("testdata/stats_goldens.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldens
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Wilson) == 0 || len(g.Binom) == 0 {
		t.Fatal("empty goldens")
	}
	for _, c := range g.Z {
		if !near(ZFor(c.Confidence), c.Z) {
			t.Errorf("z(%v) = %v, want %v", c.Confidence, ZFor(c.Confidence), c.Z)
		}
	}
	for _, c := range g.Wilson {
		lo, hi, ok := Wilson(c.K, c.N, c.Confidence)
		if !ok || !near(lo, c.Lo) || !near(hi, c.Hi) {
			t.Errorf("Wilson(%d, %d, %v) = [%v, %v], want [%v, %v]", c.K, c.N, c.Confidence, lo, hi, c.Lo, c.Hi)
		}
	}
	for _, c := range g.Binom {
		if p := BinomTest(c.K, c.N); !near(p, c.P) {
			t.Errorf("BinomTest(%d, %d) = %v, want %v", c.K, c.N, p, c.P)
		}
	}
}

// The reference case is from Newcombe (1998), method 10: 56/70 against 48/80.
func TestDiffInterval(t *testing.T) {
	d, lo, hi, ok := DiffInterval(56, 70, 48, 80, 0.95)
	if !ok || math.Abs(d-0.2) > 1e-9 || math.Abs(lo-0.0524) > 5e-5 || math.Abs(hi-0.3339) > 5e-5 {
		t.Fatalf("DiffInterval = %v [%v, %v] %v, want 0.2 [0.0524, 0.3339]", d, lo, hi, ok)
	}
	if _, _, _, ok := DiffInterval(1, 10, 0, 0, 0.95); ok {
		t.Fatal("an empty sample has no interval")
	}
}

func TestWilsonUndefined(t *testing.T) {
	if _, _, ok := Wilson(0, 0, 0.95); ok {
		t.Fatal("no trials, no interval")
	}
}

func TestPercentileNearestRank(t *testing.T) {
	xs := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for p, want := range map[float64]float64{50: 50, 95: 100, 90: 90, 1: 10, 100: 100} {
		if got := Percentile(xs, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if Percentile([]float64{7}, 95) != 7 {
		t.Error("single value")
	}
}

func TestPairedPercentileDelta(t *testing.T) {
	n := 400
	stable, cand := make([]float64, n), make([]float64, n)
	for i := range n {
		stable[i] = 100 + float64(i%50)
		cand[i] = stable[i] + 40
	}
	d := PairedPercentileDelta(stable, cand, 95, 0.95, 500, 1)
	if d.Delta != 40 || d.Lo != 40 || d.Hi != 40 {
		t.Fatalf("a constant shift must give an exact delta and a degenerate interval: %+v", d)
	}
	again := PairedPercentileDelta(stable, cand, 95, 0.95, 500, 1)
	if d != again {
		t.Fatal("the bootstrap must be reproducible for a given seed")
	}
}

func TestKappa(t *testing.T) {
	if k, ok := Kappa([][]int{{10, 0, 0}, {0, 10, 0}, {0, 0, 10}}); !ok || !near(k, 1) {
		t.Errorf("perfect agreement: %v %v", k, ok)
	}
	// Textbook example: po = 0.7, pe = 0.5, kappa = 0.4.
	if k, ok := Kappa([][]int{{20, 5}, {10, 15}}); !ok || !near(k, 0.4) {
		t.Errorf("kappa = %v, want 0.4", k)
	}
	if _, ok := Kappa([][]int{{5, 0}, {0, 0}}); ok {
		t.Error("kappa is undefined when chance agreement is total")
	}
}

func TestSampleSizes(t *testing.T) {
	if n := SampleSize(0.03, 0.01, 0.95); n != 1118 {
		t.Errorf("SampleSize = %d, want 1118", n)
	}
	n := SamplesToClear(0.03, 0.05, 0.95)
	_, hi, _ := Wilson(int(math.Round(0.03*float64(n))), n, 0.95)
	if n == 0 || hi > 0.05 {
		t.Errorf("SamplesToClear = %d with upper bound %v", n, hi)
	}
	if SamplesToClear(0.06, 0.05, 0.95) != 0 {
		t.Error("a rate above the limit can never clear it")
	}
}
