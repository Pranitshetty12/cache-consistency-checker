package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/proxy"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/store"
)

type laneState int

const (
	notStarted laneState = iota
	running              // app code is executing
	pending              // an operation waits at a proxy
	executing            // the operation is at the server
	dbBlocked            // the operation waits for a lock inside Postgres
	held                 // the reply waits at a proxy
	appBlocked           // silent: waiting inside the app
	done
)

// settleWindow is how long to watch for a request waking another one inside the app.
const settleWindow = 40 * time.Millisecond

type msgKind int

const (
	mArrive msgKind = iota
	mReply
	mResponse
	mGone
	mRejected
	mFailed
)

type msg struct {
	kind    msgKind
	epoch   int
	op      *proxy.Op
	reply   proxy.Reply
	release chan proxy.Action
	lane    *lane
	status  int
	body    string
	err     error
}

type lane struct {
	req      *scenario.Request
	state    laneState
	n        int // operations seen
	op       *proxy.Op
	release  chan proxy.Action // of the pending operation or the held reply
	start    int
	crashed  bool
	dropNext bool // close the connection when the reply arrives
}

// run is the state of one scheduled run.
type run struct {
	e       *Engine
	ctx     context.Context
	in      chan msg
	stop    chan struct{}
	epoch   int
	lanes   []*lane
	byID    map[string]*lane
	pinned  map[int64]*lane // connections inside a transaction
	pids    map[int]*lane   // backends by the lane that used them last
	unknown []msg           // arrivals not yet tied to a lane
	budget  scenario.Faults
	steps   []Step
	cur     *Step
	cache   map[string]string
	db      map[string]*string
	hist    rules.History
	notes   map[string]bool
	fatal   error
}

// gate connects the proxies to a run. Each app process gets its own epoch, so that messages
// from a killed process are ignored.
type gate struct {
	r     *run
	epoch int
}

func (g *gate) send(m msg) bool {
	m.epoch = g.epoch
	select {
	case <-g.r.stop:
		return false
	default:
	}
	select {
	case g.r.in <- m:
		return true
	case <-g.r.stop:
		return false
	}
}

func (g *gate) wait(op *proxy.Op, ch chan proxy.Action) proxy.Action {
	select {
	case a := <-ch:
		return a
	case <-op.Gone:
		g.send(msg{kind: mGone, op: op})
		return proxy.Drop
	case <-g.r.stop:
		return proxy.Drop
	}
}

func (g *gate) Before(op *proxy.Op) proxy.Action {
	ch := make(chan proxy.Action, 1)
	if !g.send(msg{kind: mArrive, op: op, release: ch}) {
		text := op.Text
		g.r.e.stray.Store(&text) // an operation after the run ended
		return proxy.Drop
	}
	return g.wait(op, ch)
}

func (g *gate) After(op *proxy.Op, rep proxy.Reply) proxy.Action {
	ch := make(chan proxy.Action, 1)
	if !g.send(msg{kind: mReply, op: op, reply: rep, release: ch}) {
		return proxy.Drop
	}
	return g.wait(op, ch)
}

func (g *gate) Rejected(kind, m string) {
	g.send(msg{kind: mRejected, err: fmt.Errorf("%s: %s", kind, m)})
}

func (g *gate) Failed(_ string, err error) { g.send(msg{kind: mFailed, err: err}) }

// Run executes the scenario once. choose picks every event.
func (e *Engine) Run(ctx context.Context, choose Chooser) *Result {
	e.Runs++
	ctx, cancel := context.WithTimeout(ctx, time.Duration(e.scn.Limits.RunMS)*time.Millisecond)
	defer cancel()
	if s := e.stray.Load(); s != nil && !e.dirty {
		e.dirty = true
		e.stray.Store(nil)
		return &Result{Status: NotControlled, Detail: "the app ran an operation after a run had ended: " + *s}
	}
	if err := e.ready(ctx); err != nil {
		st, d := statusOf(err)
		return &Result{Status: st, Detail: d}
	}
	r := &run{e: e, ctx: ctx, in: make(chan msg, 512), stop: make(chan struct{}), byID: map[string]*lane{},
		pinned: map[int64]*lane{}, pids: map[int]*lane{}, budget: e.scn.Faults, notes: map[string]bool{}}
	for i := range e.scn.Requests {
		l := &lane{req: &e.scn.Requests[i]}
		r.lanes = append(r.lanes, l)
		r.byID[l.req.ID] = l
	}
	err := r.loop(choose)
	if err != nil {
		e.dirty = true
	}
	close(r.stop)
	res := &Result{Status: OK, Steps: r.steps, History: r.hist}
	for n := range r.notes {
		res.Notes = append(res.Notes, n)
	}
	slices.Sort(res.Notes)
	if err != nil {
		res.Status, res.Detail = statusOf(err)
		res.Detail = e.redact(res.Detail)
		if res.Status == Error && e.app != nil {
			if out := strings.TrimSpace(e.app.Output()); out != "" {
				res.Detail += "\napp output: " + last(e.redact(out), 2000)
			}
		}
		return res
	}
	if res.Violations = rules.Check(e.scn.Rules, r.hist); len(res.Violations) > 0 {
		res.Status = Violated
	}
	return res
}

func last(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (r *run) loop(choose Chooser) error {
	var err error
	if r.cache, err = r.e.st.Cache(r.ctx); err != nil {
		return err
	}
	if r.db, err = r.e.st.DB(r.ctx); err != nil {
		return err
	}
	r.hist.Versions = map[string][]rules.Version{}
	for o, v := range r.db {
		r.hist.Versions[o] = []rules.Version{{Value: v}}
	}
	r.attach()
	for {
		if err := r.drain(); err != nil {
			return err
		}
		if !r.waiting() {
			break
		}
		ev, lanes := r.enabled()
		if onlyFaults(ev) {
			// Every unfinished request waits for another one. Faults must not hide a hang.
			if err := r.waitForWake(); err != nil {
				return err
			}
			continue
		}
		if len(r.steps) >= r.e.scn.Limits.MaxSteps {
			return fail(Error, "the run reached the limit of %d events", r.e.scn.Limits.MaxSteps)
		}
		var prev *Step
		if n := len(r.steps); n > 0 {
			prev = &r.steps[n-1]
		}
		i, err := choose(ev, prev)
		if err != nil {
			return err
		}
		if err := r.do(ev[i], lanes[i]); err != nil {
			return err
		}
	}
	if r.e.cfg.Tail > 0 {
		if m, ok := r.recv(r.e.cfg.Tail); ok {
			if err := r.handle(m, nil); err != nil {
				return err
			}
		}
	}
	return r.finish()
}

func onlyFaults(ev []Event) bool {
	for _, e := range ev {
		if !e.Fault() {
			return false
		}
	}
	return true
}

// waiting reports whether any request is unfinished.
func (r *run) waiting() bool {
	for _, l := range r.lanes {
		if l.state != done {
			return true
		}
	}
	return false
}

func (r *run) attach() {
	g := &gate{r, r.epoch}
	r.e.rp.SetGate(g)
	r.e.pp.SetGate(g)
}

// enabled lists the possible events in a fixed order.
func (r *run) enabled() ([]Event, []*lane) {
	var ev []Event
	var ls []*lane
	add := func(e Event, l *lane) {
		e.Foot.Global = e.Foot.Global || r.e.global
		ev, ls = append(ev, e), append(ls, l)
	}
	inFlight := false
	for _, l := range r.lanes {
		switch l.state {
		case notStarted:
			ready := true
			for _, a := range l.req.After {
				ready = ready && r.byID[a].state == done
			}
			if ready {
				add(Event{Kind: Start, Lane: l.req.ID, Text: l.req.Method + " " + l.req.Path, Foot: Foot{Start: true}}, l)
			}
		case pending:
			add(Event{Kind: OpRun, Lane: l.req.ID, N: l.n, Text: l.op.Text, Foot: footOf(l.op)}, l)
		case held:
			add(Event{Kind: ReplyNow, Lane: l.req.ID, N: l.n, Text: l.op.Text}, l)
		}
		inFlight = inFlight || l.state != notStarted && l.state != done
	}
	for _, l := range r.lanes {
		if l.state != pending {
			continue
		}
		if r.budget.LateReply > 0 {
			add(Event{Kind: Late, Lane: l.req.ID, N: l.n, Text: l.op.Text, Foot: footOf(l.op)}, l)
		}
		if r.budget.Drop > 0 {
			add(Event{Kind: DropBefore, Lane: l.req.ID, N: l.n, Text: l.op.Text, Foot: Foot{Global: true}}, l)
			add(Event{Kind: DropAfter, Lane: l.req.ID, N: l.n, Text: l.op.Text, Foot: Foot{Global: true}}, l)
		}
	}
	if r.budget.Expiry > 0 {
		for _, k := range r.e.rp.Expirable() {
			add(Event{Kind: Expire, Text: k, Foot: Foot{Writes: []string{"redis:" + k}}}, nil)
		}
	}
	if r.budget.Crash > 0 && inFlight {
		add(Event{Kind: Crash, Foot: Foot{Global: true}}, nil)
	}
	return ev, ls
}

func footOf(op *proxy.Op) Foot {
	var f Foot
	for _, k := range op.Reads {
		f.Reads = append(f.Reads, op.Kind+":"+k)
	}
	for _, k := range op.Writes {
		f.Writes = append(f.Writes, op.Kind+":"+k)
	}
	return f
}

func (r *run) do(ev Event, l *lane) error {
	r.cur = &Step{N: len(r.steps) + 1, Event: ev}
	err := r.perform(ev, l)
	r.cur.Cache, r.cur.DB = r.cache, r.db
	r.steps = append(r.steps, *r.cur)
	r.cur = nil
	return err
}

func (r *run) perform(ev Event, l *lane) error {
	switch ev.Kind {
	case Start:
		l.state, l.start = running, r.cur.N
		go r.request(l, r.epoch, r.e.addr, r.e.tr)
		return r.settle(l)
	case OpRun, Late, DropAfter:
		if ev.Kind == Late {
			r.budget.LateReply--
		}
		if ev.Kind == DropAfter {
			r.budget.Drop--
			l.dropNext = true
		}
		if err := r.prepareCommit(l); err != nil {
			return err
		}
		l.state = executing
		l.release <- proxy.Forward
		if err := r.await(l); err != nil {
			return err
		}
		if err := r.recheckBlocked(); err != nil {
			return err
		}
		if l.state == dbBlocked {
			r.cur.Note = "waiting for a lock in Postgres"
			return nil
		}
		if ev.Kind == Late {
			r.cur.Note = "reply held"
			return nil
		}
		return r.deliver(l)
	case ReplyNow:
		return r.deliver(l)
	case DropBefore:
		r.budget.Drop--
		op := l.op
		l.state = running
		l.release <- proxy.Drop
		return r.afterDrop(l, op)
	case Expire:
		r.budget.Expiry--
		r.e.rp.Forget(ev.Text)
		if err := r.e.st.Delete(r.ctx, ev.Text); err != nil {
			return err
		}
		return r.refresh(true, false)
	case Crash:
		r.budget.Crash--
		return r.crash()
	}
	return fail(Error, "unknown event %q", ev.Kind)
}

// prepareCommit handles the one case where a single commit can let another statement commit
// in the same instant: the value being committed is read inside the transaction first.
func (r *run) prepareCommit(l *lane) error {
	if !l.op.Commit {
		return nil
	}
	auto := 0
	for _, o := range r.lanes {
		if o.state == dbBlocked && o.op.Commit {
			auto++
		}
	}
	if auto > 1 {
		return fail(NotControlled, "one commit would release %d statements that commit on their own, and their order cannot be observed", auto)
	}
	if auto == 1 && l.op.Snapshot {
		return fail(NotControlled, "a commit above READ COMMITTED would release a statement that commits on its own, and their order cannot be observed")
	}
	if auto == 1 && l.op.InTx {
		l.op.Probe = store.SnapshotSQL(r.e.scn)
	}
	return nil
}

// await waits for the reply to l's operation, or finds that it waits for a lock.
func (r *run) await(l *lane) error {
	for l.state == executing {
		m, ok := r.recv(3 * time.Millisecond)
		if ok {
			if err := r.handle(m, l); err != nil {
				return err
			}
			continue
		}
		if l.op.PID == 0 {
			continue
		}
		by, err := r.e.st.BlockedBy(r.ctx, l.op.PID)
		if err != nil {
			return err
		}
		for _, pid := range by {
			if o := r.pids[int(pid)]; o != nil && o != l && l.state == executing {
				l.state = dbBlocked
			}
		}
	}
	return nil
}

// recheckBlocked sees whether the last event released statements that waited for a lock.
func (r *run) recheckBlocked() error {
	for _, l := range r.lanes {
		if l.state != dbBlocked {
			continue
		}
		l.state = executing
		if err := r.await(l); err != nil {
			return err
		}
		if l.state == held {
			f := footOf(l.op)
			r.cur.Event.Foot.Reads = append(r.cur.Event.Foot.Reads, f.Reads...)
			r.cur.Event.Foot.Writes = append(r.cur.Event.Foot.Writes, f.Writes...)
		}
	}
	return nil
}

// deliver hands a reply to the app and lets it continue.
func (r *run) deliver(l *lane) error {
	if l.state != held {
		return fail(Error, "internal: no reply to deliver for %s", l.req.ID)
	}
	op := l.op
	l.state = running
	if l.dropNext {
		l.dropNext = false
		l.release <- proxy.Drop
		return r.afterDrop(l, op)
	}
	l.release <- proxy.Forward
	return r.settle(l)
}

func (r *run) afterDrop(l *lane, op *proxy.Op) error {
	delete(r.pinned, op.Conn)
	if op.PID != 0 {
		if err := r.e.st.WaitGone(r.ctx, op.PID); err != nil {
			return err
		}
	}
	if err := r.refresh(true, true); err != nil {
		return err
	}
	if err := r.recheckBlocked(); err != nil {
		return err
	}
	return r.settle(l)
}

// settle waits until the active request shows its next operation, finishes or goes silent.
func (r *run) settle(active *lane) error {
	block := time.Duration(r.e.scn.Limits.BlockMS) * time.Millisecond
	for active.state == running {
		wait := block
		if len(r.unknown) > 0 {
			wait = settleWindow
		}
		m, ok := r.recv(wait)
		if ok {
			if err := r.handle(m, active); err != nil {
				return err
			}
			continue
		}
		if len(r.unknown) > 0 {
			break
		}
		// Opening a connection can be slow. That is not silence.
		if r.e.rp.Busy(block) || r.e.pp.Busy(block) {
			continue
		}
		active.state = appBlocked
		r.cur.Note = "waiting inside the app"
	}
	if r.hasAppBlocked() || len(r.unknown) > 0 {
		for {
			m, ok := r.recv(settleWindow)
			if !ok {
				break
			}
			if err := r.handle(m, active); err != nil {
				return err
			}
		}
	}
	return r.attribute()
}

func (r *run) hasAppBlocked() bool {
	for _, l := range r.lanes {
		if l.state == appBlocked {
			return true
		}
	}
	return false
}

// attribute ties arrivals to requests. It refuses to guess.
func (r *run) attribute() error {
	var rest []msg
	for _, m := range r.unknown {
		if l := r.pinned[m.op.Conn]; l != nil && (l.state == running || l.state == appBlocked) {
			r.assign(l, m)
			continue
		}
		rest = append(rest, m)
	}
	r.unknown = nil
	if len(rest) == 0 {
		return nil
	}
	var cands []*lane
	for _, l := range r.lanes {
		if l.state == running || l.state == appBlocked {
			cands = append(cands, l)
		}
	}
	if len(rest) == 1 && len(cands) == 1 {
		r.assign(cands[0], rest[0])
		return nil
	}
	return fail(NotControlled, "operation %q arrived and %d requests could have sent it", rest[0].op.Text, len(cands))
}

func (r *run) assign(l *lane, m msg) {
	l.state, l.op, l.release = pending, m.op, m.release
	l.n++
	if m.op.Nondet != "" {
		r.notes["SQL uses "+m.op.Nondet+"(), whose value the checker does not control"] = true
	}
	if m.op.PID != 0 {
		r.pids[m.op.PID] = l
	}
}

func (r *run) recv(d time.Duration) (msg, bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case m := <-r.in:
			if m.epoch == r.epoch {
				return m, true
			}
		case <-t.C:
			return msg{}, false
		case <-r.ctx.Done():
			return msg{kind: mFailed, err: fail(Error, "the run took longer than %d ms", r.e.scn.Limits.RunMS)}, true
		}
	}
}

// drain handles messages that arrived without being expected.
func (r *run) drain() error {
	for {
		select {
		case m := <-r.in:
			if m.epoch != r.epoch {
				continue
			}
			if err := r.handle(m, nil); err != nil {
				return err
			}
		case <-r.e.app.Done():
			return fail(Error, "the app exited on its own: %v", r.e.app.Err())
		default:
			return nil
		}
	}
}

// handle processes one message. active is the request allowed to make progress, if any.
func (r *run) handle(m msg, active *lane) error {
	switch m.kind {
	case mArrive:
		if l := r.pinned[m.op.Conn]; l != nil && l == active && l.state == running {
			r.assign(l, m)
			return nil
		}
		if r.hasAppBlocked() {
			r.unknown = append(r.unknown, m)
			return nil
		}
		if active != nil && active.state == running {
			r.assign(active, m)
			return nil
		}
		return fail(NotControlled, "operation %q arrived although no request was allowed to run (background work, a timer, or parallel work inside one request)", m.op.Text)
	case mReply:
		var l *lane
		for _, x := range r.lanes {
			if x.op == m.op {
				l = x
			}
		}
		if l == nil || l.state != executing && l.state != dbBlocked {
			return fail(Error, "internal: reply for an operation that was not running: %q", m.op.Text)
		}
		l.state, l.release = held, m.release
		if r.cur != nil && r.cur.Event.Lane == l.req.ID {
			r.cur.Reply = r.e.redact(m.reply.Text)
		}
		if m.reply.InTx {
			r.pinned[m.op.Conn] = l
		} else {
			delete(r.pinned, m.op.Conn)
		}
		if len(m.op.Probed) > 0 && !m.reply.Err {
			vals := map[string]*string{}
			for i, o := range r.e.scn.Objects {
				if i < len(m.op.Probed) {
					vals[o.Name] = m.op.Probed[i]
				}
			}
			r.version(vals)
		}
		return r.refresh(m.op.RedisWrite, m.op.Commit)
	case mResponse:
		l := m.lane
		if l.state == done {
			return nil
		}
		if l.state != running && l.state != appBlocked {
			return fail(NotControlled, "request %s ended while one of its operations was paused, so the app uses a timer or leaves work behind", l.req.ID)
		}
		return r.complete(l, m)
	case mGone:
		for _, l := range r.lanes {
			if l.op == m.op && (l.state == pending || l.state == held || l.state == executing || l.state == dbBlocked) {
				return fail(NotControlled, "the app gave up on %q while it was paused, so the app uses a timer", m.op.Text)
			}
		}
	case mRejected:
		return fail(Unsupported, "%v", m.err)
	case mFailed:
		return m.err
	}
	return nil
}

func (r *run) complete(l *lane, m msg) error {
	l.state = done
	step := len(r.steps)
	if r.cur != nil {
		step = r.cur.N
		r.cur.Ended = append(r.cur.Ended, l.req.ID)
		r.cur.Event.Foot.End = true
	}
	if m.err != nil {
		select {
		case <-r.e.app.Done():
			return fail(Error, "the app exited on its own: %v", r.e.app.Err())
		case <-time.After(300 * time.Millisecond):
		}
		r.notes[fmt.Sprintf("request %s got no response", l.req.ID)] = true
	}
	good := m.err == nil && m.status >= 200 && m.status < 300
	if rd := l.req.Read; rd != nil && (good || m.err == nil && m.status == http.StatusNotFound) {
		o := rules.Read{Request: l.req.ID, Client: l.req.Client, Object: rd.Object, Start: l.start, End: step}
		if good {
			if rd.Field == "" {
				o.Value = &m.body
			} else {
				o.Value = store.JSONField(m.body, rd.Field)
			}
		}
		r.hist.Reads = append(r.hist.Reads, o)
	}
	if l.req.Read != nil && m.err == nil && !good && m.status != http.StatusNotFound {
		r.notes[fmt.Sprintf("request %s answered %d, so it is not counted as a read", l.req.ID, m.status)] = true
	}
	if w := l.req.Write; w != nil {
		r.hist.Writes = append(r.hist.Writes, rules.Write{Request: l.req.ID, Client: l.req.Client, Object: w.Object, Value: w.Value, Start: l.start, End: step, Acked: good})
	}
	return nil
}

func (r *run) request(l *lane, epoch int, addr string, tr *http.Transport) {
	m := msg{kind: mResponse, lane: l, epoch: epoch}
	m.status, m.body, m.err = send(r.ctx, tr, addr, l.req)
	select {
	case r.in <- m:
	case <-r.stop:
	}
}

func send(ctx context.Context, tr *http.Transport, addr string, q *scenario.Request) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, q.Method, "http://"+addr+q.Path, strings.NewReader(q.Body))
	if err != nil {
		return 0, "", err
	}
	if q.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Request-Id", q.ID)
	resp, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, string(b), err
}

// refresh re-reads Redis and Postgres after something may have changed them.
func (r *run) refresh(cache, db bool) error {
	var err error
	if cache {
		if r.cache, err = r.e.st.Cache(r.ctx); err != nil {
			return err
		}
	}
	if db {
		vals, err := r.e.st.DB(r.ctx)
		if err != nil {
			return err
		}
		r.version(vals)
	}
	return nil
}

// version records new committed values.
func (r *run) version(vals map[string]*string) {
	step := len(r.steps)
	if r.cur != nil {
		step = r.cur.N
	}
	next := map[string]*string{}
	for k, v := range r.db {
		next[k] = v
	}
	for o, v := range vals {
		next[o] = v
		vs := r.hist.Versions[o]
		old := vs[len(vs)-1].Value
		if (old == nil) == (v == nil) && (v == nil || *old == *v) {
			continue
		}
		r.hist.Versions[o] = append(vs, rules.Version{Value: v, Step: step})
		if r.cur != nil {
			r.cur.Event.Foot.Ver = true
		}
	}
	r.db = next
}

// crash kills the app, waits for its transactions to end, and starts it again.
func (r *run) crash() error {
	r.epoch++
	r.e.stopApp()
	if err := r.e.st.WaitGone(r.ctx, 0); err != nil {
		return err
	}
	for _, l := range r.lanes {
		if l.state != notStarted && l.state != done {
			l.state, l.crashed = done, true
			r.cur.Ended = append(r.cur.Ended, l.req.ID)
			if w := l.req.Write; w != nil {
				r.hist.Writes = append(r.hist.Writes, rules.Write{Request: l.req.ID, Client: l.req.Client, Object: w.Object, Value: w.Value, Start: l.start, End: r.cur.N})
			}
		}
	}
	r.pinned, r.pids, r.unknown = map[int64]*lane{}, map[int]*lane{}, nil
	if err := r.refresh(true, true); err != nil {
		return err
	}
	if err := r.e.startApp(); err != nil {
		return err
	}
	r.attach()
	return r.refresh(true, true)
}

// waitForWake is used when no event is possible but requests are unfinished.
func (r *run) waitForWake() error {
	wait := 2 * time.Duration(r.e.scn.Limits.BlockMS) * time.Millisecond
	for _, l := range r.lanes {
		if l.state == dbBlocked {
			wait = max(wait, 3*time.Second) // Postgres looks for deadlocks after one second
		}
	}
	m, ok := r.recv(wait)
	if !ok {
		var who []string
		for _, l := range r.lanes {
			if l.state != done {
				who = append(who, l.req.ID)
			}
		}
		return fail(Error, "the app hangs: requests %s are unfinished and nothing can run", strings.Join(who, ", "))
	}
	if err := r.handle(m, nil); err != nil {
		return err
	}
	return r.attribute()
}

func (r *run) finish() error {
	if err := r.refresh(true, true); err != nil {
		return err
	}
	for _, o := range r.e.scn.Objects {
		f := rules.Final{Object: o.Name, DB: r.db[o.Name]}
		if raw, ok := r.cache[o.Cache.Key]; ok {
			f.Cached, f.Cache = true, store.Decode(o.Cache, raw)
		}
		r.hist.Finals = append(r.hist.Finals, f)
	}
	return nil
}
