// Package search decides which schedules to run. It knows nothing about Redis or Postgres: it
// only needs something that can run the app under a Chooser.
package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
)

// Strategy names.
const (
	Random     = "random"
	PCT        = "pct"
	Exhaustive = "exhaustive"
)

// Runner runs the app once.
type Runner interface {
	Run(ctx context.Context, choose engine.Chooser) *engine.Result
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, choose engine.Chooser) *engine.Result

// Run implements Runner.
func (f RunnerFunc) Run(ctx context.Context, c engine.Chooser) *engine.Result { return f(ctx, c) }

// Options bound a search.
type Options struct {
	Strategy string
	Seed     uint64
	MaxRuns  int           // 0 means no limit
	MaxTime  time.Duration // 0 means no limit
	Depth    int           // PCT: number of ordering points, at least 1
	Prune    bool          // exhaustive: skip equivalent schedules
	KeepOn   bool          // continue after the first violation
	// Progress is called after every run.
	Progress func(Progress)
}

// Progress describes a search so far.
type Progress struct {
	Runs     int           `json:"runs"`
	Distinct int           `json:"distinct"`
	Orders   int           `json:"orders"`
	Elapsed  time.Duration `json:"elapsed_ns"`
	Steps    int           `json:"steps"` // of the last run
}

// Outcome is the result of a search.
type Outcome struct {
	Runs    int // complete schedules
	Pruned  int // schedules cut short because an equivalent one was already run
	Elapsed time.Duration
	// Distinct counts schedules that differ in the order of at least two dependent events.
	Distinct int
	// Orders counts observed "this conflicting operation ran before that one" facts.
	Orders int
	// Exhausted means the search ran out of schedules.
	Exhausted bool
	// Found is the first run that broke a rule, FoundRun its number.
	Found      *engine.Result
	FoundRun   int
	FoundAfter time.Duration
	// All lists every broken rule seen, when Options.KeepOn is set.
	All map[string]bool
	// Bad is a run that ended in an error or could not be controlled. It ends the search.
	Bad *engine.Result
}

type coverage struct {
	seen   map[string]bool
	orders map[string]bool
}

func newCoverage() *coverage {
	return &coverage{map[string]bool{}, map[string]bool{}}
}

func (c *coverage) add(steps []engine.Step) {
	c.seen[Canonical(steps)] = true
	for j := range steps {
		b := steps[j].Event
		for i := range steps[:j] {
			a := steps[i].Event
			if a.Lane != b.Lane && a.Kind == engine.OpRun && b.Kind == engine.OpRun && engine.Dependent(a, b) {
				c.orders[a.ID()+" < "+b.ID()] = true
			}
		}
	}
}

// Canonical names the class of schedules that differ only in the order of independent events.
// Each event is hashed together with the dependent events before it, so independent events may
// swap without changing the set of hashes.
func Canonical(steps []engine.Step) string {
	hs := make([]string, len(steps))
	for j := range steps {
		var before []string
		for i := range steps[:j] {
			if engine.Dependent(steps[i].Event, steps[j].Event) {
				before = append(before, hs[i])
			}
		}
		slices.Sort(before)
		sum := sha256.Sum256([]byte(steps[j].Event.ID() + "\n" + strings.Join(before, "\n")))
		hs[j] = hex.EncodeToString(sum[:8])
	}
	slices.Sort(hs)
	sum := sha256.Sum256([]byte(strings.Join(hs, "")))
	return hex.EncodeToString(sum[:8])
}

// Search runs schedules until a rule breaks, a run goes wrong, or the budget ends.
func Search(ctx context.Context, r Runner, o Options) (*Outcome, error) {
	switch o.Strategy {
	case Exhaustive:
		return exhaustive(ctx, r, o), nil
	case Random, PCT:
	default:
		return nil, fmt.Errorf("unknown strategy %q", o.Strategy)
	}
	t := newTracker(o)
	k := 0 // longest run so far, PCT's estimate of the number of events
	for i := 0; t.more(ctx); i++ {
		rng := rand.New(rand.NewPCG(o.Seed, uint64(i)))
		var c engine.Chooser
		if o.Strategy == Random {
			c = RandomChooser(rng)
		} else {
			c = pctChooser(rng, max(1, o.Depth), k)
		}
		res := r.Run(ctx, c)
		k = max(k, len(res.Steps))
		if t.done(res) {
			break
		}
	}
	return t.finish(), nil
}

// tracker keeps the books for every strategy.
type tracker struct {
	o     Options
	begin time.Time
	out   *Outcome
	cov   *coverage
}

func newTracker(o Options) *tracker {
	return &tracker{o: o, begin: time.Now(), out: &Outcome{All: map[string]bool{}}, cov: newCoverage()}
}

func (t *tracker) more(ctx context.Context) bool {
	if ctx.Err() != nil || t.o.MaxRuns > 0 && t.out.Runs+t.out.Pruned >= t.o.MaxRuns {
		return false
	}
	return t.o.MaxTime <= 0 || time.Since(t.begin) < t.o.MaxTime
}

// done records a complete run and reports whether to stop.
func (t *tracker) done(res *engine.Result) bool {
	t.out.Runs++
	t.cov.add(res.Steps)
	t.out.Distinct, t.out.Orders = len(t.cov.seen), len(t.cov.orders)
	if t.o.Progress != nil {
		t.o.Progress(Progress{t.out.Runs, t.out.Distinct, t.out.Orders, time.Since(t.begin), len(res.Steps)})
	}
	switch res.Status {
	case engine.OK:
		return false
	case engine.Violated:
		for _, v := range res.Violations {
			t.out.All[v.Rule+" "+v.Object+" "+v.Request+" "+rules.Show(v.Value)] = true
		}
		if t.out.Found == nil {
			t.out.Found, t.out.FoundRun, t.out.FoundAfter = res, t.out.Runs, time.Since(t.begin)
		}
		return !t.o.KeepOn
	}
	t.out.Bad = res
	return true
}

func (t *tracker) finish() *Outcome {
	t.out.Elapsed = time.Since(t.begin)
	return t.out
}

// split separates faults from ordinary events.
func split(ev []engine.Event) (normal, faults []int) {
	for i, e := range ev {
		if e.Fault() {
			faults = append(faults, i)
		} else {
			normal = append(normal, i)
		}
	}
	return
}

// RandomChooser picks uniformly among ordinary events, and a fault one time in eight.
func RandomChooser(rng *rand.Rand) engine.Chooser {
	return func(ev []engine.Event, _ *engine.Step) (int, error) {
		normal, faults := split(ev)
		if len(faults) > 0 && (len(normal) == 0 || rng.IntN(8) == 0) {
			return faults[rng.IntN(len(faults))], nil
		}
		return normal[rng.IntN(len(normal))], nil
	}
}

// pctChooser implements probabilistic concurrency testing (Burckhardt et al., ASPLOS 2010):
// random priorities per request, and depth-1 random points where the running request drops to
// the lowest priority. Faults fire at random points too.
func pctChooser(rng *rand.Rand, depth, k int) engine.Chooser {
	if k < 1 {
		k = 16
	}
	prio := map[string]int{}
	changes := map[int]int{}
	for i := 1; i < depth; i++ {
		changes[1+rng.IntN(k)] = -i
	}
	faultAt := 1 + rng.IntN(k)
	step := 0
	return func(ev []engine.Event, _ *engine.Step) (int, error) {
		step++
		normal, faults := split(ev)
		if len(faults) > 0 && step >= faultAt {
			faultAt = step + 1 + rng.IntN(k)
			return faults[rng.IntN(len(faults))], nil
		}
		for _, i := range normal {
			l := ev[i].Lane
			if _, ok := prio[l]; !ok {
				prio[l] = 1 + rng.IntN(1<<30)
			}
		}
		best := func() int {
			b := normal[0]
			for _, i := range normal {
				if prio[ev[i].Lane] > prio[ev[b].Lane] {
					b = i
				}
			}
			return b
		}
		b := best()
		if p, ok := changes[step]; ok {
			prio[ev[b].Lane] = p
			b = best()
		}
		return b, nil
	}
}
