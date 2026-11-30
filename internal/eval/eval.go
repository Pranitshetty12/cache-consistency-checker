// Package eval measures the checker against its own baselines and writes raw records.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/cache-consistency-checker/corpus"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/checker"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

// Stress is the baseline strategy without control.
const Stress = "stress"

// Strategies in table order.
var Strategies = []string{Stress, search.Random, search.PCT, search.Exhaustive}

// Record is one repetition of one strategy on one app version under one budget.
type Record struct {
	Kind      string  `json:"kind"` // search, overhead, env
	Set       string  `json:"set,omitempty"`
	App       string  `json:"app,omitempty"`
	Variant   string  `json:"variant,omitempty"`
	Strategy  string  `json:"strategy,omitempty"`
	Budget    string  `json:"budget,omitempty"` // runs or time
	Seed      uint64  `json:"seed"`
	Found     bool    `json:"found"`
	FirstRun  int     `json:"first_run,omitempty"`
	FirstMS   float64 `json:"first_ms,omitempty"`
	Runs      int     `json:"runs,omitempty"`
	Pruned    int     `json:"pruned,omitempty"`
	Distinct  int     `json:"distinct,omitempty"`
	Exhausted bool    `json:"exhausted,omitempty"`
	ElapsedMS float64 `json:"elapsed_ms,omitempty"`
	Problem   string  `json:"problem,omitempty"` // the run ended in an error

	Replayed    int `json:"replayed,omitempty"`
	ReplayTried int `json:"replay_tried,omitempty"`

	Shrunk       bool `json:"shrunk,omitempty"`
	StepsBefore  int  `json:"steps_before,omitempty"`
	StepsAfter   int  `json:"steps_after,omitempty"`
	ReqsBefore   int  `json:"reqs_before,omitempty"`
	ReqsAfter    int  `json:"reqs_after,omitempty"`
	OneMinimal   bool `json:"one_minimal,omitempty"`
	ShrinkRuns   int  `json:"shrink_runs,omitempty"`
	ShrinkReplay int  `json:"shrink_replay,omitempty"`

	Name   string             `json:"name,omitempty"`
	Values map[string]float64 `json:"values,omitempty"`
	Env    map[string]string  `json:"env,omitempty"`
}

// Options configure an evaluation.
type Options struct {
	Set         string // dev or heldout
	Dir         string // corpus directory
	Binary      string // corpusapp
	Reps        int
	MaxRuns     int
	MaxTime     time.Duration
	Depth       int
	Shard       int
	Shards      int
	Replays     int
	ShrinkReps  int
	ShrinkRuns  int
	Engine      engine.Config
	Out         io.Writer
	Log         func(string)
	ConfigNotes map[string]string
}

// Run evaluates every app of the set that belongs to this shard.
func Run(ctx context.Context, o Options) error {
	enc := json.NewEncoder(o.Out)
	if err := enc.Encode(environment(ctx, o)); err != nil {
		return err
	}
	var jobs []struct {
		spec    corpus.Spec
		variant string
	}
	for _, s := range corpus.All() {
		if s.HeldOut != (o.Set == "heldout") {
			continue
		}
		for _, v := range []string{"buggy", "fixed"} {
			jobs = append(jobs, struct {
				spec    corpus.Spec
				variant string
			}{s, v})
		}
	}
	for i, j := range jobs {
		if o.Shards > 1 && i%o.Shards != o.Shard {
			continue
		}
		if err := app(ctx, o, enc, j.spec.Name, j.variant); err != nil {
			return fmt.Errorf("%s %s: %w", j.spec.Name, j.variant, err)
		}
	}
	if o.Shard == 0 {
		for _, r := range []func(context.Context, Options) (Record, error){redisOverhead, pgOverhead} {
			rec, err := r(ctx, o)
			if err != nil {
				return err
			}
			if err := enc.Encode(rec); err != nil {
				return err
			}
		}
	}
	return enc.Encode(Record{Kind: "memory", Name: "checker", Values: memory()})
}

func environment(ctx context.Context, o Options) Record {
	e := map[string]string{"go": runtime.Version(), "os": runtime.GOOS + "/" + runtime.GOARCH, "cpus": strconv.Itoa(runtime.NumCPU()),
		"reps": strconv.Itoa(o.Reps), "max_runs": strconv.Itoa(o.MaxRuns), "max_time": o.MaxTime.String(), "pct_depth": strconv.Itoa(o.Depth),
		"date": time.Now().UTC().Format(time.DateOnly), "commit": os.Getenv("GITHUB_SHA"), "runner": os.Getenv("ImageOS") + " " + os.Getenv("ImageVersion")}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "model name" {
				e["cpu"] = strings.TrimSpace(v)
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		e["memory"] = strings.Join(strings.Fields(strings.SplitN(string(b), "\n", 2)[0])[1:], " ")
	}
	if scn, err := scenario.Load(filepath.Join(o.Dir, "scenarios", "stale_fill.yaml")); err == nil {
		c := o.Engine
		c.App = []string{o.Binary}
		if eng, err := engine.New(ctx, c, scn); err == nil {
			e["postgres"], e["redis"] = eng.Store().Versions(ctx)
			eng.Close()
		}
	}
	return Record{Kind: "env", Env: e}
}

func app(ctx context.Context, o Options, enc *json.Encoder, name, variant string) error {
	scn, err := scenario.Load(filepath.Join(o.Dir, "scenarios", name+".yaml"))
	if err != nil {
		return err
	}
	cfg := o.Engine
	cfg.App = []string{o.Binary, "-app", name, "-variant", variant}
	cfg.Reuse = true
	e, err := engine.New(ctx, cfg, scn)
	if err != nil {
		return err
	}
	defer e.Close()
	e.Run(ctx, search.Guided(nil)) // warm up: start the app once for every strategy alike
	for _, strat := range Strategies {
		for _, budget := range []string{"runs", "time"} {
			for rep := 0; rep < o.Reps; rep++ {
				r := Record{Kind: "search", Set: o.Set, App: name, Variant: variant, Strategy: strat, Budget: budget, Seed: uint64(rep + 1)}
				one(ctx, o, e, scn, &r, budget)
				if err := enc.Encode(r); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
	}
	if o.Log != nil {
		o.Log(name + " " + variant + " done")
	}
	return nil
}

func one(ctx context.Context, o Options, e *engine.Engine, scn *scenario.Scenario, r *Record, budget string) {
	so := search.Options{Strategy: r.Strategy, Seed: r.Seed, Depth: o.Depth, Prune: e.Prunable()}
	if budget == "runs" {
		so.MaxRuns = o.MaxRuns
	} else {
		so.MaxTime = o.MaxTime
	}
	e.SetReuse(true)
	if r.Strategy == Stress {
		stress(ctx, e, so, r)
		return
	}
	out, err := search.Search(ctx, e, so)
	if err != nil {
		r.Problem = err.Error()
		return
	}
	r.Runs, r.Pruned, r.Distinct, r.Exhausted, r.ElapsedMS = out.Runs, out.Pruned, out.Distinct, out.Exhausted, ms(out.Elapsed)
	if out.Bad != nil {
		r.Problem = string(out.Bad.Status) + ": " + report.Redact(out.Bad.Detail)
	}
	if out.Found == nil {
		return
	}
	// FoundRun counts complete runs. Pruned runs cost budget as well.
	r.Found, r.FirstRun, r.FirstMS = true, out.FoundRun+out.Pruned, ms(out.FoundAfter)
	if budget != "runs" {
		return
	}
	e.SetReuse(false)
	bug := out.Found.Violations[0]
	t := &report.Trace{Format: 1, Scenario: scn, Steps: report.RedactSteps(out.Found.Steps), Violation: bug}
	for i := 0; i < o.Replays; i++ {
		r.ReplayTried++
		if v, _ := checker.ReplayOnce(ctx, e, t); v == report.Reproduced {
			r.Replayed++
		}
	}
	if int(r.Seed) > o.ShrinkReps {
		return
	}
	s, n, err := checker.Shrink(ctx, e, scn, out.Found.Steps, bug, o.ShrinkRuns)
	if err != nil {
		return
	}
	r.Shrunk, r.StepsBefore, r.StepsAfter, r.OneMinimal, r.ShrinkRuns = true, len(out.Found.Steps), len(s.Steps), s.OneMinimal, n
	r.ReqsBefore, r.ReqsAfter = len(scn.Requests), len(s.Scenario.Requests)
	if v, _ := checker.ReplayOnce(ctx, e, s); v == report.Reproduced {
		r.ShrinkReplay = 1
	}
}

func stress(ctx context.Context, e *engine.Engine, so search.Options, r *Record) {
	begin := time.Now()
	for i := 0; ; i++ {
		if so.MaxRuns > 0 && i >= so.MaxRuns || so.MaxTime > 0 && time.Since(begin) >= so.MaxTime || ctx.Err() != nil {
			break
		}
		res := e.Stress(ctx, rand.New(rand.NewPCG(so.Seed, uint64(i))))
		r.Runs++
		if res.Status == engine.Violated {
			r.Found, r.FirstRun, r.FirstMS = true, r.Runs, ms(time.Since(begin))
			break
		}
		if res.Status != engine.OK {
			r.Problem = string(res.Status) + ": " + report.Redact(res.Detail)
			break
		}
	}
	r.ElapsedMS = ms(time.Since(begin))
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func memory() map[string]float64 {
	out := map[string]float64{}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	out["go_sys_mb"] = float64(m.Sys) / (1 << 20)
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "VmHWM:"); ok {
				kb, _ := strconv.ParseFloat(strings.Fields(v)[0], 64)
				out["peak_rss_mb"] = kb / 1024
			}
		}
	}
	return out
}

const overheadOps = 3000

func quantiles(ds []time.Duration) (p50, p99 float64) {
	slices.Sort(ds)
	return float64(ds[len(ds)/2].Nanoseconds()) / 1000, float64(ds[len(ds)*99/100].Nanoseconds()) / 1000
}

// overhead times ops through the proxy and directly, alternating to share any noise.
func overhead(name string, direct, proxied func() error) (Record, error) {
	var d, p []time.Duration
	for i := 0; i < overheadOps+200; i++ {
		for _, x := range []struct {
			f  func() error
			to *[]time.Duration
		}{{direct, &d}, {proxied, &p}} {
			t := time.Now()
			if err := x.f(); err != nil {
				return Record{}, err
			}
			if i >= 200 { // warm-up
				*x.to = append(*x.to, time.Since(t))
			}
		}
	}
	r := Record{Kind: "overhead", Name: name, Values: map[string]float64{"ops": overheadOps}}
	r.Values["direct_p50_us"], r.Values["direct_p99_us"] = quantiles(d)
	r.Values["proxy_p50_us"], r.Values["proxy_p99_us"] = quantiles(p)
	return r, nil
}

func overheadEngine(ctx context.Context, o Options) (*engine.Engine, error) {
	scn, err := scenario.Load(filepath.Join(o.Dir, "scenarios", "stale_fill.yaml"))
	if err != nil {
		return nil, err
	}
	c := o.Engine
	c.App = []string{o.Binary}
	e, err := engine.New(ctx, c, scn)
	if err != nil {
		return nil, err
	}
	return e, e.Store().Reset(ctx)
}

func redisOverhead(ctx context.Context, o Options) (Record, error) {
	e, err := overheadEngine(ctx, o)
	if err != nil {
		return Record{}, err
	}
	defer e.Close()
	_, proxyAddr := e.ProxyAddrs()
	a := redis.NewClient(&redis.Options{Addr: e.Store().RedisAddr, DB: e.Store().RedisDB, PoolSize: 1})
	b := redis.NewClient(&redis.Options{Addr: proxyAddr, PoolSize: 1})
	defer a.Close()
	defer b.Close()
	get := func(c *redis.Client) func() error {
		return func() error {
			if err := c.Get(ctx, "item:1").Err(); err != redis.Nil {
				return err
			}
			return nil
		}
	}
	return overhead("redis GET", get(a), get(b))
}

func pgOverhead(ctx context.Context, o Options) (Record, error) {
	e, err := overheadEngine(ctx, o)
	if err != nil {
		return Record{}, err
	}
	defer e.Close()
	proxyAddr, _ := e.ProxyAddrs()
	dial := func(addr string) (*pgx.Conn, error) { return pgx.Connect(ctx, e.Store().AppURL(addr)) }
	a, err := dial(e.Store().PGAddr)
	if err != nil {
		return Record{}, err
	}
	defer a.Close(ctx)
	b, err := dial(proxyAddr)
	if err != nil {
		return Record{}, err
	}
	defer b.Close(ctx)
	sel := func(c *pgx.Conn) func() error {
		return func() error {
			var v string
			return c.QueryRow(ctx, "select value from items where id=$1", 1).Scan(&v)
		}
	}
	return overhead("postgres SELECT", sel(a), sel(b))
}
