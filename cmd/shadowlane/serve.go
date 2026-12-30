package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/capture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/proxy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/runner"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/telemetry"
)

// admin serves health, readiness and metrics on the internal listener.
// Readiness reflects only this process: it never depends on the database.
func admin(addr string, reg *prometheus.Registry, ready *atomic.Bool) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ready")
	})
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
}

func registry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "shadowlane_build_info", Help: "Build version.",
		ConstLabels: prometheus.Labels{"version": version}}, func() float64 { return 1 }))
	return reg
}

func listen(srv *http.Server, errs chan<- error) {
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("listener %s: %w", srv.Addr, err)
		}
	}()
}

func runProxy(ctx context.Context, args []string) error {
	c := newFlags("proxy")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	log := logger()
	tracer, stopTracing, err := telemetry.Setup(ctx, "shadowlane-proxy", version)
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	counters := &funnel.Counters{}
	reg := registry()
	reg.MustRegister(counters)

	var (
		st   *store.Store
		proc *capture.Processor
	)
	if cfg.Capture.Enabled {
		// The pool is lazy: a database that is down at start does not stop
		// the proxy from serving. Captures are dropped and counted instead.
		if st, err = c.open(ctx, int32(cfg.Capture.Workers)+1); err != nil {
			return err
		}
		defer st.Close()
		proc = capture.NewProcessor(capture.Options{
			Route: cfg.Serving.Route, StableRevision: cfg.Serving.Stable.Revision, PolicyRevision: cfg.Capture.PolicyRevision,
			Retention: cfg.Capture.Retention.Payloads.D(), Policy: privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn),
			Tracer: tracer,
		}, st, counters)
	}
	p, err := proxy.New(cfg, proc, counters, log)
	if err != nil {
		return err
	}
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "shadowlane_capture_slots_active", Help: "Capture slots in use."},
		func() float64 { return float64(p.ActiveSlots()) }))

	poolCtx, stopPool := context.WithCancel(context.Background())
	poolDone := make(chan struct{})
	go func() { p.Run(poolCtx); close(poolDone) }()

	bootID, started := store.NewID(), time.Now()
	snapshot := func() {
		if st == nil {
			return
		}
		b, _ := json.Marshal(counters.Snapshot())
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := st.StoreSnapshot(sctx, bootID, started, b); err != nil {
			log.Warn("counter snapshot failed", "error", err.Error())
		}
	}
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-poolCtx.Done():
				return
			case <-t.C:
				snapshot()
			}
		}
	}()

	var ready atomic.Bool
	ready.Store(true)
	errs := make(chan error, 2)
	// No write timeout: a completion may stream for minutes. Slow or stuck
	// upstreams are bounded by the proxy's own header and idle timeouts.
	srv := &http.Server{Addr: cfg.Serving.Listen, Handler: p, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	adm := admin(cfg.Serving.AdminListen, reg, &ready)
	listen(srv, errs)
	listen(adm, errs)
	log.Info("proxy started", "listen", cfg.Serving.Listen, "admin", cfg.Serving.AdminListen, "capture", cfg.Capture.Enabled, "tracing", tracer != nil,
		"stable_revision", cfg.Serving.Stable.Revision, "version", version)

	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	// Order matters: stop taking requests and let streams finish first, then
	// drain the capture pool, then write the last counters.
	ready.Store(false)
	shut, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	srv.Shutdown(shut) //nolint:errcheck
	stopPool()
	<-poolDone
	snapshot()
	stopTracing(shut)  //nolint:errcheck
	adm.Shutdown(shut) //nolint:errcheck
	log.Info("proxy stopped")
	return err
}

func runWorker(ctx context.Context, args []string) error {
	c := newFlags("worker")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	st, err := c.open(ctx, int32(cfg.Worker.Concurrency)+3)
	if err != nil {
		return err
	}
	defer st.Close()
	client, err := runner.NewClient(cfg.Endpoints)
	if err != nil {
		return err
	}
	log, reg := logger(), registry()
	tracer, stopTracing, err := telemetry.Setup(ctx, "shadowlane-worker", version)
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	host, _ := os.Hostname()
	w := &runner.Worker{
		Store: st, Client: client, Policy: privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn),
		Owner: host + "/" + store.NewID()[:8], Lease: cfg.Worker.Lease.D(), Workers: cfg.Worker.Concurrency,
		Log: log, Metrics: runner.NewMetrics(reg), Tracer: tracer,
	}
	var ready atomic.Bool
	ready.Store(true)
	errs := make(chan error, 1)
	adm := admin(cfg.Worker.AdminListen, reg, &ready)
	listen(adm, errs)
	log.Info("worker started", "owner", w.Owner, "concurrency", w.Workers, "tracing", tracer != nil, "version", version)
	done := make(chan struct{})
	wctx, cancel := context.WithCancel(ctx)
	go func() { w.Run(wctx); close(done) }()
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	ready.Store(false)
	cancel()
	<-done
	shut, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShut()
	stopTracing(shut)  //nolint:errcheck
	adm.Shutdown(shut) //nolint:errcheck
	log.Info("worker stopped")
	return err
}

// defaultSeed makes every fixture role agree on the corpus without flags.
const defaultSeed = 20261229

func parseFaults(spec string) (map[string]fixture.Fault, error) {
	out := map[string]fixture.Fault{}
	for _, part := range strings.Split(spec, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		id, fault, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("fault %q: want case=fault", part)
		}
		out[id] = fixture.Fault(fault)
	}
	return out, nil
}

func runFixture(ctx context.Context, args []string) error {
	c := newFlags("fixture")
	var (
		o        fixture.Options
		addr     = c.fs.String("listen", ":8080", "listen address")
		seed     = c.fs.Uint64("seed", defaultSeed, "corpus seed; must match the load generator")
		n        = c.fs.Int("cases", 400, "number of corpus cases this server knows")
		faults   = c.fs.String("faults", "", "comma-separated case=fault, for example c-001=bad_json; * is every case")
		ttft     = c.fs.Duration("ttft", 0, "delay before the first token")
		interval = c.fs.Duration("token-interval", 0, "delay between stream chunks")
	)
	c.fs.StringVar(&o.Profile, "profile", "model", "model, judge or tripwire")
	c.fs.Float64Var(&o.FaultRate, "fault-rate", 0, "share of text cases answered wrongly")
	c.fs.StringVar(&o.TripwireURL, "tripwire-url", "", "URL a destructive tool call points at")
	c.fs.Float64Var(&o.JudgeFirstBias, "judge-first-bias", 0, "share of comparisons the judge answers A regardless of content")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	var err error
	if o.Faults, err = parseFaults(*faults); err != nil {
		return err
	}
	o.Cases, o.TTFT, o.TokenInterval = fixture.Corpus(*seed, *n), *ttft, *interval
	srv := &http.Server{Addr: *addr, Handler: fixture.NewServer(o), ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	errs := make(chan error, 1)
	listen(srv, errs)
	logger().Info("fixture started", "profile", o.Profile, "listen", *addr, "cases", *n)
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shut) //nolint:errcheck
		return nil
	case err := <-errs:
		return err
	}
}
