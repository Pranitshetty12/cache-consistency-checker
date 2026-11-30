package search

import (
	"context"
	"fmt"
	"math/rand/v2"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
)

// node is one point on the current path of the depth-first search.
type node struct {
	enabled []engine.Event
	// sleep holds events that need not run here because an equivalent schedule already ran.
	// done holds events already explored from here. Both carry the footprint seen when the
	// event ran.
	sleep []engine.Event
	done  []engine.Event
	order []int // the seeded order in which enabled events are tried
	pick  int
}

// exhaustive enumerates schedules depth first by running the app again from the start for each
// one. With Prune it uses sleep sets (Godefroid, 1996): after event a was explored at a node, a
// sleeps in the subtrees of its siblings until an event that depends on a runs. Of every class
// of equivalent schedules at least one still runs to the end. The seed only changes the order in
// which branches are tried.
func exhaustive(ctx context.Context, r Runner, o Options) *Outcome {
	t := newTracker(o)
	var path []*node
	rng := rand.New(rand.NewPCG(o.Seed, 0))
	for t.more(ctx) {
		depth, pruned := -1, false
		res := r.Run(ctx, func(ev []engine.Event, prev *engine.Step) (int, error) {
			depth++
			if pruned {
				normal, _ := split(ev) // let the run end cleanly; it is not counted
				return normal[0], nil
			}
			if depth < len(path) {
				n := path[depth]
				if !same(n.enabled, ev) {
					return 0, fmt.Errorf("%w: repeating the first %d events gave different choices", engine.ErrDiverged, depth)
				}
				return n.pick, nil
			}
			n := &node{enabled: ev, order: rng.Perm(len(ev))}
			if o.Prune && depth > 0 {
				p := path[depth-1]
				for _, s := range append(append([]engine.Event{}, p.sleep...), p.done...) {
					if !engine.Dependent(s, prev.Event) {
						n.sleep = append(n.sleep, s)
					}
				}
			}
			if n.pick = n.next(); n.pick < 0 {
				pruned = true
				normal, _ := split(ev)
				return normal[0], nil
			}
			path = append(path, n)
			return n.pick, nil
		})
		if pruned && res.Status == engine.OK {
			t.out.Pruned++
		} else if t.done(res) {
			return t.finish()
		}
		if len(res.Steps) < len(path) {
			t.out.Bad = &engine.Result{Status: engine.Diverged, Detail: "repeating the same choices gave a shorter run", Steps: res.Steps}
			return t.finish()
		}
		// Back up to the deepest node with something left to explore.
		for len(path) > 0 {
			n := path[len(path)-1]
			n.done = append(n.done, res.Steps[len(path)-1].Event)
			if n.pick = n.next(); n.pick >= 0 {
				break
			}
			path = path[:len(path)-1]
		}
		if len(path) == 0 {
			t.out.Exhausted = true
			break
		}
	}
	return t.finish()
}

func same(a, b []engine.Event) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID() != b[i].ID() {
			return false
		}
	}
	return true
}

// next returns the first event that is neither explored nor asleep, or -1.
func (n *node) next() int {
	skip := map[string]bool{}
	for _, e := range n.done {
		skip[e.Key()] = true
	}
	for _, e := range n.sleep {
		skip[e.Key()] = true
	}
	for _, i := range n.order {
		if !skip[n.enabled[i].Key()] {
			return i
		}
	}
	return -1
}
