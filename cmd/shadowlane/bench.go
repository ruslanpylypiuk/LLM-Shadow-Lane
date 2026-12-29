package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/capture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/proxy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

type sinkFunc func(ctx context.Context, t *store.Trace) (int, error)

func (f sinkFunc) StoreTrace(ctx context.Context, t *store.Trace) (int, error) { return f(ctx, t) }

type benchRep struct {
	P50     float64 `json:"p50Ms"`
	P95     float64 `json:"p95Ms"`
	P99     float64 `json:"p99Ms"`
	Calls   int     `json:"calls"`
	Errors  int     `json:"errors"`
	Altered int     `json:"altered"`
}

type benchCondition struct {
	Name string     `json:"name"`
	What string     `json:"what"`
	Reps []benchRep `json:"reps"`
	// Median of the per-repetition percentiles, in milliseconds of client TTFT.
	P50 float64 `json:"p50Ms"`
	P95 float64 `json:"p95Ms"`
	P99 float64 `json:"p99Ms"`
	// AddedP95 is this condition's p95 minus the direct p95 in the same
	// repetition: median, minimum and maximum across repetitions.
	AddedP95 [3]float64       `json:"addedP95Ms"`
	Errors   int              `json:"errors"`
	Altered  int              `json:"altered"`
	Capture  map[string]int64 `json:"capture,omitempty"`

	url      string
	counters *funnel.Counters
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[len(s)/2]
}

// runBench measures client-side time to first token through the proxy
// against direct access, with the store healthy, hung, failing and with the
// capture slots exhausted. Everything runs in this process on loopback, so
// the numbers bound what the proxy adds, not what a network adds.
func runBench(ctx context.Context, args []string) error {
	c := newFlags("bench")
	var (
		calls   = c.fs.Int("calls", 2000, "streamed calls per condition per repetition")
		reps    = c.fs.Int("reps", 5, "interleaved repetitions")
		rate    = c.fs.Float64("rate", 200, "arrival rate, calls per second (open loop)")
		ttft    = c.fs.Duration("upstream-ttft", 20*time.Millisecond, "upstream delay before the first token")
		tick    = c.fs.Duration("upstream-token-interval", 2*time.Millisecond, "upstream delay between chunks")
		jsonOut = c.fs.String("json", "", "write the full result here")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	var cases []fixture.Case
	for _, cs := range fixture.Corpus(defaultSeed, 200) {
		if cs.Request.Stream && cs.Kind == "text" {
			cases = append(cases, cs)
		}
	}
	upstream := httptest.NewServer(fixture.NewServer(fixture.Options{Profile: "model", Cases: fixture.Corpus(defaultSeed, 200), TTFT: *ttft, TokenInterval: *tick}))
	defer upstream.Close()

	var real *store.Store
	if u, err := c.databaseURL(); err == nil {
		if real, err = store.Open(ctx, u, store.Options{MaxConns: 4}); err != nil {
			return err
		}
		defer real.Close()
		if _, err := real.Migrate(ctx); err != nil {
			return fmt.Errorf("bench database: %w", err)
		}
	}
	healthy, healthyWhat := capture.Sink(sinkFunc(func(context.Context, *store.Trace) (int, error) { return 0, nil })), "capture at 100%, in-memory store (no database URL given)"
	if real != nil {
		healthy, healthyWhat = real, "capture at 100%, traces written to PostgreSQL"
	}
	conds := []*benchCondition{
		{Name: "direct", What: "client to upstream, no proxy"},
		{Name: "capture_off", What: "through the proxy, capture disabled"},
		{Name: "capture_on", What: healthyWhat},
		{Name: "store_hung", What: "capture at 100%, every store write hangs until its timeout"},
		{Name: "store_down", What: "capture at 100%, every store write fails at once"},
		{Name: "slots_exhausted", What: "capture at 100% with one slot, so most requests find none free"},
	}
	sinks := map[string]capture.Sink{
		"capture_on": healthy,
		"store_hung": sinkFunc(func(ctx context.Context, _ *store.Trace) (int, error) { <-ctx.Done(); return 0, ctx.Err() }),
		"store_down": sinkFunc(func(context.Context, *store.Trace) (int, error) { return 0, errors.New("down") }),
	}
	sinks["slots_exhausted"] = sinks["store_hung"]
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, stop := context.WithCancel(context.Background())
	defer stop()
	var pools sync.WaitGroup
	conds[0].url = upstream.URL
	for _, cd := range conds[1:] {
		cfg, err := config.Parse([]byte(fmt.Sprintf("apiVersion: %s\nkind: Config\nserving:\n  stable: {baseURL: %q, revision: bench}\n", config.APIVersion, upstream.URL)))
		if err != nil {
			return err
		}
		cd.counters = &funnel.Counters{}
		var proc *capture.Processor
		if sink := sinks[cd.Name]; sink != nil {
			cfg.Capture.Enabled, cfg.Capture.SampleFraction = true, 1
			if cd.Name == "slots_exhausted" {
				cfg.Capture.Slots.Count = 1
			}
			proc = capture.NewProcessor(capture.Options{Route: "chat", StableRevision: "bench", PolicyRevision: "p1", Retention: time.Hour,
				Policy: privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn)}, sink, cd.counters)
		}
		p, err := proxy.New(cfg, proc, cd.counters, quiet)
		if err != nil {
			return err
		}
		pools.Go(func() { p.Run(pool) })
		srv := httptest.NewServer(p)
		defer srv.Close()
		cd.url = srv.URL
	}

	hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 512, DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext}}
	interval := time.Duration(float64(time.Second) / *rate)
	one := func(cd *benchCondition) benchRep {
		var (
			mu   sync.Mutex
			rep  benchRep
			ttfs []float64
			wg   sync.WaitGroup
		)
		start := time.Now()
		for i := 0; i < *calls && ctx.Err() == nil; i++ {
			time.Sleep(time.Until(start.Add(time.Duration(i) * interval)))
			wg.Go(func() {
				r := call(ctx, hc, cd.url, &cases[i%len(cases)])
				mu.Lock()
				defer mu.Unlock()
				rep.Calls++
				switch {
				case r.Err != nil || r.TTFT == nil:
					rep.Errors++
				case r.Altered:
					rep.Altered++
				default:
					ttfs = append(ttfs, float64(*r.TTFT)/float64(time.Millisecond))
				}
			})
		}
		wg.Wait()
		if len(ttfs) > 0 {
			sort.Float64s(ttfs)
			rep.P50, rep.P95, rep.P99 = eval.Percentile(ttfs, 50), eval.Percentile(ttfs, 95), eval.Percentile(ttfs, 99)
		}
		return rep
	}
	fmt.Printf("%d CPUs · %s/%s · %s · %d calls x %d reps per condition at %.0f/s · upstream TTFT %s, token interval %s\n",
		runtime.NumCPU(), runtime.GOOS, runtime.GOARCH, runtime.Version(), *calls, *reps, *rate, *ttft, *tick)
	one(conds[0]) // warm connections and caches; not recorded
	for r := range *reps {
		// Rotate the order so no condition always runs first or last.
		for i := range conds {
			cd := conds[(i+r)%len(conds)]
			cd.Reps = append(cd.Reps, one(cd))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	stop()
	pools.Wait()

	fmt.Printf("\n%-16s %9s %9s %9s   %-28s %s\n", "condition", "p50 ms", "p95 ms", "p99 ms", "added p95 ms (median, range)", "errors/altered")
	for _, cd := range conds {
		var p50, p95, p99, added []float64
		for i, rep := range cd.Reps {
			p50, p95, p99 = append(p50, rep.P50), append(p95, rep.P95), append(p99, rep.P99)
			added = append(added, rep.P95-conds[0].Reps[i].P95)
			cd.Errors += rep.Errors
			cd.Altered += rep.Altered
		}
		sort.Float64s(added)
		cd.P50, cd.P95, cd.P99 = median(p50), median(p95), median(p99)
		cd.AddedP95 = [3]float64{median(added), added[0], added[len(added)-1]}
		if cd.counters != nil {
			cd.Capture = map[string]int64{}
			for _, e := range []funnel.Event{funnel.Incoming, funnel.Sampled, funnel.SlotUnavailable, funnel.HandedOff, funnel.Stored, funnel.StoreError, funnel.CircuitOpen} {
				cd.Capture[e.String()] = cd.counters.Get(e)
			}
		}
		fmt.Printf("%-16s %9.2f %9.2f %9.2f   %+6.2f (%+.2f to %+.2f) %12d/%d\n", cd.Name, cd.P50, cd.P95, cd.P99,
			cd.AddedP95[0], cd.AddedP95[1], cd.AddedP95[2], cd.Errors, cd.Altered)
	}
	fmt.Println("\nTTFT is measured at the client. Added p95 compares each condition with direct access in the same repetition.")
	if *jsonOut == "" {
		return nil
	}
	return writeFile(*jsonOut, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"schema": "shadowlane.bench/v1", "version": version, "cpus": runtime.NumCPU(), "os": runtime.GOOS, "arch": runtime.GOARCH,
			"go": runtime.Version(), "calls": *calls, "reps": *reps, "ratePerSecond": *rate,
			"upstreamTtftMs": ttft.Milliseconds(), "upstreamTokenIntervalMs": tick.Milliseconds(),
			"note":       "single machine, loopback, client and servers share CPUs",
			"conditions": conds,
		})
	})
}
