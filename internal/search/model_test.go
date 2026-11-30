package search

import (
	"context"
	"fmt"
	"math/rand/v2"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

// mop is one operation of a model program. Registers are per request.
type mop struct {
	kind string // get, set, del, sel, upd
	obj  string
	val  string // upd: value written; set: "" means the register
}

type mlane struct {
	id, client string
	ops        []mop
	write      *rules.Write
	reads      string // object observed by the response
}

// model is a tiny in-memory app with a cache and a database. It offers the same events as the
// real engine but runs in microseconds, so whole search spaces can be enumerated.
type model struct {
	lanes   []mlane
	objects []string
	seed    map[string]string // cached before the run
	expiry  int
	rules   []scenario.Rule
	broken  bool // test hook: footprints are wrong, so pruning becomes unsound
	runs    int
}

func (m *model) keep(ids []string) *model {
	c := *m
	c.lanes = nil
	for _, l := range m.lanes {
		for _, id := range ids {
			if id == l.id {
				c.lanes = append(c.lanes, l)
			}
		}
	}
	return &c
}

func (m *model) ids() (out []string) {
	for _, l := range m.lanes {
		out = append(out, l.id)
	}
	return out
}

func (m *model) Run(_ context.Context, choose engine.Chooser) *engine.Result {
	m.runs++
	cache, db := map[string]string{}, map[string]string{}
	h := rules.History{Versions: map[string][]rules.Version{}}
	for _, o := range m.objects {
		db[o] = "old"
		v := "old"
		h.Versions[o] = []rules.Version{{Value: &v}}
		if s, ok := m.seed[o]; ok {
			cache[o] = s
		}
	}
	type st struct {
		started bool
		pc      int
		reg     *string
		start   int
	}
	state := make([]st, len(m.lanes))
	budget := m.expiry
	var steps []engine.Step
	foot := func(p mop) engine.Foot {
		if m.broken {
			return engine.Foot{}
		}
		switch p.kind {
		case "get":
			return engine.Foot{Reads: []string{"redis:" + p.obj}}
		case "sel":
			return engine.Foot{Reads: []string{"pg:" + p.obj}}
		case "upd":
			return engine.Foot{Writes: []string{"pg:" + p.obj}}
		}
		return engine.Foot{Writes: []string{"redis:" + p.obj}}
	}
	for {
		var ev []engine.Event
		var who []int
		left := false
		for i, l := range m.lanes {
			switch {
			case !state[i].started:
				ev, who, left = append(ev, engine.Event{Kind: engine.Start, Lane: l.id, Foot: engine.Foot{Start: true}}), append(who, i), true
			case state[i].pc < len(l.ops):
				p := l.ops[state[i].pc]
				ev, who, left = append(ev, engine.Event{Kind: engine.OpRun, Lane: l.id, N: state[i].pc + 1, Text: p.kind + " " + p.obj, Foot: foot(p)}), append(who, i), true
			}
		}
		if !left {
			break
		}
		if budget > 0 {
			for _, o := range m.objects {
				if _, ok := cache[o]; ok {
					ev, who = append(ev, engine.Event{Kind: engine.Expire, Text: o, Foot: engine.Foot{Writes: []string{"redis:" + o}}}), append(who, -1)
				}
			}
		}
		var prev *engine.Step
		if n := len(steps); n > 0 {
			prev = &steps[n-1]
		}
		c, err := choose(ev, prev)
		if err != nil {
			return &engine.Result{Status: engine.Diverged, Detail: err.Error(), Steps: steps}
		}
		e, i, n := ev[c], who[c], len(steps)+1
		step := engine.Step{N: n, Event: e}
		finish := func() {
			l := m.lanes[i]
			step.Ended, step.Event.Foot.End = []string{l.id}, !m.broken
			if l.reads != "" {
				h.Reads = append(h.Reads, rules.Read{Request: l.id, Client: l.client, Object: l.reads, Value: state[i].reg, Start: state[i].start, End: n})
			}
			if l.write != nil {
				w := *l.write
				w.Start, w.End, w.Acked = state[i].start, n, true
				h.Writes = append(h.Writes, w)
			}
		}
		switch e.Kind {
		case engine.Expire:
			budget--
			delete(cache, e.Text)
		case engine.Start:
			state[i].started, state[i].start = true, n
			if len(m.lanes[i].ops) == 0 {
				finish()
			}
		default:
			p := m.lanes[i].ops[state[i].pc]
			state[i].pc++
			switch p.kind {
			case "get":
				if v, ok := cache[p.obj]; ok {
					state[i].reg = &v
					state[i].pc = len(m.lanes[i].ops) // a hit ends a cache-aside read
				}
			case "sel":
				v := db[p.obj]
				state[i].reg = &v
			case "set":
				v := p.val
				if v == "" {
					v = *state[i].reg
				}
				cache[p.obj] = v
			case "del":
				delete(cache, p.obj)
			case "upd":
				if db[p.obj] != p.val {
					db[p.obj] = p.val
					v := p.val
					h.Versions[p.obj] = append(h.Versions[p.obj], rules.Version{Value: &v, Step: n})
					step.Event.Foot.Ver = !m.broken
				}
			}
			if state[i].pc >= len(m.lanes[i].ops) {
				finish()
			}
		}
		steps = append(steps, step)
	}
	for _, o := range m.objects {
		d := db[o]
		f := rules.Final{Object: o, DB: &d}
		if v, ok := cache[o]; ok {
			f.Cached, f.Cache = true, &v
		}
		h.Finals = append(h.Finals, f)
	}
	res := &engine.Result{Status: engine.OK, Steps: steps, History: h, Violations: rules.Check(m.rules, h)}
	if len(res.Violations) > 0 {
		res.Status = engine.Violated
	}
	return res
}

// randomModel builds a tiny app: cache-aside readers and writers in several styles.
func randomModel(r *rand.Rand) *model {
	m := &model{objects: []string{"x", "y"}[:1+r.IntN(2)], seed: map[string]string{}, expiry: r.IntN(4) / 3,
		rules: []scenario.Rule{{Name: scenario.Converges}, {Name: scenario.ReadYourWrites}, {Name: scenario.MonotonicReads}, {Name: scenario.ValidValues}}}
	if r.IntN(2) == 0 {
		m.seed["x"] = "old"
	}
	n := 2 + r.IntN(2)
	for i := 0; i < n; i++ {
		o := m.objects[r.IntN(len(m.objects))]
		l := mlane{id: fmt.Sprintf("r%d", i), client: fmt.Sprint("c", r.IntN(2))}
		if r.IntN(2) == 0 {
			l.ops, l.reads = []mop{{"get", o, ""}, {"sel", o, ""}, {"set", o, ""}}, o
		} else {
			v := fmt.Sprintf("v%d", i)
			l.write = &rules.Write{Request: l.id, Client: l.client, Object: o, Value: &v}
			up, del, set := mop{"upd", o, v}, mop{"del", o, ""}, mop{"set", o, v}
			l.ops = [][]mop{{up, del}, {del, up}, {up, set}, {set, up}, {del, up, del}}[r.IntN(5)]
		}
		m.lanes = append(m.lanes, l)
	}
	return m
}
