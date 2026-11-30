package search

import (
	"context"
	"fmt"
	"slices"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
)

// Directive is one ordering constraint: when the default policy would run Instead, run Choose.
// A schedule is the default policy (finish the current request, then take the next one) plus a
// list of directives. Removing a directive removes one forced switch or fault.
type Directive struct {
	Instead string `json:"instead"`
	Choose  string `json:"choose"`
}

// byDefault returns the event that runs when no directive applies.
func byDefault(ev []engine.Event, lastLane string) int {
	normal, _ := split(ev)
	for _, i := range normal {
		if ev[i].Lane == lastLane {
			return i
		}
	}
	return normal[0]
}

// Guided follows directives. Each is used at most once, at the first chance.
func Guided(ds []Directive) engine.Chooser {
	used := make([]bool, len(ds))
	lane := ""
	return func(ev []engine.Event, prev *engine.Step) (int, error) {
		if prev != nil && prev.Event.Lane != "" {
			lane = prev.Event.Lane
		}
		d := byDefault(ev, lane)
		for i, x := range ds {
			if used[i] || x.Instead != ev[d].Key() {
				continue
			}
			for j, e := range ev {
				if e.Key() == x.Choose {
					used[i] = true
					return j, nil
				}
			}
		}
		return d, nil
	}
}

// Follow replays exact events. redact is applied to live events before they are compared.
func Follow(ids []string, redact func(string) string) engine.Chooser {
	i := 0
	return func(ev []engine.Event, _ *engine.Step) (int, error) {
		if i >= len(ids) {
			return 0, fmt.Errorf("%w: the trace ended after %d events but the app wants to do more", engine.ErrDiverged, len(ids))
		}
		want := ids[i]
		i++
		var have []string
		for j, e := range ev {
			id := redact(e.ID())
			if id == want {
				return j, nil
			}
			have = append(have, id)
		}
		return 0, fmt.Errorf("%w at event %d: the trace says %q but the app offers %q", engine.ErrDiverged, i, want, have)
	}
}

// inOrder picks the enabled event that comes first in an old schedule, and otherwise follows
// the default policy. It keeps the relative order of everything that still exists.
func inOrder(keys []string) engine.Chooser {
	rank := map[string]int{}
	for i, k := range keys {
		rank[k] = i + 1
	}
	lane := ""
	return func(ev []engine.Event, prev *engine.Step) (int, error) {
		if prev != nil && prev.Event.Lane != "" {
			lane = prev.Event.Lane
		}
		best := -1
		for i, e := range ev {
			if r := rank[e.Key()]; r > 0 && (best < 0 || r < rank[ev[best].Key()]) {
				best = i
			}
		}
		if best < 0 {
			best = byDefault(ev, lane)
		}
		return best, nil
	}
}

// Shrunk is the result of shrinking.
type Shrunk struct {
	Requests   []string
	Directives []Directive // where the schedule departs from the default policy
	Result     *engine.Result
	Runs       int
	// OneMinimal means that removing any single remaining request or directive was tried and
	// made the bug disappear.
	OneMinimal bool
}

type shrinker struct {
	ctx  context.Context
	with func([]string) Runner
	bug  rules.Violation
	max  int
	s    *Shrunk
	// spare is set when removing a directive kept the bug but gave no simpler schedule. Then
	// the result must not be called 1-minimal.
	spare bool
}

// run executes a candidate and returns it, with its departures from the default policy, if the
// bug is still there.
func (k *shrinker) run(reqs []string, c engine.Chooser) *Shrunk {
	if k.s.Runs >= k.max || k.ctx.Err() != nil {
		return nil
	}
	k.s.Runs++
	out := &Shrunk{Requests: reqs}
	lane := ""
	out.Result = k.with(reqs).Run(k.ctx, func(ev []engine.Event, prev *engine.Step) (int, error) {
		if prev != nil && prev.Event.Lane != "" {
			lane = prev.Event.Lane
		}
		i, err := c(ev, prev)
		if err != nil {
			return 0, err
		}
		if d := byDefault(ev, lane); d != i {
			out.Directives = append(out.Directives, Directive{ev[d].Key(), ev[i].Key()})
		}
		return i, nil
	})
	if !hasBug(out.Result, k.bug) {
		return nil
	}
	return out
}

// accept keeps a candidate that is strictly simpler, so shrinking always ends.
func (k *shrinker) accept(c *Shrunk) bool {
	if c == nil || len(c.Requests) > len(k.s.Requests) ||
		len(c.Requests) == len(k.s.Requests) && len(c.Directives) >= len(k.s.Directives) {
		return false
	}
	c.Runs = k.s.Runs
	k.s = c
	return true
}

func (k *shrinker) keys() []string {
	var out []string
	for _, st := range k.s.Result.Steps {
		out = append(out, st.Event.Key())
	}
	return out
}

// Shrink removes requests and ordering constraints while the same rule still breaks on the same
// object. with returns a Runner for a subset of the requests.
func Shrink(ctx context.Context, with func(keep []string) Runner, requests []string, steps []engine.Step, bug rules.Violation, maxRuns int) (*Shrunk, error) {
	var ids []string
	for _, st := range steps {
		ids = append(ids, st.Event.ID())
	}
	k := &shrinker{ctx: ctx, with: with, bug: bug, max: maxRuns, s: &Shrunk{}}
	first := k.run(slices.Clone(requests), Follow(ids, func(s string) string { return s }))
	if first == nil {
		return nil, fmt.Errorf("the trace does not reproduce the bug")
	}
	first.Runs = k.s.Runs
	k.s = first
	for changed := true; changed; {
		changed, k.spare = false, false
		for i := 0; i < len(k.s.Requests) && len(k.s.Requests) > 1; {
			reqs := without(k.s.Requests, i, 1)
			// A request can be removed in the old order or with the same constraints.
			if k.accept(k.run(reqs, inOrder(k.keys()))) || k.accept(k.run(reqs, Guided(k.s.Directives))) {
				changed = true
			} else {
				i++
			}
		}
		for size := max(1, len(k.s.Directives)/2); ; size /= 2 {
			for i := 0; i+size <= len(k.s.Directives); {
				c := k.run(k.s.Requests, Guided(without(k.s.Directives, i, size)))
				if k.accept(c) {
					changed = true
					continue
				}
				k.spare = k.spare || c != nil && size == 1
				i += size
			}
			if size == 1 {
				break
			}
		}
	}
	// The last round tried every single removal and kept none.
	k.s.OneMinimal = !k.spare && k.s.Runs < maxRuns && ctx.Err() == nil
	return k.s, nil
}

func without[T any](xs []T, i, n int) []T {
	return append(slices.Clone(xs[:i]), xs[i+n:]...)
}

func hasBug(r *engine.Result, bug rules.Violation) bool {
	if r.Status != engine.Violated {
		return false
	}
	for _, v := range r.Violations {
		if v.Same(bug) {
			return true
		}
	}
	return false
}
