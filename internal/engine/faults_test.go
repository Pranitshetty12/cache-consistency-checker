package engine_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

// childApp is an app with one endpoint per awkward behaviour.
func childApp() {
	ctx := context.Background()
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		panic(err)
	}
	rdb := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), MaxRetries: -1, ReadTimeout: time.Minute, ContextTimeoutEnabled: true})
	var mu sync.Mutex
	check := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), 500)
		}
	}
	tx := func(w http.ResponseWriter, r *http.Request, sql ...string) {
		t, err := db.Begin(r.Context())
		if err != nil {
			check(w, err)
			return
		}
		defer t.Rollback(ctx)
		for _, q := range sql {
			if _, err := t.Exec(r.Context(), q); err != nil {
				check(w, err)
				return
			}
		}
		check(w, t.Commit(r.Context()))
	}
	http.HandleFunc("/background", func(w http.ResponseWriter, r *http.Request) {
		go func() { time.Sleep(20 * time.Millisecond); rdb.Set(ctx, "k", "late", 0) }()
	})
	http.HandleFunc("/parallel", func(w http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); rdb.Get(ctx, fmt.Sprint("p", i)) }()
		}
		wg.Wait()
	})
	http.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) { rdb.Get(ctx, "k"); select {} })
	http.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) {
		rdb.Get(ctx, "k")
		fmt.Println("boom at", os.Getenv("DATABASE_URL"))
		os.Exit(7)
	})
	http.HandleFunc("/timer", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		rdb.Get(c, "k")
	})
	http.HandleFunc("/mutex", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		check(w, rdb.Incr(ctx, "n").Err())
		if r.URL.Query().Has("two") {
			rdb.Get(ctx, "k")
		}
	})
	http.HandleFunc("/bad", func(w http.ResponseWriter, r *http.Request) { check(w, rdb.FlushAll(ctx).Err()) })
	http.HandleFunc("/set", func(w http.ResponseWriter, r *http.Request) {
		check(w, rdb.Set(ctx, "k", r.URL.Query().Get("v"), 0).Err())
	})
	http.HandleFunc("/setex", func(w http.ResponseWriter, r *http.Request) {
		check(w, rdb.Set(ctx, "k", "v", time.Hour).Err())
		rdb.Get(ctx, "other")
	})
	http.HandleFunc("/tx", func(w http.ResponseWriter, r *http.Request) {
		tx(w, r, "update items set value='"+r.URL.Query().Get("v")+"' where id=1", "select 1 from items")
	})
	http.HandleFunc("/auto", func(w http.ResponseWriter, r *http.Request) {
		_, err := db.Exec(ctx, "update items set value='"+r.URL.Query().Get("v")+"' where id=1")
		check(w, err)
	})
	http.HandleFunc("/ab", func(w http.ResponseWriter, r *http.Request) {
		tx(w, r, "update items set value='ab' where id=1", "update items set value='ab' where id=2")
	})
	http.HandleFunc("/ba", func(w http.ResponseWriter, r *http.Request) {
		tx(w, r, "update items set value='ba' where id=2", "update items set value='ba' where id=1")
	})
	http.HandleFunc("/rollback", func(w http.ResponseWriter, r *http.Request) {
		t, _ := db.Begin(ctx)
		t.Exec(ctx, "update items set value='gone' where id=1")
		t.Rollback(ctx)
	})
	http.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		_, err := db.Exec(ctx, "select pg_sleep(0.6)")
		check(w, err)
	})
	http.HandleFunc("/fk", func(w http.ResponseWriter, r *http.Request) {
		err := pgx.BeginFunc(ctx, db, func(t pgx.Tx) error { _, err := t.Exec(ctx, "insert into items values (1,'dup')"); return err })
		if err == nil {
			panic("expected an error")
		}
	})
	http.ListenAndServe(os.Getenv("LISTEN_ADDR"), nil)
}

// child builds an engine over childApp. reqs are "id path" pairs, with "id<dep path" to order.
func child(t *testing.T, faults string, reqs ...string) *engine.Engine {
	t.Helper()
	pg, rd := os.Getenv("CCC_TEST_PG"), os.Getenv("CCC_TEST_REDIS")
	if pg == "" || rd == "" {
		t.Skip("set CCC_TEST_PG and CCC_TEST_REDIS")
	}
	y := "version: 1\nname: t\nschema: ['create table items (id int primary key, value text)']\nseed: [\"insert into items values (1,'v0'),(2,'x')\"]\n" +
		"objects: [{name: o, sql: 'select value from items where id=1', cache: {key: k}}]\nrules: [{name: converges}]\nlimits: {block_ms: 250, run_ms: 8000}\n" + faults + "\nrequests:\n"
	for _, q := range reqs {
		f := strings.Fields(q)
		id, dep, _ := strings.Cut(f[0], "<")
		y += fmt.Sprintf("  - {id: %s, method: GET, path: '%s', after: [%s]}\n", id, f[1], dep)
	}
	scn, err := scenario.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(context.Background(), engine.Config{PGURL: "postgres://ccc:ccc-local-only@" + pg + "/ccc?sslmode=disable", RedisAddr: rd,
		App: []string{os.Args[0]}, Env: []string{"CCC_CHILD=1"}, MemoryMB: 4096, Tail: 100 * time.Millisecond}, scn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// script picks events by key in order, then the first ordinary event.
func script(keys ...string) engine.Chooser {
	i := 0
	return func(ev []engine.Event, _ *engine.Step) (int, error) {
		if i < len(keys) {
			for j, e := range ev {
				if e.Key() == keys[i] {
					i++
					return j, nil
				}
			}
			var have []string
			for _, e := range ev {
				have = append(have, e.Key())
			}
			return 0, fmt.Errorf("event %q is not enabled, only %v", keys[i], have)
		}
		for j, e := range ev {
			if !e.Fault() {
				return j, nil
			}
		}
		return 0, nil
	}
}

func want(t *testing.T, res *engine.Result, st engine.Status, detail string) {
	t.Helper()
	if res.Status != st || !strings.Contains(res.Detail, detail) {
		t.Fatalf("got %s %q, want %s %q", res.Status, res.Detail, st, detail)
	}
}

func run(e *engine.Engine, keys ...string) *engine.Result {
	return e.Run(context.Background(), script(keys...))
}

func versions(res *engine.Result) (out []string) {
	for _, v := range res.History.Versions["o"] {
		out = append(out, *v.Value)
	}
	return out
}

func TestUncontrolledBehaviourIsReported(t *testing.T) {
	want(t, run(child(t, "", "a /background")), engine.NotControlled, "no request was allowed to run")
	par := script()
	want(t, child(t, "", "a /parallel").Run(context.Background(), func(ev []engine.Event, p *engine.Step) (int, error) {
		time.Sleep(100 * time.Millisecond)
		return par(ev, p)
	}), engine.NotControlled, "parallel work inside one request")
	e := child(t, "", "a /timer", "b /set?v=v0")
	slow := script("start a#0")
	res := e.Run(context.Background(), func(ev []engine.Event, p *engine.Step) (int, error) {
		if p != nil {
			time.Sleep(300 * time.Millisecond)
		}
		return slow(ev, p)
	})
	want(t, res, engine.NotControlled, "timer")
	// The engine recovers for the next run.
	if res := e.Run(context.Background(), script("start b#0")); res.Status == engine.Error {
		t.Fatal(res.Detail)
	}
}

func TestBackgroundAfterRunIsReportedNextTime(t *testing.T) {
	e := child(t, "", "a /background")
	e.SetTail(0)
	want(t, run(e), engine.OK, "")
	time.Sleep(200 * time.Millisecond)
	want(t, run(e), engine.NotControlled, "after a run had ended")
}

func TestHangExitAndUnsupported(t *testing.T) {
	want(t, run(child(t, "", "a /hang")), engine.Error, "the app hangs: requests a")
	// A crash fault that is available must not hide the hang.
	want(t, run(child(t, "faults: {crash: 1}", "a /hang")), engine.Error, "the app hangs")
	res := run(child(t, "", "a /exit"))
	if res.Status != engine.Error && res.Status != engine.NotControlled {
		t.Fatal(res.Status, res.Detail)
	}
	if strings.Contains(res.Detail, "ccc_app_") && !strings.Contains(res.Detail, "[redacted]") {
		t.Fatalf("the app's database password leaked: %s", res.Detail)
	}
	want(t, run(child(t, "", "a /bad")), engine.Unsupported, "FLUSHALL")
}

func TestMutexInsideAppIsFollowed(t *testing.T) {
	e := child(t, "", "a /mutex", "b /mutex")
	res := run(e, "start a#0", "start b#0")
	want(t, res, engine.OK, "")
	// With two operations under the mutex, the second could come from either request.
	want(t, run(child(t, "", "a /mutex?two", "b /mutex"), "start a#0", "start b#0"), engine.NotControlled, "2 requests could have sent it")
	if !strings.Contains(res.Steps[1].Note, "inside the app") {
		t.Fatalf("%+v", res.Steps[1])
	}
	var ops []string
	for _, s := range res.Steps {
		ops = append(ops, s.Event.Key())
	}
	if w := []string{"start a#0", "start b#0", "op a#1", "op b#1"}; !slices.Equal(ops, w) {
		t.Fatal(ops)
	}
}

func TestRowLockIsFollowedAndEveryVersionSeen(t *testing.T) {
	e := child(t, "", "a /tx?v=a", "b /tx?v=b")
	res := run(e, "start a#0", "op a#1", "start b#0", "op b#1", "op a#2", "op a#3", "reply b#1")
	want(t, res, engine.OK, "")
	if !strings.Contains(res.Steps[3].Note, "lock in Postgres") || !slices.Equal(versions(res), []string{"v0", "a", "b"}) {
		t.Fatalf("%v %+v", versions(res), res.Steps[3])
	}
	// b commits by itself the moment a commits. Both values must be seen.
	e = child(t, "", "a /tx?v=a", "b /auto?v=b")
	res = run(e, "start a#0", "op a#1", "start b#0", "op b#1", "op a#2", "op a#3", "reply b#1")
	want(t, res, engine.OK, "")
	if !slices.Equal(versions(res), []string{"v0", "a", "b"}) {
		t.Fatal(versions(res))
	}
	e = child(t, "", "a /tx?v=a", "b /auto?v=b", "c /auto?v=c")
	want(t, run(e, "start a#0", "op a#1", "start b#0", "op b#1", "start c#0", "op c#1", "op a#2", "op a#3"), engine.NotControlled, "order cannot be observed")
}

func TestPostgresDeadlockIsResolved(t *testing.T) {
	e := child(t, "", "a /ab", "b /ba")
	res := run(e, "start a#0", "op a#1", "start b#0", "op b#1", "op a#2", "op b#2")
	want(t, res, engine.OK, "")
	if n := len(res.History.Versions["o"]); n != 2 {
		t.Fatalf("%d versions", n)
	}
}

func TestRollbackMakesNoVersion(t *testing.T) {
	res := run(child(t, "", "a /rollback", "b /fk"))
	want(t, res, engine.OK, "")
	if len(versions(res)) != 1 {
		t.Fatal(versions(res))
	}
}

func TestDroppedConnections(t *testing.T) {
	e := child(t, "faults: {drop_connection: 1}", "a /set?v=x")
	res := run(e, "start a#0", "drop_before a#1")
	want(t, res, engine.OK, "")
	if len(res.Steps[1].Cache) != 0 {
		t.Fatal("the operation ran")
	}
	res = run(e, "start a#0", "drop_after a#1")
	want(t, res, engine.Violated, "")
	if res.Steps[1].Cache["k"] != "x" {
		t.Fatal("the operation did not run")
	}
	e = child(t, "faults: {drop_connection: 1}", "a /tx?v=a")
	if res = run(e, "start a#0", "op a#1", "op a#2", "drop_before a#3"); len(versions(res)) != 1 {
		t.Fatal("a commit that never arrived took effect", res.Status, res.Detail)
	}
	if res = run(e, "start a#0", "op a#1", "op a#2", "drop_after a#3"); !slices.Equal(versions(res), []string{"v0", "a"}) {
		t.Fatal("a commit whose reply was lost did not take effect", res.Status, res.Detail)
	}
}

func TestExpiryIsAnEvent(t *testing.T) {
	e := child(t, "faults: {expiry: 1}", "a /setex")
	res := run(e, "start a#0", "op a#1", "expire k")
	want(t, res, engine.OK, "")
	if res.Steps[1].Cache["k"] != "v" || len(res.Steps[2].Cache) != 0 {
		t.Fatalf("%+v", res.Steps)
	}
	want(t, run(e, "start a#0", "expire k"), engine.Error, "not enabled")
	e.SetReuse(true)
	want(t, run(e), engine.Violated, "") // never expires on its own
}

func TestLateReply(t *testing.T) {
	e := child(t, "faults: {late_reply: 1}", "a /set?v=x", "b /set?v=v0")
	res := run(e, "start a#0", "late a#1", "start b#0", "op b#1", "reply a#1")
	want(t, res, engine.OK, "")
	if res.Steps[1].Note != "reply held" || len(res.Steps[1].Ended) != 0 || !slices.Equal(res.Steps[4].Ended, []string{"a"}) {
		t.Fatalf("%+v", res.Steps)
	}
}

func TestCrashAndRestart(t *testing.T) {
	e := child(t, "faults: {crash: 1}", "a /tx?v=a", "b<a /set?v=v0")
	res := run(e, "start a#0", "op a#1", "op a#2", "crash", "start b#0")
	want(t, res, engine.OK, "")
	if len(versions(res)) != 1 || !slices.Equal(res.Steps[3].Ended, []string{"a"}) {
		t.Fatal("the crash must roll back the open transaction", versions(res))
	}
	if e.Restarts != 2 {
		t.Fatal("restarts", e.Restarts)
	}
}

// A slow statement is not a blocked one, however long it takes.
func TestSlowReplyIsNotBlocking(t *testing.T) {
	e := child(t, "", "a /slow", "b /set?v=v0")
	res := run(e, "start a#0", "op a#1")
	want(t, res, engine.OK, "")
	if s := res.Steps[1]; s.Note != "" || !slices.Equal(s.Ended, []string{"a"}) {
		t.Fatalf("%+v", s)
	}
}

// Losing a proxy in the middle of a run must never look like a pass.
func TestProxyCrashIsAnError(t *testing.T) {
	for _, after := range []int{1, 2} {
		e := child(t, "", "a /tx?v=a", "b /set?v=v0")
		plain, n := script("start a#0"), 0
		res := e.Run(context.Background(), func(ev []engine.Event, p *engine.Step) (int, error) {
			if n++; n == after+1 {
				e.CloseProxies()
			}
			return plain(ev, p)
		})
		if res.Status == engine.OK || res.Status == engine.Violated {
			t.Fatalf("after %d events: %s", after, res.Status)
		}
	}
}

func TestServersDown(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("CCC_TEST_PG") == "" {
		t.Skip()
	}
	scn, _ := scenario.Load("../../corpus/scenarios/stale_fill.yaml")
	if _, err := engine.New(ctx, engine.Config{PGURL: "postgres://a:secretpw@127.0.0.1:1/x?sslmode=disable", RedisAddr: "127.0.0.1:1"}, scn); err == nil || strings.Contains(err.Error(), "secretpw") {
		t.Fatal("want an error without the password", err)
	}
	if _, err := engine.New(ctx, engine.Config{PGURL: "postgres://ccc:ccc-local-only@" + os.Getenv("CCC_TEST_PG") + "/ccc?sslmode=disable", RedisAddr: "127.0.0.1:1"}, scn); err == nil || !strings.Contains(err.Error(), "redis") {
		t.Fatal(err)
	}
}

func TestDependentIsConservative(t *testing.T) {
	ev := func(lane string, f engine.Foot) engine.Event {
		return engine.Event{Kind: engine.OpRun, Lane: lane, Foot: f}
	}
	a := ev("a", engine.Foot{Reads: []string{"redis:k"}})
	for name, c := range map[string]struct {
		x, y engine.Event
		dep  bool
	}{
		"two reads":         {a, ev("b", engine.Foot{Reads: []string{"redis:k"}}), false},
		"read write":        {a, ev("b", engine.Foot{Writes: []string{"redis:k"}}), true},
		"other key":         {a, ev("b", engine.Foot{Writes: []string{"redis:z"}}), false},
		"same request":      {a, ev("a", engine.Foot{}), true},
		"any table":         {ev("a", engine.Foot{Reads: []string{"pg:items"}}), ev("b", engine.Foot{Writes: []string{"pg:*"}}), true},
		"any table, redis":  {a, ev("b", engine.Foot{Writes: []string{"pg:*"}}), false},
		"start and end":     {ev("a", engine.Foot{Start: true}), ev("b", engine.Foot{End: true}), true},
		"two starts":        {ev("a", engine.Foot{Start: true}), ev("b", engine.Foot{Start: true}), false},
		"end and version":   {ev("a", engine.Foot{End: true}), ev("b", engine.Foot{Ver: true}), true},
		"start and version": {ev("a", engine.Foot{Start: true}), ev("b", engine.Foot{Ver: true}), true},
		"global":            {a, engine.Event{Kind: engine.Crash, Foot: engine.Foot{Global: true}}, true},
		"fault and end":     {engine.Event{Kind: engine.Expire, Text: "z"}, ev("b", engine.Foot{End: true}), true},
		"two faults":        {engine.Event{Kind: engine.Expire, Text: "a"}, engine.Event{Kind: engine.Expire, Text: "b"}, true},
	} {
		if engine.Dependent(c.x, c.y) != c.dep || engine.Dependent(c.y, c.x) != c.dep {
			t.Error(name)
		}
	}
}
