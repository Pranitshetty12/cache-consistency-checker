package engine

import (
	"context"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/proxy"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/store"
)

// stressGate lets everything run at full speed. It only numbers events, notes commits, and
// fires faults at randomly chosen operations.
type stressGate struct {
	e       *Engine
	ctx     context.Context
	mu      sync.Mutex
	clock   int
	ops     int
	faults  map[int]string // operation number -> fault
	crash   chan struct{}
	hist    *rules.History
	rejects string
	err     error
	dead    bool
}

func (g *stressGate) tick() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clock++
	return g.clock
}

func (g *stressGate) Before(op *proxy.Op) proxy.Action {
	g.mu.Lock()
	g.clock++
	g.ops++
	fault := g.faults[g.ops]
	delete(g.faults, g.ops)
	g.mu.Unlock()
	switch fault {
	case DropBefore:
		return proxy.Drop
	case Expire:
		if ks := g.e.rp.Expirable(); len(ks) > 0 {
			g.e.rp.Forget(ks[0])
			g.mu.Lock()
			if err := g.e.st.Delete(g.ctx, ks[0]); err != nil {
				g.err = err
			}
			g.mu.Unlock()
		}
	case Crash:
		close(g.crash)
		<-op.Gone
		return proxy.Drop
	}
	return proxy.Forward
}

func (g *stressGate) After(op *proxy.Op, _ proxy.Reply) proxy.Action {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clock++
	if op.Commit && !g.dead {
		g.commit()
	}
	return proxy.Forward
}

// commit must be called with the lock held.
func (g *stressGate) commit() {
	vals, err := g.e.st.DB(g.ctx)
	if err != nil {
		g.err = err
		return
	}
	for o, v := range vals {
		vs := g.hist.Versions[o]
		old := vs[len(vs)-1].Value
		if (old == nil) == (v == nil) && (v == nil || *old == *v) {
			continue
		}
		g.hist.Versions[o] = append(vs, rules.Version{Value: v, Step: g.clock})
	}
}

func (g *stressGate) Rejected(kind, m string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rejects = kind + ": " + m
}

func (g *stressGate) Failed(_ string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.dead {
		g.err = err
	}
}

// Stress sends every request at once, with no control over the order. Faults from the
// scenario's budget fire at random operations, so stress gets the same chances.
func (e *Engine) Stress(ctx context.Context, rng *rand.Rand) *Result {
	e.Runs++
	ctx, cancel := context.WithTimeout(ctx, time.Duration(e.scn.Limits.RunMS)*time.Millisecond)
	defer cancel()
	bad := func(err error) *Result {
		e.dirty = true
		st, d := statusOf(err)
		return &Result{Status: st, Detail: d}
	}
	if err := e.ready(ctx); err != nil {
		return bad(err)
	}
	db, err := e.st.DB(ctx)
	if err != nil {
		return bad(err)
	}
	h := rules.History{Versions: map[string][]rules.Version{}, Incomplete: true}
	for o, v := range db {
		h.Versions[o] = []rules.Version{{Value: v}}
	}
	g := &stressGate{e: e, ctx: ctx, hist: &h, faults: map[int]string{}, crash: make(chan struct{})}
	spread := 4 * len(e.scn.Requests) // about the number of operations in a run
	put := func(n int, kind string) {
		for i := 0; i < n; i++ {
			g.faults[1+rng.IntN(spread)] = kind
		}
	}
	put(min(1, e.scn.Faults.Crash), Crash)
	put(e.scn.Faults.Expiry, Expire)
	put(e.scn.Faults.Drop, DropBefore)
	e.rp.SetGate(g)
	e.pp.SetGate(g)

	doneCh := map[string]chan struct{}{}
	for _, q := range e.scn.Requests {
		doneCh[q.ID] = make(chan struct{})
	}
	var wg sync.WaitGroup
	addr, tr := e.addr, e.tr
	for i := range e.scn.Requests {
		q := &e.scn.Requests[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(doneCh[q.ID])
			for _, a := range q.After {
				<-doneCh[a]
			}
			start := g.tick()
			status, body, err := send(ctx, tr, addr, q)
			end := g.tick()
			good := err == nil && status >= 200 && status < 300
			g.mu.Lock()
			defer g.mu.Unlock()
			if rd := q.Read; rd != nil && (good || err == nil && status == http.StatusNotFound) {
				o := rules.Read{Request: q.ID, Client: q.Client, Object: rd.Object, Start: start, End: end}
				if good && rd.Field == "" {
					o.Value = &body
				} else if good {
					o.Value = store.JSONField(body, rd.Field)
				}
				h.Reads = append(h.Reads, o)
			}
			if w := q.Write; w != nil {
				h.Writes = append(h.Writes, rules.Write{Request: q.ID, Client: q.Client, Object: w.Object, Value: w.Value, Start: start, End: end, Acked: good})
			}
		}()
	}
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	select {
	case <-g.crash:
		g.mu.Lock()
		g.dead = true
		g.mu.Unlock()
		e.stopApp()
		<-all
		if err := e.st.WaitGone(ctx, 0); err != nil {
			return bad(err)
		}
		if err := e.startApp(); err != nil {
			return bad(err)
		}
	case <-all:
	}
	if ctx.Err() != nil {
		return bad(fail(Error, "the stress run took longer than %d ms", e.scn.Limits.RunMS))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.rejects != "":
		return bad(fail(Unsupported, "%s", g.rejects))
	case g.err != nil:
		return bad(g.err)
	}
	g.commit()
	cache, err := e.st.Cache(ctx)
	if err != nil {
		return bad(err)
	}
	if db, err = e.st.DB(ctx); err != nil {
		return bad(err)
	}
	for _, o := range e.scn.Objects {
		f := rules.Final{Object: o.Name, DB: db[o.Name]}
		if raw, found := cache[o.Cache.Key]; found {
			f.Cached, f.Cache = true, store.Decode(o.Cache, raw)
		}
		h.Finals = append(h.Finals, f)
	}
	res := &Result{Status: OK, History: h, Violations: rules.Check(e.scn.Rules, h)}
	if len(res.Violations) > 0 {
		res.Status = Violated
	}
	return res
}
