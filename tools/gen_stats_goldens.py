"""Generate reference values for internal/eval/stats_test.go.

Run: uv run --with scipy==1.15.2 tools/gen_stats_goldens.py > internal/eval/testdata/stats_goldens.json

The Go statistics are hand-written; these values come from SciPy so the tests
compare against an independent implementation.
"""
import json
from scipy.stats import binomtest, norm

wilson = []
for k, n in [(0, 1), (1, 1), (0, 100), (3, 100), (10, 296), (304, 9800), (50, 100), (99, 100), (100, 100), (7, 13), (1, 2000)]:
    for conf in (0.90, 0.95, 0.99):
        ci = binomtest(k, n).proportion_ci(confidence_level=conf, method="wilson")
        wilson.append({"k": k, "n": n, "confidence": conf, "lo": ci.low, "hi": ci.high})

binom = []
for k, n in [(0, 0), (0, 1), (3, 5), (5, 10), (12, 20), (30, 40), (3, 30), (55, 100), (260, 500), (0, 12), (41, 41)]:
    p = 1.0 if n == 0 else binomtest(k, n, 0.5).pvalue
    binom.append({"k": k, "n": n, "p": p})

z = [{"confidence": c, "z": float(norm.ppf(1 - (1 - c) / 2))} for c in (0.90, 0.95, 0.99)]
print(json.dumps({"wilson": wilson, "binom": binom, "z": z}, indent=1))
