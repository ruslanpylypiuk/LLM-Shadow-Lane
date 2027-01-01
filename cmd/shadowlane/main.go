// shadowlane is one binary with several roles: the inline proxy, the worker,
// the operator CLI, and the fixture servers and load generator the demo uses.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// version is set at build time with -ldflags.
var version = "dev"

type command struct {
	name, summary string
	run           func(ctx context.Context, args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"proxy", "run the inline proxy", runProxy},
		{"worker", "run the worker that calls the candidate and the judge", runWorker},
		{"validate", "check a deployment config and optionally a run spec", runValidate},
		{"migrate", "apply database migrations", runMigrate},
		{"open", "open a shadow run", runOpen},
		{"close", "stop admission to a shadow run and let it drain", runClose},
		{"cancel", "stop new calls for a run", runCancel},
		{"replay", "plan (--dry-run) or start (--plan) a replay run", runReplay},
		{"import", "score pairs another system produced, from a JSONL file", runImport},
		{"rescore", "score the stored answers of a sealed run again, with another judge", runRescore},
		{"status", "show runs, or wait for one to finish", runStatus},
		{"report", "write the evidence report for a run", runReport},
		{"inspect", "print one case with its sanitized text", runInspect},
		{"calibrate", "measure a run's judge against the golden sets", runCalibrate},
		{"purge", "delete one trace's text, or everything expired", runPurge},
		{"fixture", "run a scripted model, judge or tripwire server", runFixture},
		{"loadgen", "send the fixture corpus through a proxy and check every answer", runLoadgen},
		{"bench", "measure what the proxy adds to client latency", runBench},
		{"probe", "GET a URL and print the body", runProbe},
	}
}

// exitCode lets a command choose the process exit status.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func usage(w io.Writer) {
	fmt.Fprintf(w, "shadowlane %s\n\nUsage: shadowlane <command> [flags]\n\n", version)
	for _, c := range commands {
		fmt.Fprintf(w, "  %-10s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(w, "\nEnvironment: SHADOWLANE_CONFIG (deployment config path), SHADOWLANE_DATABASE_URL")
}

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		usage(os.Stdout)
		return
	}
	if os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, c := range commands {
		if c.name != os.Args[1] {
			continue
		}
		err := c.run(ctx, os.Args[2:])
		var code exitCode
		switch {
		case err == nil, errors.Is(err, flag.ErrHelp):
		case errors.As(err, &code):
			stop()
			os.Exit(int(code))
		default:
			fmt.Fprintln(os.Stderr, "shadowlane "+c.name+":", err)
			stop()
			os.Exit(1)
		}
		return
	}
	usage(os.Stderr)
	os.Exit(2)
}

// common holds the flags most commands share.
type common struct {
	fs       *flag.FlagSet
	config   string
	database string
}

func newFlags(name string) *common {
	c := &common{fs: flag.NewFlagSet("shadowlane "+name, flag.ContinueOnError)}
	c.fs.StringVar(&c.config, "config", os.Getenv("SHADOWLANE_CONFIG"), "deployment config file")
	c.fs.StringVar(&c.database, "database-url", "", "PostgreSQL URL (default: $SHADOWLANE_DATABASE_URL)")
	return c
}

func (c *common) loadConfig() (*config.Config, error) {
	if c.config == "" {
		return nil, errors.New("no deployment config: pass --config or set SHADOWLANE_CONFIG")
	}
	return config.Load(c.config)
}

func (c *common) databaseURL() (string, error) {
	if c.database != "" {
		return c.database, nil
	}
	if v := os.Getenv("SHADOWLANE_DATABASE_URL"); v != "" {
		return v, nil
	}
	return "", errors.New("no database: pass --database-url or set SHADOWLANE_DATABASE_URL")
}

func (c *common) open(ctx context.Context, maxConns int32) (*store.Store, error) {
	u, err := c.databaseURL()
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, u, store.Options{MaxConns: maxConns})
}

func logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// readFile reads a path, or standard input for "-".
func readFile(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}

// writeFile writes to a path, or standard output for "-".
func writeFile(path string, write func(io.Writer) error) error {
	if path == "-" {
		return write(os.Stdout)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := write(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
