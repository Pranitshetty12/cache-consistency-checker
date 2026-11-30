// Command ccc is the cache-consistency checker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/checker"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/eval"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

const usage = `ccc finds cache timing bugs, shrinks them and replays them.

  ccc check  -scenario FILE [flags] -- APP [ARGS]   search for broken rules
  ccc replay -trace FILE [-times N] -- APP [ARGS]   rerun a saved schedule
  ccc shrink -trace FILE -out FILE  -- APP [ARGS]   make a saved schedule smaller
  ccc report -in FILE [-format text|markdown|json]  print a saved report
  ccc stress -scenario FILE [flags] -- APP [ARGS]   plain concurrent baseline, no control
  ccc serve  [-listen 127.0.0.1:8700] [-data DIR]   dashboard over the bundled corpus
  ccc eval   -set dev|heldout -out FILE [flags]     measure and write raw records
  ccc tables -out FILE RAW...                       turn raw records into tables

APP gets LISTEN_ADDR, PORT, REDIS_ADDR, REDIS_URL and DATABASE_URL and nothing else.
Servers come from CCC_PG_URL and CCC_REDIS_ADDR; the defaults match compose.yaml.

Exit codes: 0 none found / reproduced, 1 violation, 2 bad usage, 3 error,
4 not controlled or unsupported, 5 diverged, 6 unconfirmed.
`

type usageError struct{ error }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ccc:", report.Redact(err.Error()))
		var u usageError
		if errors.As(err, &u) || errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		os.Exit(3)
	}
	os.Exit(code)
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func config(app []string, reuse bool, mem int) engine.Config {
	return engine.Config{
		PGURL:     env("CCC_PG_URL", "postgres://ccc:ccc-local-only@127.0.0.1:55432/ccc?sslmode=disable"),
		RedisAddr: env("CCC_REDIS_ADDR", "127.0.0.1:56379"),
		App:       app, Reuse: reuse, MemoryMB: mem,
	}
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2, nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var (
		scn      = fs.String("scenario", "", "scenario file")
		traceIn  = fs.String("trace", "", "trace file")
		strategy = fs.String("strategy", search.Random, "random, pct or exhaustive")
		seed     = fs.Uint64("seed", 1, "seed; the same seed gives the same schedules")
		runs     = fs.Int("runs", 300, "most schedules to run, 0 for no limit")
		limit    = fs.Duration("time", 0, "most time to search, 0 for no limit")
		depth    = fs.Int("depth", 3, "PCT depth")
		confirm  = fs.Int("confirm", 5, "replays needed to confirm a finding")
		shrink   = fs.Int("shrink", 300, "most runs to spend on shrinking, 0 to skip")
		reuse    = fs.Bool("reuse-app", false, "keep the app process between schedules; only for apps without memory of their own")
		mem      = fs.Int("memory", 512, "app memory limit in MB")
		jsonOut  = fs.String("json", "", "write the JSON report here")
		outFile  = fs.String("out", "", "write the trace here")
		in       = fs.String("in", "", "report file")
		format   = fs.String("format", "text", "text, markdown or json")
		times    = fs.Int("times", 1, "how often to replay")

		listen      = fs.String("listen", "127.0.0.1:8700", "dashboard address")
		inContainer = fs.Bool("in-container", false, "allow a non-loopback address; only when the port is published on 127.0.0.1")
		data        = fs.String("data", "data", "where the dashboard keeps runs")
		corpusDir   = fs.String("corpus", "corpus", "corpus directory")
		binary      = fs.String("corpusapp", "bin/corpusapp", "corpus app program")
		set         = fs.String("set", "dev", "dev or heldout")
		shard       = fs.String("shard", "0/1", "which part of the evaluation to run")
		reps        = fs.Int("reps", 20, "repetitions with different seeds")
		shrinkReps  = fs.Int("shrink-reps", 5, "repetitions that also measure shrinking")
	)
	if err := fs.Parse(args[1:]); err != nil {
		return 2, usageError{err}
	}
	app := fs.Args()
	needApp := func() error {
		if len(app) == 0 {
			return usageError{errors.New("put the app command after --")}
		}
		return nil
	}
	switch args[0] {
	case "check", "stress":
		if err := needApp(); err != nil {
			return 2, err
		}
		s, err := scenario.Load(*scn)
		if err != nil {
			return 2, usageError{err}
		}
		if args[0] == "stress" {
			return stress(ctx, config(app, *reuse, *mem), s, *seed, *runs)
		}
		if *runs <= 0 && *limit <= 0 {
			return 2, usageError{errors.New("set -runs or -time")}
		}
		rep, err := checker.Check(ctx, config(app, *reuse, *mem), s, checker.Options{Strategy: *strategy, Seed: *seed, MaxRuns: *runs, MaxTime: *limit,
			Depth: *depth, Confirm: *confirm, ShrinkRuns: *shrink})
		if err != nil {
			return 3, err
		}
		fmt.Print(rep.Text())
		if *jsonOut != "" {
			if err := report.Save(*jsonOut, rep); err != nil {
				return 3, err
			}
		}
		if *outFile != "" && rep.Finding != nil {
			t := rep.Finding.Original
			if rep.Finding.Shrunk != nil {
				t = rep.Finding.Shrunk
			}
			if err := report.Save(*outFile, t); err != nil {
				return 3, err
			}
		}
		return rep.Verdict.ExitCode(), nil
	case "replay":
		if err := needApp(); err != nil {
			return 2, err
		}
		t, err := report.LoadTrace(*traceIn)
		if err != nil {
			return 2, usageError{err}
		}
		v, detail, r := checker.Replay(ctx, config(app, false, *mem), t, max(1, *times))
		fmt.Printf("%s  %s\nreproduced %d of %d\n%s\n", v, v.Explain(), r.Reproduced, r.Tried, detail)
		return v.ExitCode(), nil
	case "shrink":
		if err := needApp(); err != nil {
			return 2, err
		}
		t, err := report.LoadTrace(*traceIn)
		if err != nil {
			return 2, usageError{err}
		}
		if *outFile == "" {
			return 2, usageError{errors.New("set -out")}
		}
		return shrinkTrace(ctx, config(app, false, *mem), t, *shrink, *outFile)
	case "report":
		rep, err := report.LoadReport(*in)
		if err != nil {
			return 2, usageError{err}
		}
		switch *format {
		case "text":
			fmt.Print(rep.Text())
		case "markdown":
			fmt.Print(rep.Markdown())
		case "json":
			b, err := os.ReadFile(*in)
			if err != nil {
				return 3, err
			}
			os.Stdout.Write(b)
		default:
			return 2, usageError{fmt.Errorf("unknown format %q", *format)}
		}
		return rep.Verdict.ExitCode(), nil
	case "serve":
		return serve(ctx, *listen, *inContainer, *data, *corpusDir, *binary, config(nil, true, *mem))
	case "health":
		return health("http://" + *listen + "/api/health")
	case "eval":
		return evaluate(ctx, *set, *outFile, *shard, eval.Options{Dir: *corpusDir, Binary: *binary, Reps: *reps, MaxRuns: *runs, MaxTime: *limit,
			Depth: *depth, Replays: *confirm, ShrinkReps: *shrinkReps, ShrinkRuns: *shrink, Engine: config(nil, true, *mem)})
	case "tables":
		return tables(*outFile, app)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0, nil
	}
	fmt.Fprint(os.Stderr, usage)
	return 2, usageError{fmt.Errorf("unknown command %q", args[0])}
}

func shrinkTrace(ctx context.Context, cfg engine.Config, t *report.Trace, runs int, out string) (int, error) {
	e, err := engine.New(ctx, cfg, t.Scenario)
	if err != nil {
		return 3, err
	}
	defer e.Close()
	s, n, err := checker.Shrink(ctx, e, t.Scenario, t.Steps, t.Violation, max(2, runs))
	if err != nil {
		return 5, err
	}
	if err := report.Save(out, s); err != nil {
		return 3, err
	}
	note := "1-minimal"
	if !s.OneMinimal {
		note = "not proven 1-minimal"
	}
	fmt.Printf("shrunk from %d to %d events in %d runs (%s)\n%s", len(t.Steps), len(s.Steps), n, note, s.Text())
	return 0, nil
}

func stress(ctx context.Context, cfg engine.Config, s *scenario.Scenario, seed uint64, runs int) (int, error) {
	e, err := engine.New(ctx, cfg, s)
	if err != nil {
		return 3, err
	}
	defer e.Close()
	begin, hits, first := time.Now(), 0, 0
	var why string
	for i := 0; i < runs; i++ {
		res := e.Stress(ctx, rand.New(rand.NewPCG(seed, uint64(i))))
		switch res.Status {
		case engine.Violated:
			if hits++; first == 0 {
				first, why = i+1, res.Violations[0].Reason
			}
		case engine.OK:
		default:
			return 3, fmt.Errorf("stress run %d: %s: %s", i+1, res.Status, res.Detail)
		}
	}
	fmt.Printf("plain stress: %d of %d runs broke a rule, %.1f s\n", hits, runs, time.Since(begin).Seconds())
	if hits > 0 {
		fmt.Printf("first in run %d: %s\n", first, strings.TrimSpace(why))
	}
	return 0, nil
}
