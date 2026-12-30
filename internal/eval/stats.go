// Package eval scores a pair of answers: deterministic checks first, then a
// blind pairwise judge in both orders, and the statistics that go with them.
package eval

import (
	"math"
	"math/rand/v2"
	"sort"
)

// ZFor returns the two-sided normal quantile for the supported confidences.
func ZFor(confidence float64) float64 {
	switch confidence {
	case 0.90:
		return 1.6448536269514722
	case 0.99:
		return 2.5758293035489004
	default:
		return 1.959963984540054
	}
}

// Wilson returns the Wilson score interval for k successes in n trials.
// ok is false when n is zero: there is no rate to bound.
func Wilson(k, n int, confidence float64) (lo, hi float64, ok bool) {
	if n <= 0 {
		return 0, 0, false
	}
	z := ZFor(confidence)
	p := float64(k) / float64(n)
	nf := float64(n)
	denom := 1 + z*z/nf
	centre := (p + z*z/(2*nf)) / denom
	half := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / denom
	lo, hi = centre-half, centre+half
	if k == 0 {
		lo = 0
	}
	if k == n {
		hi = 1
	}
	return math.Max(0, lo), math.Min(1, hi), true
}

// DiffInterval returns the difference of two rates, k1/n1 - k2/n2, with
// Newcombe's interval built from the two Wilson intervals. It treats the two
// samples as independent. ok is false when either sample is empty.
func DiffInterval(k1, n1, k2, n2 int, confidence float64) (d, lo, hi float64, ok bool) {
	l1, u1, ok1 := Wilson(k1, n1, confidence)
	l2, u2, ok2 := Wilson(k2, n2, confidence)
	if !ok1 || !ok2 {
		return 0, 0, 0, false
	}
	p1, p2 := float64(k1)/float64(n1), float64(k2)/float64(n2)
	d = p1 - p2
	return d, d - math.Hypot(p1-l1, u2-p2), d + math.Hypot(u1-p1, p2-l2), true
}

func logChoose(n, k int) float64 {
	a, _ := math.Lgamma(float64(n + 1))
	b, _ := math.Lgamma(float64(k + 1))
	c, _ := math.Lgamma(float64(n - k + 1))
	return a - b - c
}

// BinomTest returns the exact two-sided p-value for k successes in n trials
// against p = 1/2: the total probability of outcomes no more likely than k.
// It answers "is the candidate worse more often than it is better" when k is
// regressions and n is regressions plus improvements.
func BinomTest(k, n int) float64 {
	if n == 0 {
		return 1
	}
	logHalf := float64(n) * math.Log(0.5)
	pk := logChoose(n, k) + logHalf
	total := 0.0
	for i := 0; i <= n; i++ {
		pi := logChoose(n, i) + logHalf
		// The relative tolerance matches SciPy's binomtest.
		if pi <= pk+1e-7*math.Abs(pk) {
			total += math.Exp(pi)
		}
	}
	return math.Min(1, total)
}

// Percentile returns the nearest-rank percentile (0 < p <= 100) of xs.
// xs must be sorted and non-empty.
func Percentile(sorted []float64, p float64) float64 {
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

func sortedCopy(xs []float64) []float64 {
	out := append([]float64(nil), xs...)
	sort.Float64s(out)
	return out
}

// PairedDelta is the difference of a percentile between matched samples with
// a percentile-bootstrap interval. Pairs are resampled together, which keeps
// the correlation between the two arms on the same request.
type PairedDelta struct {
	Stable, Candidate float64
	Delta             float64
	Lo, Hi            float64
}

// PairedPercentileDelta computes candidate minus stable at percentile p.
// The interval is seeded, so a report can be regenerated exactly.
func PairedPercentileDelta(stable, candidate []float64, p, confidence float64, resamples int, seed uint64) PairedDelta {
	n := len(stable)
	d := PairedDelta{
		Stable:    Percentile(sortedCopy(stable), p),
		Candidate: Percentile(sortedCopy(candidate), p),
	}
	d.Delta = d.Candidate - d.Stable
	rng := rand.New(rand.NewPCG(seed, 0xb007))
	deltas := make([]float64, resamples)
	s, c := make([]float64, n), make([]float64, n)
	for r := range resamples {
		for i := range n {
			j := rng.IntN(n)
			s[i], c[i] = stable[j], candidate[j]
		}
		sort.Float64s(s)
		sort.Float64s(c)
		deltas[r] = Percentile(c, p) - Percentile(s, p)
	}
	sort.Float64s(deltas)
	alpha := (1 - confidence) / 2
	d.Lo = Percentile(deltas, 100*alpha)
	d.Hi = Percentile(deltas, 100*(1-alpha))
	return d
}

// Kappa is Cohen's kappa for a square confusion matrix m[truth][predicted].
// ok is false when agreement by chance is total and kappa is undefined.
func Kappa(m [][]int) (kappa float64, ok bool) {
	k := len(m)
	total := 0
	rows, cols := make([]int, k), make([]int, k)
	agree := 0
	for i := range k {
		for j := range k {
			total += m[i][j]
			rows[i] += m[i][j]
			cols[j] += m[i][j]
		}
		agree += m[i][i]
	}
	if total == 0 {
		return 0, false
	}
	po := float64(agree) / float64(total)
	pe := 0.0
	for i := range k {
		pe += float64(rows[i]) / float64(total) * float64(cols[i]) / float64(total)
	}
	if pe >= 1 {
		return 0, false
	}
	return (po - pe) / (1 - pe), true
}

// SampleSize is the number of evaluated pairs needed for a Wald half-width d
// around an expected rate p. It is a planning figure, printed by the replay
// dry run so the sample is fixed before anyone looks at results.
func SampleSize(p, d, confidence float64) int {
	z := ZFor(confidence)
	return int(math.Ceil(z * z * p * (1 - p) / (d * d)))
}

// SamplesToClear estimates how many evaluated pairs are needed for the Wilson
// upper bound to fall to the limit if the observed rate holds. It returns 0
// when the observed rate is at or above the limit: no sample size will pass.
func SamplesToClear(rate, limit, confidence float64) int {
	if rate >= limit {
		return 0
	}
	lo, hi := 1, 1<<24
	for lo < hi {
		mid := (lo + hi) / 2
		_, upper, _ := Wilson(int(math.Round(rate*float64(mid))), mid, confidence)
		if upper <= limit {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
