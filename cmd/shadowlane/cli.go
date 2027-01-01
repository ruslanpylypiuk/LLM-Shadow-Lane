package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/report"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/runner"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

func loadRun(path string) (*config.Run, error) {
	if path == "" {
		return nil, errors.New("no run spec: pass -f <file>, or -f - for standard input")
	}
	data, err := readFile(path)
	if err != nil {
		return nil, err
	}
	return config.ParseRun(data)
}

func runValidate(_ context.Context, args []string) error {
	c := newFlags("validate")
	runFile := c.fs.String("f", "", "run spec to validate against the config")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	fmt.Printf("config ok: stable %s, capture enabled=%t, %d endpoints\n", cfg.Serving.Stable.Revision, cfg.Capture.Enabled, len(cfg.Endpoints))
	if *runFile == "" {
		return nil
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	frozen, err := plan.Freeze(cfg, r)
	if err != nil {
		return err
	}
	fmt.Printf("run ok: %s (%s), spec %s\n", r.Metadata.Name, r.Spec.Mode, frozen.SpecDigest)
	return nil
}

func runMigrate(ctx context.Context, args []string) error {
	c := newFlags("migrate")
	wait := c.fs.Duration("wait", 0, "keep retrying this long while the database is not reachable")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	deadline := time.Now().Add(*wait)
	for {
		applied, err := st.Migrate(ctx)
		if err == nil {
			fmt.Printf("schema up to date (%d applied now)\n", len(applied))
			roles, err := st.Roles(ctx)
			if err != nil {
				return err
			}
			if len(roles) == 0 {
				fmt.Println("scoped roles: none exist, and this user may not create them")
			} else if len(roles) < 3 {
				fmt.Printf("scoped roles: only %s exist, and this user may not create the rest\n", strings.Join(roles, ", "))
			} else {
				fmt.Println("scoped roles: rights reset for", strings.Join(roles, ", "))
			}
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

func runOpen(ctx context.Context, args []string) error {
	c := newFlags("open")
	runFile := c.fs.String("f", "", "run spec")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	if r.Spec.Mode != "shadow" {
		return errors.New("open starts shadow runs; use replay, import or rescore for the other modes")
	}
	if !cfg.Capture.Enabled {
		return errors.New("capture is disabled in the deployment config, so a shadow run would admit nothing")
	}
	frozen, err := plan.Freeze(cfg, r)
	if err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	run, err := st.CreateRun(ctx, frozen, nil)
	if err != nil {
		return err
	}
	fmt.Printf("run %s is %s: admitting exact captures of stable %s until %s or %d members\n",
		run.Name, run.Status, run.StableRevision, run.Deadline.UTC().Format(time.RFC3339), run.MaxMembers)
	return nil
}

func byName(ctx context.Context, name string, args []string, fn func(st *store.Store, run string) error) error {
	c := newFlags(name)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if c.fs.NArg() != 1 {
		return fmt.Errorf("usage: shadowlane %s <run>", name)
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	return fn(st, c.fs.Arg(0))
}

func runClose(ctx context.Context, args []string) error {
	return byName(ctx, "close", args, func(st *store.Store, run string) error {
		if err := st.CloseRun(ctx, run); err != nil {
			return err
		}
		fmt.Printf("run %s closed: no new members; admitted members keep draining\n", run)
		return nil
	})
}

func runCancel(ctx context.Context, args []string) error {
	return byName(ctx, "cancel", args, func(st *store.Store, run string) error {
		if err := st.CancelRun(ctx, run); err != nil {
			return err
		}
		fmt.Printf("run %s cancelled: no new calls. Calls already made are not refunded.\n", run)
		return nil
	})
}

func runReplay(ctx context.Context, args []string) error {
	c := newFlags("replay")
	var (
		runFile  = c.fs.String("f", "", "run spec")
		dry      = c.fs.Bool("dry-run", false, "select members and price the worst case; send nothing")
		digest   = c.fs.String("plan", "", "plan digest from a dry run; starts the replay")
		manifest = c.fs.String("manifest", "", "with --dry-run, write the manifest JSON here")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if *dry == (*digest != "") {
		return errors.New("pass exactly one of --dry-run or --plan <digest>")
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	if !*dry {
		run, err := plan.Apply(ctx, st, cfg, r, *digest)
		if err != nil {
			return err
		}
		fmt.Printf("replay %s started with %d members (plan %s)\n", run.Name, run.Admitted, *digest)
		return nil
	}
	// With the manifest on standard output, the summary moves to standard error.
	out := io.Writer(os.Stdout)
	if *manifest == "-" {
		out = os.Stderr
	}
	m, _, err := plan.Build(ctx, st, cfg, r)
	if m != nil {
		fmt.Fprintf(out, "eligible traces   %d\nselected          %d (%d primary, %d diagnostic, %d duplicate inputs)\n",
			m.Eligible, m.Selected, m.Primary, m.Diagnostic, m.DuplicateInputs)
		fmt.Fprintf(out, "expected calls    %d (stable calls: 0)\nworst-case spend  %d micro-USD of %d allowed\n",
			m.ExpectedCalls, m.WorstCaseMicroUSD, m.BudgetMicroUSD)
		fmt.Fprintf(out, "sample size       %d evaluated pairs for ±%.1f points at an expected %.1f%% rate\n",
			m.SampleSize.Needed, m.SampleSize.HalfWidth*100, m.SampleSize.ExpectedRate*100)
		if *manifest != "" {
			if werr := writeFile(*manifest, func(w io.Writer) error {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(m)
			}); werr != nil {
				return werr
			}
		}
	}
	if err != nil {
		return fmt.Errorf("plan rejected, nothing was sent: %w", err)
	}
	fmt.Fprintf(out, "plan              %s\n", m.Digest)
	return nil
}

func runImport(ctx context.Context, args []string) error {
	c := newFlags("import")
	var (
		runFile = c.fs.String("f", "", "run spec with mode: import")
		pairs   = c.fs.String("pairs", "", "JSONL file with one {request, stable, candidate} object per line")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	data, err := readFile(*pairs)
	if err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	run, res, err := plan.Import(ctx, st, cfg, r, data)
	if res != nil {
		for _, s := range res.Skipped {
			fmt.Fprintf(os.Stderr, "line %d skipped: %s\n", s.Line, s.Reason)
		}
	}
	if err != nil {
		return err
	}
	if res == nil {
		fmt.Printf("run %s already holds this file: %d members, nothing was added\n", run.Name, run.Admitted)
		return nil
	}
	fmt.Printf("lines             %d\nimported          %d (%d primary, %d diagnostic)\nskipped           %d\n",
		res.Lines, run.Admitted, res.Primary, res.Diagnostic, len(res.Skipped))
	fmt.Printf("expected calls    0 candidate, at most %d judge\nworst-case spend  %d micro-USD of %d allowed\n",
		judgeCalls(r, run.Admitted), res.WorstCaseMicroUSD, r.Spec.Limits.MaxSpendMicroUSD)
	fmt.Printf("run %s is %s and waits for a worker: shadowlane status --wait 1h %s\n", run.Name, run.Status, run.Name)
	return nil
}

func runRescore(ctx context.Context, args []string) error {
	c := newFlags("rescore")
	runFile := c.fs.String("f", "", "run spec with mode: rescore")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	run, res, err := plan.Rescore(ctx, st, cfg, r)
	if err != nil {
		return err
	}
	source := r.Spec.Rescored.Run
	if res == nil {
		fmt.Printf("run %s already scores the answers of run %s again: %d members, nothing was added\n", run.Name, source, run.Admitted)
		return nil
	}
	fmt.Printf("members           %d, copied from run %s\nscorable          %d", res.Members, source, res.Scorable)
	if n := res.Members - res.Scorable; n > 0 {
		fmt.Printf(" (%d will not be judged: the answer failed, is missing or has expired)", n)
	}
	fmt.Println()
	fmt.Printf("expected calls    0 candidate, at most %d judge\nworst-case spend  %d micro-USD of %d allowed\n",
		judgeCalls(r, res.Scorable), res.WorstCaseMicroUSD, r.Spec.Limits.MaxSpendMicroUSD)
	fmt.Printf("payloads expire   from %s\n", res.EarliestExpiry.UTC().Format(time.RFC3339))
	if res.EarliestExpiry.Before(run.Deadline) {
		fmt.Printf("                  That is before the run's deadline of %s. A member a worker has not reached by then is not run.\n",
			run.Deadline.UTC().Format(time.RFC3339))
	}
	fmt.Printf("run %s is %s and waits for a worker: shadowlane status --wait 1h %s\n", run.Name, run.Status, run.Name)
	return nil
}

func judgeCalls(r *config.Run, members int) int {
	if r.Spec.Judge == nil {
		return 0
	}
	return 2 * members
}

func runStatus(ctx context.Context, args []string) error {
	c := newFlags("status")
	wait := c.fs.Duration("wait", 0, "wait up to this long for the named run to be sealed or cancelled")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	print := func(runs []*store.Run) {
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN\tMODE\tSTATUS\tMEMBERS\tPENDING\tSPENT\tRESERVED\tBUDGET\tDEADLINE")
		for _, r := range runs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\n", r.Name, r.Mode, r.Status, r.Admitted, r.Pending,
				r.Spent, r.Reserved, r.Budget, r.Deadline.UTC().Format(time.RFC3339))
		}
		tw.Flush()
	}
	if c.fs.NArg() == 0 {
		runs, err := st.Runs(ctx)
		if err != nil {
			return err
		}
		print(runs)
		return nil
	}
	deadline := time.Now().Add(*wait)
	for {
		run, err := st.Run(ctx, c.fs.Arg(0))
		if err != nil {
			return err
		}
		done := run.Status == "sealed" || (run.Status == "cancelled" && run.SealedAt != nil)
		if done || *wait == 0 {
			print([]*store.Run{run})
			return nil
		}
		if time.Now().After(deadline) {
			print([]*store.Run{run})
			return fmt.Errorf("run %s is still %s with %d members pending", run.Name, run.Status, run.Pending)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func runReport(ctx context.Context, args []string) error {
	c := newFlags("report")
	var (
		name     = c.fs.String("run", "", "run name")
		jsonOut  = c.fs.String("json", "", "write the content-free JSON report here (- for standard output)")
		htmlOut  = c.fs.String("html", "", "write the HTML report here (- for standard output)")
		payloads = c.fs.Bool("embed-payloads", false, "include sanitized request and answer text in the HTML; the file becomes private")
		exit     = c.fs.Bool("exit-code", false, "exit 0 on advisory pass, 1 on fail, 2 on inconclusive, 3 without an advisory policy")
		quiet    = c.fs.Bool("quiet", false, "do not print the text summary")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("usage: shadowlane report --run <run> [--json f] [--html f]")
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	in, err := report.Load(ctx, st, *name, *payloads && *htmlOut != "", version)
	if err != nil {
		return err
	}
	r, err := report.Compute(*in)
	if err != nil {
		return err
	}
	if *jsonOut != "" {
		if err := writeFile(*jsonOut, r.JSON); err != nil {
			return err
		}
	}
	if *htmlOut != "" {
		if err := writeFile(*htmlOut, func(w io.Writer) error { return r.HTML(w, *payloads) }); err != nil {
			return err
		}
	}
	if !*quiet && *jsonOut != "-" && *htmlOut != "-" {
		r.Text(os.Stdout)
	}
	if !*exit {
		return nil
	}
	switch {
	case r.Advisory == nil:
		return exitCode(3)
	case r.Advisory.Status == "pass":
		return nil
	case r.Advisory.Status == "fail":
		return exitCode(1)
	default:
		return exitCode(2)
	}
}

func runInspect(ctx context.Context, args []string) error {
	c := newFlags("inspect")
	var (
		name    = c.fs.String("run", "", "run name")
		trace   = c.fs.String("trace", "", "trace ID or a prefix of it")
		outcome = c.fs.String("outcome", "", "print every case with this outcome instead, for example regression")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || (*trace == "") == (*outcome == "") {
		return errors.New("usage: shadowlane inspect --run <run> (--trace <id> | --outcome <outcome>)")
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	in, err := report.Load(ctx, st, *name, true, version)
	if err != nil {
		return err
	}
	r, err := report.Compute(*in)
	if err != nil {
		return err
	}
	found := 0
	for _, cs := range r.Cases {
		if (*trace != "" && !strings.HasPrefix(cs.TraceID, *trace)) || (*outcome != "" && cs.Outcome != *outcome) {
			continue
		}
		found++
		fmt.Printf("#%d  %s  %s %s %s %v\n", cs.Ordinal, cs.TraceID, cs.Outcome, cs.Reason, cs.Source, cs.Codes)
		if cs.Task == "" {
			fmt.Println("  (text expired or purged)")
			continue
		}
		fmt.Printf("--- request\n%s--- stable (served)\n%s\n--- candidate (never served)\n%s\n\n", cs.Task, cs.Stable, cs.Candidate)
	}
	if found == 0 {
		return errors.New("no matching case")
	}
	return nil
}

func runCalibrate(ctx context.Context, args []string) error {
	c := newFlags("calibrate")
	runFile := c.fs.String("f", "", "run spec whose judge should be calibrated")
	jsonOut := c.fs.String("json", "", "write the calibration result here")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	r, err := loadRun(*runFile)
	if err != nil {
		return err
	}
	j := r.Spec.Judge
	if j == nil {
		return errors.New("the run spec has no judge")
	}
	if _, err := plan.Freeze(cfg, r); err != nil {
		return err
	}
	sets, _, err := eval.LoadGolden(j.GoldenSet)
	if err != nil {
		return err
	}
	client, err := runner.NewClient(cfg.Endpoints)
	if err != nil {
		return err
	}
	pairs := 0
	for _, s := range sets {
		pairs += len(s.Pairs)
	}
	fmt.Printf("calibrating judge %s at %s: %d pairs, %d calls\n", j.Model, j.Endpoint, pairs, 2*pairs)
	results := runner.Calibrate(ctx, client, j, sets, 4)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, s := range results {
		fpr := "n/a"
		if s.FirstPositionRate != nil {
			fpr = fmt.Sprintf("%.0f%%", *s.FirstPositionRate*100)
		}
		fmt.Printf("  %-7s labels %-16s agreement %d/%d (95%% CI %.0f%%–%.0f%%) · swap disagreements %d · abstained %d · invalid %d · unavailable %d · chose first %s\n",
			s.Name, s.LabelSource, s.Agree, s.Pairs, s.CILow*100, s.CIHigh*100, s.SwapDisagreements, s.Abstentions, s.Invalid, s.Unavailable, fpr)
	}
	for _, s := range results {
		if s.Unavailable == s.Pairs {
			return errors.New("the judge answered no call; nothing was saved")
		}
	}
	raw, err := json.Marshal(results)
	if err != nil {
		return err
	}
	if *jsonOut != "" {
		if err := writeFile(*jsonOut, func(w io.Writer) error { _, err := w.Write(append(raw, '\n')); return err }); err != nil {
			return err
		}
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.SaveCalibration(ctx, &store.Calibration{JudgeEndpoint: j.Endpoint, JudgeModel: j.Model,
		RubricDigest: j.RubricDigest, GoldenDigest: j.GoldenDigest, Result: raw})
}

func runPurge(ctx context.Context, args []string) error {
	c := newFlags("purge")
	trace := c.fs.String("trace", "", "trace ID whose text should be removed everywhere")
	expired := c.fs.Bool("expired", false, "remove expired payloads and aggregates past retention")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if (*trace == "") == !*expired {
		return errors.New("pass exactly one of --trace <id> or --expired")
	}
	st, err := c.open(ctx, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	if *trace != "" {
		if err := st.PurgeTrace(ctx, *trace); err != nil {
			return err
		}
		fmt.Printf("trace %s purged. Reports already exported still contain what they contained.\n", *trace)
		return nil
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	p, err := st.PurgeExpired(ctx, cfg.Capture.Retention.Payloads.D(), cfg.Capture.Retention.Aggregates.D())
	if err != nil {
		return err
	}
	fmt.Printf("%d expired payload partitions dropped, %d created, %d expired payloads deleted from the default partition\n",
		p.PartitionsDropped, p.PartitionsCreated, p.Rows)
	return nil
}

func runProbe(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: shadowlane probe <url>")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, args[0], nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	fmt.Printf("%d %s", resp.StatusCode, body)
	return nil
}
