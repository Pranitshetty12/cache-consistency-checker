package checker

import (
	"context"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

var binary string

func TestMain(m *testing.M) {
	if os.Getenv("CCC_CHILD") != "" {
		child()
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

// child is an app whose behaviour changes between runs.
func child() {
	rdb := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), MaxRetries: -1})
	http.HandleFunc("/random", func(w http.ResponseWriter, r *http.Request) {
		rdb.Set(r.Context(), "k", rand.Int63(), 0)
	})
	starts := 0
	if f := os.Getenv("COUNTER"); f != "" {
		b, _ := os.ReadFile(f)
		starts, _ = strconv.Atoi(string(b))
		starts++
		os.WriteFile(f, []byte(strconv.Itoa(starts)), 0o600)
	}
	http.HandleFunc("/flaky", func(w http.ResponseWriter, r *http.Request) {
		v := "v0"
		if starts == 3 { // the two probe runs come first
			v = "wrong"
		}
		rdb.Set(r.Context(), "k", v, 0)
	})
	http.ListenAndServe(os.Getenv("LISTEN_ADDR"), nil)
}

func config(t *testing.T, app ...string) engine.Config {
	t.Helper()
	pg, rd := os.Getenv("CCC_TEST_PG"), os.Getenv("CCC_TEST_REDIS")
	if pg == "" || rd == "" {
		t.Skip("set CCC_TEST_PG and CCC_TEST_REDIS")
	}
	return engine.Config{PGURL: "postgres://ccc:ccc-local-only@" + pg + "/ccc?sslmode=disable", RedisAddr: rd, App: app, MemoryMB: 4096}
}

func load(t *testing.T, name string) *scenario.Scenario {
	t.Helper()
	s, err := scenario.Load("../../corpus/scenarios/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func childScenario(t *testing.T, path string) *scenario.Scenario {
	t.Helper()
	s, err := scenario.Parse([]byte("version: 1\nname: t\nschema: ['create table items (id int primary key, value text)']\nseed: [\"insert into items values (1,'v0')\"]\n" +
		"objects: [{name: o, sql: 'select value from items where id=1', cache: {key: k}}]\nrules: [{name: converges}]\nrequests: [{id: a, method: GET, path: " + path + "}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func expect(t *testing.T, cfg engine.Config, s *scenario.Scenario, o Options, want report.Verdict) *report.Report {
	t.Helper()
	rep, err := Check(context.Background(), cfg, s, o)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != want || rep.Meaning == "" {
		t.Fatalf("got %s (%s), want %s", rep.Verdict, rep.Detail, want)
	}
	return rep
}

func TestFindShrinkReplayAndFixed(t *testing.T) {
	cfg := config(t, binary, "-app", "stale_fill", "-variant", "buggy")
	cfg.Reuse = true
	s := load(t, "stale_fill")
	rep := expect(t, cfg, s, Options{Seed: 1, MaxRuns: 200, Confirm: 3, ShrinkRuns: 200}, report.Violation)
	f := rep.Finding
	if !f.Confirmed || f.Replays.Reproduced != 3 || f.Shrunk == nil || f.ShrunkPlays.Reproduced != 3 {
		t.Fatalf("%+v", f)
	}
	if len(f.Shrunk.Scenario.Requests) != 2 || len(f.Shrunk.Steps) > len(f.Original.Steps) || len(s.Requests) != 4 {
		t.Fatalf("shrunk to %d requests, %d events", len(f.Shrunk.Scenario.Requests), len(f.Shrunk.Steps))
	}
	path := filepath.Join(t.TempDir(), "t.json")
	if err := report.Save(path, f.Shrunk); err != nil {
		t.Fatal(err)
	}
	tr, err := report.LoadTrace(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, d, r := Replay(context.Background(), cfg, tr, 2); v != report.Reproduced || r.Reproduced != 2 {
		t.Fatal(v, d)
	}
	// The same trace on the fixed app is neither a pass nor a fail.
	fixed := config(t, binary, "-app", "stale_fill", "-variant", "fixed")
	fixed.Reuse = true
	if v, d, _ := Replay(context.Background(), fixed, tr, 1); v != report.Diverged || !strings.Contains(d, "diverged") {
		t.Fatal(v, d)
	}
	if rep := expect(t, fixed, s, Options{Seed: 1, MaxRuns: 100}, report.NoneFound); rep.Runs != 100 || rep.Distinct == 0 || rep.Finding != nil || !strings.Contains(rep.Meaning, "does not mean") {
		t.Fatalf("%+v", rep)
	}
	// Tampering with a recorded reply must not pass as a reproduction.
	tr.Steps[2].Reply = "tampered"
	if v, _, _ := Replay(context.Background(), cfg, tr, 1); v != report.Diverged {
		t.Fatal(v)
	}
}

func TestRandomValuesAreNotControlled(t *testing.T) {
	cfg := config(t, os.Args[0])
	cfg.Env = []string{"CCC_CHILD=1"}
	if rep := expect(t, cfg, childScenario(t, "/random"), Options{MaxRuns: 5}, report.NotControlled); !strings.Contains(rep.Detail, "random") {
		t.Fatal(rep.Detail)
	}
}

func TestFindingThatDoesNotReplayIsUnconfirmed(t *testing.T) {
	cfg := config(t, os.Args[0])
	cfg.Env = []string{"CCC_CHILD=1", "COUNTER=" + filepath.Join(t.TempDir(), "n")}
	rep := expect(t, cfg, childScenario(t, "/flaky"), Options{MaxRuns: 5, Confirm: 2, ShrinkRuns: 10}, report.Unconfirmed)
	if rep.Finding.Confirmed || rep.Finding.Replays.Reproduced != 0 || rep.Finding.Shrunk != nil {
		t.Fatalf("%+v", rep.Finding)
	}
}

func TestProblemsAreErrorsNotPasses(t *testing.T) {
	cfg := config(t, "/no/such/app")
	expect(t, cfg, load(t, "stale_fill"), Options{MaxRuns: 5}, report.Error)
	cfg = config(t, binary, "-app", "nope")
	expect(t, cfg, load(t, "stale_fill"), Options{MaxRuns: 5}, report.Error)
	cfg.RedisAddr = "127.0.0.1:1"
	expect(t, cfg, load(t, "stale_fill"), Options{MaxRuns: 5}, report.Error)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Check(ctx, cfg, load(t, "stale_fill"), Options{}); err == nil {
		t.Fatal("a canceled check returned a report")
	}
}
