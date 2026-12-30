package report

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"sort"
	"strings"
	"time"
)

// JSON writes the content-free evidence document.
func (r *Report) JSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

func pct(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *v*100)
}

func msf(v *float64) string {
	if v == nil {
		return "–"
	}
	return fmt.Sprintf("%.0f", *v)
}

func usd(micro int64) string {
	return fmt.Sprintf("$%.4f", float64(micro)/1e6)
}

func signed(v float64) string {
	return fmt.Sprintf("%+.0f", v)
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

func (r *Report) metric(name string) *LatencyMetric {
	for i := range r.Evidence.Latency.Metrics {
		if r.Evidence.Latency.Metrics[i].Metric == name {
			return &r.Evidence.Latency.Metrics[i]
		}
	}
	return nil
}

// Text writes a terminal summary.
func (r *Report) Text(w io.Writer) {
	id, ev := r.Identity, r.Evidence
	o, reg := ev.Outcomes, ev.Regression
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	p("run          %s (%s, %s, %s traffic)", id.Name, id.Mode, r.Validity.State, r.Provenance.Traffic)
	p("compared     stable %s  vs  candidate %s (%s)", id.Stable.Revision, id.Candidate.Revision, id.Candidate.Model)
	if reg.Rate.Rate == nil {
		p("regressions  none evaluated (%d selected)", o.Selected)
	} else {
		p("regressions  %d / %d evaluated = %s (95%% CI %s to %s)", reg.Numerator, reg.Denominator, pct(reg.Rate.Rate), pct(reg.CILow), pct(reg.CIHigh))
	}
	p("coverage     %s of %d selected · sensitivity range %s to %s", pct(reg.Coverage), o.Selected, pct(reg.SensitivityLow), pct(reg.SensitivityHigh))
	p("outcomes     %d improvements · %d ties · %d unresolved · %d candidate failures · %d not run · %d pending",
		o.Improvements, o.Ties, o.Unresolved, o.CandidateFailures, o.NotRun, o.Pending)
	if d := ev.Diagnostic; d != nil {
		p("diagnostic   %d masked requests, outside the headline: %d regressions · %d improvements · %d ties",
			d.Selected, d.Regressions, d.Improvements, d.Ties)
	}
	for _, k := range sortedKeys(o.Reasons) {
		p("               %-40s %d", k, o.Reasons[k])
	}
	if len(o.RegressionCodes) > 0 {
		var parts []string
		for _, k := range sortedKeys(o.RegressionCodes) {
			parts = append(parts, fmt.Sprintf("%s %d", k, o.RegressionCodes[k]))
		}
		p("why          %s", strings.Join(parts, " · "))
	}
	if d := reg.Direction; d.PValue != nil {
		p("direction    %d worse vs %d better, p = %.3f (%s)", d.Regressions, d.Improvements, *d.PValue, d.Method)
	}
	if j := ev.Judge; j != nil {
		p("judge        %d pairs · order agreement %s · swap disagreements %d · first-position rate %s",
			j.Pairs, pct(j.OrderAgreement), j.SwapDisagreements, pct(j.FirstPositionRate))
	}
	if n := ev.NoiseFloor; n != nil {
		p("noise floor  %s (%d / %d) from A/A run %s", pct(n.Rate.Rate), n.Numerator, n.Denominator, n.Run)
		if x := n.Excess; x != nil {
			p("             the regression rate is %+.1f points from it (95%% CI %+.1f to %+.1f)", x.Delta*100, x.CILow*100, x.CIHigh*100)
		}
	}
	for _, name := range []string{"ttft", "total"} {
		if m := r.metric(name); m != nil && m.P95 != nil {
			p("%-12s p50 %.0f -> %.0f ms · p95 %.0f -> %.0f ms (delta %s ms, CI %s to %s) · %d pairs",
				name, m.P50.Stable, m.P50.Candidate, m.P95.Stable, m.P95.Candidate, signed(m.P95.Delta), signed(m.P95.CILow), signed(m.P95.CIHigh), m.Pairs)
		}
	}
	c := ev.Cost
	if c.Savings != nil {
		p("cost         candidate is %s cheaper on %d priced pairs (prices %s, declared)", pct(c.Savings), c.PricedPairs, c.PriceRevision)
	}
	p("spend        candidate %s · judge %s · unknown %s · budget %s", usd(c.CandidateSpentMicroUSD), usd(c.JudgeSpentMicroUSD), usd(c.UnknownMicroUSD), usd(c.BudgetMicroUSD))
	if f := ev.Funnel; f.Available {
		get := func(name string) int64 {
			for _, e := range f.Events {
				if e.Event == name {
					return e.Total
				}
			}
			return 0
		}
		p("funnel       %d incoming · %d sampled · %d handed off · %d stored · %d admitted (all traffic in the window)",
			get("incoming"), get("sampled"), get("handed_off"), get("stored"), get("admitted"))
	}
	if a := r.Advisory; a != nil {
		p("advisory     %s: %s", strings.ToUpper(a.Status), strings.Join(a.Reasons, "; "))
		if a.AdditionalSamples != nil {
			p("             about %d more evaluated pairs needed if the observed rate holds", *a.AdditionalSamples)
		}
	}
	for _, wn := range r.Validity.Warnings {
		p("warning      %s", wn)
	}
}

//go:embed report.html.tmpl
var htmlTemplate string

// maxHTMLCases bounds the case table so a large run still opens in a browser.
const maxHTMLCases = 2000

var tmpl = template.Must(template.New("report").Funcs(template.FuncMap{
	"pct": pct, "ms": msf, "usd": usd, "signed": signed,
	"points": func(v float64) string { return fmt.Sprintf("%+.1f", v*100) },
	"pctv":   func(v float64) string { return pct(&v) },
	"short": func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	},
	"when": func(t *time.Time) string {
		if t == nil {
			return "–"
		}
		return t.UTC().Format("2006-01-02 15:04:05Z")
	},
	"at":     func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
	"join":   func(s []string) string { return strings.Join(s, ", ") },
	"upper":  strings.ToUpper,
	"keys":   sortedKeys,
	"deref":  func(v *float64) float64 { return *v },
	"derefi": func(v *int) int { return *v },
	"barw": func(part, whole int) float64 {
		if whole == 0 {
			return 0
		}
		return 100 * float64(part) / float64(whole)
	},
	"human": func(outcome string) string { return strings.ReplaceAll(outcome, "_", " ") },
}).Parse(htmlTemplate))

type htmlData struct {
	*Report
	Payloads  bool
	Cases     []Case
	Truncated int
	TTFT      *LatencyMetric
}

// HTML writes a self-contained page. With payloads, each case carries its
// sanitized text; that file is private and must be handled like the traces.
func (r *Report) HTML(w io.Writer, payloads bool) error {
	d := htmlData{Report: r, Payloads: payloads, Cases: r.Cases, TTFT: r.metric("ttft")}
	if len(d.Cases) > maxHTMLCases {
		d.Truncated = len(d.Cases) - maxHTMLCases
		d.Cases = d.Cases[:maxHTMLCases]
	}
	return tmpl.Execute(w, d)
}
