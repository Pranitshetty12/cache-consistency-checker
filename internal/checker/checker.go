// Package checker puts search, confirmation and shrinking together.
package checker

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

// probeTail is how long the determinism probe watches for stray operations.
const probeTail = 250 * time.Millisecond

// probePause is how long the first probe run waits before each choice.
const probePause = 20 * time.Millisecond

// Options configure a check.
type Options struct {
	Strategy   string
	Seed       uint64
	MaxRuns    int
	MaxTime    time.Duration
	Depth      int
	Confirm    int // replays needed to confirm, in a fresh app process each
	ShrinkRuns int // 0 turns shrinking off
	Progress   func(search.Progress)
	// Phase is told what the check is doing.
	Phase func(string)
}

// Defaults fills unset options.
func (o Options) Defaults() Options {
	if o.Strategy == "" {
		o.Strategy = search.Random
	}
	if o.MaxRuns == 0 && o.MaxTime == 0 {
		o.MaxRuns = 300
	}
	if o.Depth == 0 {
		o.Depth = 3
	}
	if o.Confirm < 1 { // zero replays would confirm anything
		o.Confirm = 5
	}
	return o
}

// AppLabel names an app command without its path.
func AppLabel(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return report.Redact(strings.Join(append([]string{filepath.Base(argv[0])}, argv[1:]...), " "))
}

// Check searches a scenario for broken rules. The error is only for a canceled context; every
// other problem is a verdict in the report.
func Check(ctx context.Context, cfg engine.Config, scn *scenario.Scenario, o Options) (*report.Report, error) {
	o = o.Defaults()
	rep := &report.Report{Format: 1, Created: time.Now().UTC().Truncate(time.Second), Scenario: scn, App: AppLabel(cfg.App),
		Strategy: o.Strategy, Seed: o.Seed, MaxRuns: o.MaxRuns, MaxMS: o.MaxTime.Milliseconds()}
	begin := time.Now()
	err := check(ctx, cfg, scn, o, rep)
	rep.ElapsedMS = float64(time.Since(begin).Microseconds()) / 1000
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		rep.Verdict, rep.Detail = report.Error, report.Redact(err.Error())
	}
	rep.Meaning = rep.Verdict.Explain()
	return rep, nil
}

func (o Options) phase(s string) {
	if o.Phase != nil {
		o.Phase(s)
	}
}

func check(ctx context.Context, cfg engine.Config, scn *scenario.Scenario, o Options, rep *report.Report) error {
	o.phase("starting")
	e, err := engine.New(ctx, cfg, scn)
	if err != nil {
		return err
	}
	defer e.Close()
	o.phase("checking that the app can be controlled")
	if bad := probe(ctx, e); bad != nil {
		setBad(rep, bad)
		return nil
	}
	e.SetReuse(cfg.Reuse)
	o.phase("searching")
	every := 1
	out, err := search.Search(ctx, e, search.Options{Strategy: o.Strategy, Seed: o.Seed, MaxRuns: o.MaxRuns, MaxTime: o.MaxTime, Depth: o.Depth, Prune: e.Prunable(),
		Progress: func(p search.Progress) {
			if p.Runs%every == 0 {
				rep.Progress = append(rep.Progress, p)
			}
			if len(rep.Progress) >= 200 { // keep the report small
				rep.Progress = slices.DeleteFunc(rep.Progress, func(x search.Progress) bool { return x.Runs%(2*every) != 0 })
				every *= 2
			}
			if o.Progress != nil {
				o.Progress(p)
			}
		}})
	if err != nil {
		return err
	}
	rep.Runs, rep.Pruned, rep.Distinct, rep.Orders, rep.Exhausted = out.Runs, out.Pruned, out.Distinct, out.Orders, out.Exhausted
	switch {
	case out.Found != nil:
		return confirm(ctx, e, scn, o, rep, out)
	case out.Bad != nil:
		setBad(rep, out.Bad)
	case out.Runs == 0:
		rep.Verdict, rep.Detail = report.Error, "no schedule finished within the budget"
	default:
		rep.Verdict = report.NoneFound
	}
	return nil
}

func setBad(rep *report.Report, res *engine.Result) {
	rep.Notes = res.Notes
	rep.Detail = report.Redact(res.Detail)
	switch res.Status {
	case engine.NotControlled:
		rep.Verdict = report.NotControlled
	case engine.Unsupported:
		rep.Verdict = report.Unsupported
	case engine.Diverged:
		// The same choices led somewhere else: something outside the schedule decides.
		rep.Verdict = report.NotControlled
	default:
		rep.Verdict = report.Error
	}
}

// probe runs the plainest schedule twice in fresh processes. Different operations or replies
// mean that something outside the schedule (random values, time) decides what the app does.
func probe(ctx context.Context, e *engine.Engine) *engine.Result {
	e.SetReuse(false)
	e.SetTail(probeTail)
	defer e.SetTail(0)
	var first *engine.Result
	for i := 0; i < 2; i++ {
		plain := search.Guided(nil)
		res := e.Run(ctx, func(ev []engine.Event, prev *engine.Step) (int, error) {
			if i == 0 { // give parallel work inside one request time to show itself
				time.Sleep(probePause)
			}
			return plain(ev, prev)
		})
		if res.Status != engine.OK && res.Status != engine.Violated {
			return res
		}
		if first == nil {
			first = res
			continue
		}
		if d := differ(first.Steps, res.Steps); d != "" {
			return &engine.Result{Status: engine.NotControlled, Detail: "the same schedule ran twice with different results (random values or time): " + d}
		}
	}
	return nil
}

func differ(a, b []engine.Step) string {
	for i := range a {
		if i >= len(b) {
			return fmt.Sprintf("event %d is missing the second time", i+1)
		}
		if x, y := a[i].Event.ID(), b[i].Event.ID(); x != y {
			return fmt.Sprintf("event %d was %q and then %q", i+1, x, y)
		}
		if a[i].Reply != b[i].Reply {
			return fmt.Sprintf("the reply to %q was %q and then %q", a[i].Event.ID(), a[i].Reply, b[i].Reply)
		}
	}
	if len(b) > len(a) {
		return "there were more events the second time"
	}
	return ""
}

func confirm(ctx context.Context, e *engine.Engine, scn *scenario.Scenario, o Options, rep *report.Report, out *search.Outcome) error {
	rep.Notes = out.Found.Notes
	bug := out.Found.Violations[0]
	f := &report.Finding{Run: out.FoundRun, AfterMS: float64(out.FoundAfter.Microseconds()) / 1000, Original: trace(scn, out.Found, bug)}
	rep.Finding = f
	o.phase("replaying")
	e.SetReuse(false)
	f.Replays = replayMany(ctx, e, f.Original, o.Confirm)
	if f.Replays.Reproduced < f.Replays.Tried {
		rep.Verdict, rep.Detail = report.Unconfirmed, f.Replays.Detail
		return nil
	}
	f.Confirmed = true
	rep.Verdict = report.Violation
	if o.ShrinkRuns <= 0 {
		return nil
	}
	o.phase("shrinking")
	return shrinkInto(ctx, e, scn, o, f, out.Found.Steps, bug)
}

func shrinkInto(ctx context.Context, e *engine.Engine, scn *scenario.Scenario, o Options, f *report.Finding, steps []engine.Step, bug rules.Violation) error {
	t, runs, err := Shrink(ctx, e, scn, steps, bug, o.ShrinkRuns)
	f.ShrinkRuns = runs
	if err != nil {
		f.ShrinkNote = "not shrunk: " + err.Error()
		return nil
	}
	f.ShrunkPlays = replayMany(ctx, e, t, o.Confirm)
	if f.ShrunkPlays.Reproduced < f.ShrunkPlays.Tried {
		f.ShrinkNote = "not shrunk: the smaller schedule did not replay: " + f.ShrunkPlays.Detail
		return nil
	}
	f.Shrunk = t
	f.ShrinkNote = "1-minimal"
	if !t.OneMinimal {
		f.ShrinkNote = "not proven 1-minimal, the shrink budget ended"
	}
	return nil
}

// Shrink makes a smaller trace of the same bug.
func Shrink(ctx context.Context, e *engine.Engine, scn *scenario.Scenario, steps []engine.Step, bug rules.Violation, maxRuns int) (*report.Trace, int, error) {
	defer e.SetScenario(scn)
	var ids []string
	for _, r := range scn.Requests {
		ids = append(ids, r.ID)
	}
	with := func(keep []string) search.Runner {
		m := map[string]bool{}
		for _, k := range keep {
			m[k] = true
		}
		return search.RunnerFunc(func(ctx context.Context, c engine.Chooser) *engine.Result {
			e.SetScenario(scn.Keep(m))
			return e.Run(ctx, c)
		})
	}
	s, err := search.Shrink(ctx, with, ids, steps, bug, maxRuns)
	if err != nil {
		return nil, 1, err
	}
	m := map[string]bool{}
	for _, k := range s.Requests {
		m[k] = true
	}
	var v rules.Violation
	for _, x := range s.Result.Violations {
		if x.Same(bug) {
			v = x
			break
		}
	}
	t := trace(scn.Keep(m), s.Result, v)
	t.Directives, t.OneMinimal = s.Directives, s.OneMinimal
	return t, s.Runs, nil
}

func trace(scn *scenario.Scenario, res *engine.Result, v rules.Violation) *report.Trace {
	return &report.Trace{Format: 1, Scenario: scn, Steps: report.RedactSteps(res.Steps), Violation: v, History: res.History}
}

func replayMany(ctx context.Context, e *engine.Engine, t *report.Trace, n int) report.Replays {
	r := report.Replays{}
	for i := 0; i < n && ctx.Err() == nil; i++ {
		v, detail := ReplayOnce(ctx, e, t)
		r.Tried++
		if v == report.Reproduced {
			r.Reproduced++
		} else if r.Detail == "" {
			r.Detail = string(v) + ": " + detail
		}
	}
	return r
}

// ReplayOnce reruns a trace. It never reports a pass or a fail for an app that behaves
// differently from the trace.
func ReplayOnce(ctx context.Context, e *engine.Engine, t *report.Trace) (report.Verdict, string) {
	old := e.Scenario()
	e.SetScenario(t.Scenario)
	defer e.SetScenario(old)
	res := e.Run(ctx, search.Follow(t.IDs(), report.Redact))
	switch res.Status {
	case engine.Diverged:
		return report.Diverged, res.Detail
	case engine.OK, engine.Violated:
	case engine.NotControlled:
		return report.NotControlled, report.Redact(res.Detail)
	case engine.Unsupported:
		return report.Unsupported, report.Redact(res.Detail)
	default:
		return report.Error, report.Redact(res.Detail)
	}
	if d := differ(t.Steps, report.RedactSteps(res.Steps)); d != "" {
		return report.Diverged, d
	}
	for _, v := range res.Violations {
		if v.Same(t.Violation) {
			return report.Reproduced, v.Reason
		}
	}
	return report.Diverged, "every event matched but the rule was not broken"
}

// Replay opens a fresh engine and reruns a trace n times. The first verdict that is not
// REPRODUCED is returned.
func Replay(ctx context.Context, cfg engine.Config, t *report.Trace, n int) (report.Verdict, string, report.Replays) {
	cfg.Reuse = false
	e, err := engine.New(ctx, cfg, t.Scenario)
	if err != nil {
		return report.Error, err.Error(), report.Replays{}
	}
	defer e.Close()
	var r report.Replays
	verdict, detail := report.Reproduced, ""
	for i := 0; i < n; i++ {
		v, d := ReplayOnce(ctx, e, t)
		r.Tried++
		if v == report.Reproduced {
			r.Reproduced++
		} else if verdict == report.Reproduced {
			verdict, detail = v, d
			r.Detail = string(v) + ": " + d
		}
		if detail == "" {
			detail = d
		}
	}
	return verdict, detail, r
}

// ShrinkFinding opens a fresh engine, shrinks a saved trace and stores the result in f.
func ShrinkFinding(ctx context.Context, cfg engine.Config, t *report.Trace, f *report.Finding, runs int) error {
	e, err := engine.New(ctx, cfg, t.Scenario)
	if err != nil {
		return err
	}
	defer e.Close()
	e.SetReuse(false)
	return shrinkInto(ctx, e, t.Scenario, Options{ShrinkRuns: runs}.Defaults(), f, t.Steps, t.Violation)
}
