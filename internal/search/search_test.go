package search

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

var ctx = context.Background()

func search(t *testing.T, r Runner, o Options) *Outcome {
	t.Helper()
	out, err := Search(ctx, r, o)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rng(seed int) *rand.Rand { return rand.New(rand.NewPCG(uint64(seed), 7)) }

func staleFillModel(readers int) *model {
	v := "new"
	m := &model{objects: []string{"x"}, rules: []scenario.Rule{{Name: scenario.Converges}}}
	for i := 0; i < readers; i++ {
		m.lanes = append(m.lanes, mlane{id: fmt.Sprintf("r%d", i), ops: []mop{{"get", "x", ""}, {"sel", "x", ""}, {"set", "x", ""}}, reads: "x"})
	}
	m.lanes = append(m.lanes, mlane{id: "w", ops: []mop{{"upd", "x", v}, {"del", "x", ""}}, write: &rules.Write{Request: "w", Object: "x", Value: &v}})
	return m
}

// The pruning check: pruned search finds exactly the violations that full enumeration finds.
func TestPruningFindsExactlyTheSameViolations(t *testing.T) {
	saved, broken, total := 0, 0, 0
	for seed := 0; seed < 150; seed++ {
		m := randomModel(rng(seed))
		full := search(t, m, Options{Strategy: Exhaustive, KeepOn: true, MaxRuns: 60000})
		if !full.Exhausted {
			continue // too large to enumerate
		}
		pruned := search(t, m, Options{Strategy: Exhaustive, KeepOn: true, Prune: true})
		if !pruned.Exhausted || pruned.Bad != nil {
			t.Fatalf("seed %d: %+v", seed, pruned.Bad)
		}
		if !maps.Equal(full.All, pruned.All) {
			t.Fatalf("seed %d: full %v pruned %v lanes %+v", seed, slices.Sorted(maps.Keys(full.All)), slices.Sorted(maps.Keys(pruned.All)), m.lanes)
		}
		if full.Distinct != pruned.Distinct {
			t.Fatalf("seed %d: %d classes in full, %d in pruned", seed, full.Distinct, pruned.Distinct)
		}
		total++
		if pruned.Runs+pruned.Pruned < full.Runs {
			saved++
		}
		if len(full.All) > 0 {
			broken++
		}
	}
	if total < 100 || saved < total/2 || broken < total/4 {
		t.Fatalf("the check proves too little: %d models, %d smaller, %d with violations", total, saved, broken)
	}
}

// The pruning check itself must be able to fail: with wrong footprints it has to notice.
func TestPruningCheckNoticesWrongFootprints(t *testing.T) {
	for seed := 0; seed < 150; seed++ {
		m := randomModel(rng(seed))
		full := search(t, m, Options{Strategy: Exhaustive, KeepOn: true, MaxRuns: 60000})
		if !full.Exhausted {
			continue
		}
		m.broken = true
		if pruned := search(t, m, Options{Strategy: Exhaustive, KeepOn: true, Prune: true}); !maps.Equal(full.All, pruned.All) {
			return
		}
	}
	t.Fatal("wrong footprints were never noticed")
}

// Property: swapping adjacent events keeps the class exactly when they are independent.
func TestCanonicalIgnoresIndependentOrder(t *testing.T) {
	swaps := 0
	for seed := 0; seed < 100; seed++ {
		m := randomModel(rng(seed))
		res := m.Run(ctx, RandomChooser(rng(seed)))
		base := Canonical(res.Steps)
		for i := 0; i+1 < len(res.Steps); i++ {
			s := slices.Clone(res.Steps)
			s[i], s[i+1] = s[i+1], s[i]
			dep := engine.Dependent(s[i].Event, s[i+1].Event)
			if (Canonical(s) == base) == dep {
				t.Fatalf("seed %d swap %d: dependent=%v", seed, i, dep)
			}
			swaps++
		}
	}
	if swaps < 500 {
		t.Fatal(swaps)
	}
}

func TestSameSeedSameSchedules(t *testing.T) {
	for _, st := range []string{Random, PCT, Exhaustive} {
		record := func(seed uint64) (out []string) {
			m := staleFillModel(3)
			search(t, RunnerFunc(func(c context.Context, ch engine.Chooser) *engine.Result {
				res := m.Run(c, ch)
				for _, s := range res.Steps {
					out = append(out, s.Event.ID())
				}
				return res
			}), Options{Strategy: st, Seed: seed, MaxRuns: 40, KeepOn: true, Depth: 3, Prune: true})
			return out
		}
		a := record(5)
		if !slices.Equal(a, record(5)) {
			t.Errorf("%s: the same seed gave different schedules", st)
		}
		if st != Exhaustive && slices.Equal(a, record(6)) {
			t.Errorf("%s: another seed gave the same schedules", st)
		}
	}
}

func TestEveryStrategyFindsStaleFill(t *testing.T) {
	for _, o := range []Options{{Strategy: Random, Seed: 1, MaxRuns: 300}, {Strategy: PCT, Seed: 1, MaxRuns: 300, Depth: 3}, {Strategy: Exhaustive, Prune: true, MaxRuns: 2000}} {
		if out := search(t, staleFillModel(1), o); out.Found == nil {
			t.Errorf("%s: not found in %d runs", o.Strategy, out.Runs)
		}
	}
	if _, err := Search(ctx, staleFillModel(1), Options{Strategy: "magic"}); err == nil {
		t.Error("unknown strategy accepted")
	}
}

func TestBudgetsAndBadRuns(t *testing.T) {
	m := staleFillModel(3)
	for _, st := range []string{Random, PCT, Exhaustive} {
		out := search(t, m, Options{Strategy: st, MaxRuns: 7, KeepOn: true, Depth: 2})
		if out.Runs+out.Pruned != 7 {
			t.Errorf("%s: %d runs", st, out.Runs)
		}
		bad := search(t, RunnerFunc(func(context.Context, engine.Chooser) *engine.Result {
			return &engine.Result{Status: engine.Error, Detail: "x"}
		}), Options{Strategy: st, MaxRuns: 50, KeepOn: true})
		if bad.Bad == nil || bad.Runs != 1 {
			t.Errorf("%s: an error did not stop the search", st)
		}
	}
}

// A runner whose choices change between runs must not be explored as if nothing happened.
func TestExhaustiveNoticesNondeterminism(t *testing.T) {
	n := 0
	out := search(t, RunnerFunc(func(c context.Context, ch engine.Chooser) *engine.Result {
		n++
		m := staleFillModel(1)
		if n > 1 {
			m.lanes[0].ops[0].obj = "y"
		}
		return m.Run(c, ch)
	}), Options{Strategy: Exhaustive, KeepOn: true, MaxRuns: 100})
	if out.Bad == nil || out.Bad.Status != engine.Diverged {
		t.Fatalf("%+v", out)
	}
}

// Property: shrinking keeps the bug, never grows its inputs, and when it says 1-minimal no
// single removal keeps the bug. Checked independently of the shrinker.
func TestShrinkIsOneMinimal(t *testing.T) {
	checked := 0
	for seed := 0; seed < 300; seed++ {
		m := randomModel(rng(seed))
		// A bystander that the shrinker should remove.
		m.lanes = append(m.lanes, mlane{id: "z", ops: []mop{{"get", "z", ""}, {"get", "z", ""}}})
		out := search(t, m, Options{Strategy: Random, Seed: uint64(seed), MaxRuns: 300})
		if out.Found == nil {
			continue
		}
		bug := out.Found.Violations[0]
		with := func(keep []string) Runner { return m.keep(keep) }
		s, err := Shrink(ctx, with, m.ids(), out.Found.Steps, bug, 2000)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !hasBug(s.Result, bug) || slices.Contains(s.Requests, "z") || len(s.Requests) > len(m.lanes) {
			t.Fatalf("seed %d: %+v", seed, s)
		}
		if !hasBug(m.keep(s.Requests).Run(ctx, Guided(s.Directives)), bug) {
			t.Fatalf("seed %d: the directives do not reproduce the bug", seed)
		}
		if !s.OneMinimal {
			continue
		}
		checked++
		for i := range s.Directives {
			if hasBug(m.keep(s.Requests).Run(ctx, Guided(without(s.Directives, i, 1))), bug) {
				t.Fatalf("seed %d: directive %d is not needed: %+v", seed, i, s.Directives)
			}
		}
		for i := range s.Requests {
			if len(s.Requests) > 1 && hasBug(m.keep(without(s.Requests, i, 1)).Run(ctx, Guided(s.Directives)), bug) {
				t.Fatalf("seed %d: request %s is not needed", seed, s.Requests[i])
			}
		}
	}
	if checked < 100 {
		t.Fatalf("only %d shrinks were checked", checked)
	}
}

func TestShrinkRefusesATraceThatDoesNotReproduce(t *testing.T) {
	m := staleFillModel(1)
	out := search(t, m, Options{Strategy: Random, Seed: 1, MaxRuns: 300})
	fixed := staleFillModel(1)
	fixed.lanes[0].ops = fixed.lanes[0].ops[:2]
	if _, err := Shrink(ctx, func([]string) Runner { return fixed }, fixed.ids(), out.Found.Steps, out.Found.Violations[0], 100); err == nil {
		t.Fatal("accepted")
	}
	s, err := Shrink(ctx, func(k []string) Runner { return m.keep(k) }, m.ids(), out.Found.Steps, out.Found.Violations[0], 2)
	if err != nil || s.OneMinimal {
		t.Fatalf("a shrink cut short must not claim to be 1-minimal: %v", err)
	}
}

func TestFollowDiverges(t *testing.T) {
	m := staleFillModel(1)
	res := m.Run(ctx, RandomChooser(rng(1)))
	var ids []string
	for _, s := range res.Steps {
		ids = append(ids, s.Event.ID())
	}
	same := func(s string) string { return s }
	if r := m.Run(ctx, Follow(ids, same)); r.Status == engine.Diverged || Canonical(r.Steps) != Canonical(res.Steps) {
		t.Fatal(r.Detail)
	}
	if r := m.Run(ctx, Follow(ids[:3], same)); r.Status != engine.Diverged {
		t.Fatal("short trace accepted")
	}
	ids[2] = "op nobody#9"
	if r := m.Run(ctx, Follow(ids, same)); r.Status != engine.Diverged {
		t.Fatal("wrong event accepted")
	}
}
