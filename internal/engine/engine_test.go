package engine_test

import (
	"context"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

var binary string

func TestMain(m *testing.M) {
	if os.Getenv("CCC_CHILD") != "" {
		childApp()
	}
	dir, err := os.MkdirTemp("", "ccc")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "corpusapp")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if os.Getenv("CCC_TEST_PG") != "" {
		if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/corpusapp").CombinedOutput(); err != nil {
			panic(string(out))
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func open(t *testing.T, name, variant string, reuse bool) *engine.Engine {
	t.Helper()
	pg, rd := os.Getenv("CCC_TEST_PG"), os.Getenv("CCC_TEST_REDIS")
	if pg == "" || rd == "" {
		t.Skip("set CCC_TEST_PG and CCC_TEST_REDIS")
	}
	scn, err := scenario.Load("../../corpus/scenarios/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(context.Background(), engine.Config{PGURL: "postgres://ccc:ccc-local-only@" + pg + "/ccc?sslmode=disable",
		RedisAddr: rd, App: []string{binary, "-app", name, "-variant", variant}, Reuse: reuse}, scn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// follow replays the exact events of a run.
func follow(steps []engine.Step) engine.Chooser {
	i := 0
	return func(ev []engine.Event, _ *engine.Step) (int, error) {
		if i >= len(steps) {
			return 0, engine.ErrDiverged
		}
		want := steps[i].Event.ID()
		i++
		for j, e := range ev {
			if e.ID() == want {
				return j, nil
			}
		}
		return 0, engine.ErrDiverged
	}
}

// TestGateStaleFill is the M2 gate.
func TestGateStaleFill(t *testing.T) {
	ctx := context.Background()
	const budget = 200
	e := open(t, "stale_fill", "buggy", true)
	out, err := search.Search(ctx, e, search.Options{Strategy: search.Random, Seed: 1, MaxRuns: budget})
	if err != nil {
		t.Fatal(err)
	}
	if out.Found == nil {
		t.Fatalf("not found in %d runs, bad run: %+v", out.Runs, out.Bad)
	}
	t.Logf("found in run %d after %s with %d events: %s", out.FoundRun, out.FoundAfter, len(out.Found.Steps), out.Found.Violations[0].Reason)
	e.SetReuse(false)
	for i := 0; i < 100; i++ {
		res := e.Run(ctx, follow(out.Found.Steps))
		if res.Status != engine.Violated || !res.Violations[0].Same(out.Found.Violations[0]) {
			t.Fatalf("replay %d: %s %s", i, res.Status, res.Detail)
		}
	}
	f := open(t, "stale_fill", "fixed", true)
	fixed, _ := search.Search(ctx, f, search.Options{Strategy: search.Random, Seed: 1, MaxRuns: budget})
	if fixed.Found != nil || fixed.Bad != nil || fixed.Runs != budget {
		t.Fatalf("fixed version: %+v %+v after %d runs", fixed.Found, fixed.Bad, fixed.Runs)
	}
	t.Logf("fixed version: none found within %d runs (%s)", fixed.Runs, fixed.Elapsed)
	e.SetReuse(true)
	hits := 0
	for i := 0; i < budget; i++ {
		res := e.Stress(ctx, rand.New(rand.NewPCG(1, uint64(i))))
		switch res.Status {
		case engine.Violated:
			hits++
		case engine.OK:
		default:
			t.Fatalf("stress run %d: %s %s", i, res.Status, res.Detail)
		}
	}
	t.Logf("plain stress with the same requests: %d of %d runs broke the rule", hits, budget)
}
