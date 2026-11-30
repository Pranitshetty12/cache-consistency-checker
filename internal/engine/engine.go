// Package engine runs one scenario under a schedule chosen event by event.
package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/appproc"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/proxy"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/store"
)

// Event kinds.
const (
	Start      = "start"       // a request is sent to the app
	OpRun      = "op"          // an operation runs and its reply is delivered
	Late       = "late"        // an operation runs but its reply is held
	ReplyNow   = "reply"       // a held reply is delivered
	DropBefore = "drop_before" // the connection breaks before the operation runs
	DropAfter  = "drop_after"  // the connection breaks after it ran, so the reply is lost
	Expire     = "expire"      // a key with a lifetime expires
	Crash      = "crash"       // the app is killed and started again
)

// Foot says what an event touches, for deciding whether two events can be swapped.
type Foot struct {
	Reads  []string `json:"reads,omitempty"`
	Writes []string `json:"writes,omitempty"`
	Start  bool     `json:"start,omitempty"`
	End    bool     `json:"end,omitempty"`    // a request finished during this event
	Ver    bool     `json:"ver,omitempty"`    // a committed value changed during this event
	Global bool     `json:"global,omitempty"` // never swapped with anything
}

// Event is one scheduling choice.
type Event struct {
	Kind string `json:"kind"`
	Lane string `json:"lane,omitempty"` // request id
	N    int    `json:"n,omitempty"`    // which operation of the request, from 1
	Text string `json:"text,omitempty"` // the operation, or the key that expires
	Foot Foot   `json:"foot"`
}

// Key identifies the choice without the operation's text.
func (e Event) Key() string {
	switch e.Kind {
	case Crash:
		return Crash
	case Expire:
		return Expire + " " + e.Text
	}
	return fmt.Sprintf("%s %s#%d", e.Kind, e.Lane, e.N)
}

// ID identifies the choice and the exact operation.
func (e Event) ID() string {
	if e.Kind == Crash || e.Kind == Expire || e.Text == "" {
		return e.Key()
	}
	return e.Key() + " " + e.Text
}

// Fault reports whether the event is an injected fault.
func (e Event) Fault() bool {
	switch e.Kind {
	case Late, DropBefore, DropAfter, Expire, Crash:
		return true
	}
	return false
}

// Dependent reports whether swapping two adjacent events could change the outcome.
// It must err on the side of true.
func Dependent(a, b Event) bool {
	if a.Lane != "" && a.Lane == b.Lane || a.Foot.Global || b.Foot.Global || a.Fault() && b.Fault() {
		return true
	}
	f, g := a.Foot, b.Foot
	if a.Fault() && g.End || b.Fault() && f.End {
		return true // the run ends with the last request, so ending one can rule out a fault
	}
	if f.Start && g.End || f.End && g.Start || (f.Start || f.End) && g.Ver || (g.Start || g.End) && f.Ver {
		return true
	}
	return overlap(f.Writes, g.Writes) || overlap(f.Writes, g.Reads) || overlap(f.Reads, g.Writes)
}

func overlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y || x == "pg:*" && strings.HasPrefix(y, "pg:") || y == "pg:*" && strings.HasPrefix(x, "pg:") {
				return true
			}
		}
	}
	return false
}

// Status is the outcome of one run.
type Status string

// Run outcomes.
const (
	OK            Status = "ok"
	Violated      Status = "violation"
	Error         Status = "error"
	NotControlled Status = "not_controlled"
	Unsupported   Status = "unsupported"
	Diverged      Status = "diverged"
)

// Step is one executed event and what followed.
type Step struct {
	N     int                `json:"n"`
	Event Event              `json:"event"`
	Reply string             `json:"reply,omitempty"`
	Note  string             `json:"note,omitempty"`
	Ended []string           `json:"ended,omitempty"`
	Cache map[string]string  `json:"cache"`
	DB    map[string]*string `json:"db"`
}

// Result is one run.
type Result struct {
	Status     Status            `json:"status"`
	Detail     string            `json:"detail,omitempty"`
	Steps      []Step            `json:"steps"`
	History    rules.History     `json:"history"`
	Violations []rules.Violation `json:"violations,omitempty"`
	Notes      []string          `json:"notes,omitempty"`
}

// Chooser picks one of the enabled events. prev is the event that just ran, nil at the start.
// An error stops the run; ErrDiverged marks a replay that no longer matches.
type Chooser func(enabled []Event, prev *Step) (int, error)

// ErrDiverged means a replay could not follow its trace.
var ErrDiverged = errors.New("diverged")

// Config says where the servers are and how to run the app.
type Config struct {
	PGURL     string
	RedisAddr string
	App       []string // program and arguments, never from a scenario file
	Env       []string // extra environment for the app
	MemoryMB  int
	// Reuse keeps the app process between runs. Only right for apps with no memory of their own.
	Reuse bool
	// Tail is how long to watch for unexpected operations after a run.
	Tail time.Duration
}

// Engine owns the private stores, the proxies and the app.
type Engine struct {
	cfg    Config
	scn    *scenario.Scenario
	st     *store.Store
	rp     *proxy.RedisProxy
	pp     *proxy.PGProxy
	app    *appproc.Proc
	addr   string
	tr     *http.Transport
	stray  atomic.Pointer[string]
	global bool // every event is ordered against every other
	dirty  bool // the app must be restarted before the next run
	// Runs counts runs, Restarts counts app starts.
	Runs, Restarts int
}

// New prepares everything a scenario needs.
func New(ctx context.Context, cfg Config, scn *scenario.Scenario) (*Engine, error) {
	if cfg.MemoryMB == 0 {
		cfg.MemoryMB = 512
	}
	st, err := store.Open(ctx, cfg.PGURL, cfg.RedisAddr)
	if err != nil {
		return nil, err
	}
	e := &Engine{cfg: cfg, scn: scn, st: st, dirty: true}
	if err := st.Prepare(ctx, scn); err != nil {
		e.Close()
		return nil, err
	}
	if e.rp, err = proxy.NewRedis("127.0.0.1:0", st.RedisAddr, st.RedisDB); err != nil {
		e.Close()
		return nil, err
	}
	if e.pp, err = proxy.NewPG("127.0.0.1:0", st.PGAddr, st.DBName); err != nil {
		e.Close()
		return nil, err
	}
	e.global = scn.Shared() || st.Opaque()
	for _, r := range scn.Rules {
		// Staleness counts events, so every swap can matter.
		e.global = e.global || r.Name == scenario.BoundedStaleness
	}
	return e, nil
}

// Close stops the app and removes the private stores.
func (e *Engine) Close() {
	e.stopApp()
	if e.rp != nil && e.rp.Running() {
		e.rp.Close()
	}
	if e.pp != nil && e.pp.Running() {
		e.pp.Close()
	}
	e.st.Close(context.Background())
}

// Prunable reports whether equivalent schedules may be skipped for this scenario.
func (e *Engine) Prunable() bool { return !e.global }

// Scenario returns the active scenario.
func (e *Engine) Scenario() *scenario.Scenario { return e.scn }

// SetScenario switches to a variant with fewer requests but the same schema and objects.
func (e *Engine) SetScenario(s *scenario.Scenario) { e.scn = s }

// SetReuse changes whether the app survives between runs.
func (e *Engine) SetReuse(on bool) { e.cfg.Reuse = on }

// SetTail changes how long to watch for stray operations.
func (e *Engine) SetTail(d time.Duration) { e.cfg.Tail = d }

// Store exposes the private stores.
func (e *Engine) Store() *store.Store { return e.st }

func (e *Engine) stopApp() {
	if e.app != nil {
		e.app.Kill()
		e.app = nil
	}
	if e.tr != nil {
		e.tr.CloseIdleConnections()
		e.tr = nil
	}
	if e.rp != nil && e.rp.Running() {
		e.rp.CloseConns()
	}
	if e.pp != nil && e.pp.Running() {
		e.pp.CloseConns()
	}
}

// bootGate lets the app's start-up traffic through but remembers refusals.
type bootGate struct {
	proxy.PassThrough
	mu  sync.Mutex
	rej string
	err error
}

func (b *bootGate) Rejected(kind, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rej = kind + ": " + msg
}

func (b *bootGate) Failed(_ string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.err = err
}

type runError struct {
	status Status
	msg    string
}

func (r *runError) Error() string { return r.msg }

func fail(st Status, format string, a ...any) error { return &runError{st, fmt.Sprintf(format, a...)} }

// startApp starts the app with only its addresses set.
func (e *Engine) startApp() error {
	e.stray.Store(nil)
	addr, err := appproc.FreeAddr()
	if err != nil {
		return err
	}
	g := &bootGate{}
	e.rp.SetGate(g)
	e.pp.SetGate(g)
	_, port, _ := net.SplitHostPort(addr)
	env := append([]string{
		"LISTEN_ADDR=" + addr, "PORT=" + port,
		"REDIS_ADDR=" + e.rp.Addr(), "REDIS_URL=redis://" + e.rp.Addr() + "/0",
		"DATABASE_URL=" + e.st.AppURL(e.pp.Addr()),
	}, e.cfg.Env...)
	app, err := appproc.Start(e.cfg.App, env, e.cfg.MemoryMB)
	if err != nil {
		return err
	}
	e.app, e.addr, e.tr = app, addr, &http.Transport{MaxIdleConnsPerHost: 16}
	e.Restarts++
	err = app.WaitReady(addr, 15*time.Second)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.rej != "":
		return fail(Unsupported, "the app used unsupported traffic while starting: %s", g.rej)
	case g.err != nil:
		return fail(Error, "while the app was starting: %v", g.err)
	case err != nil:
		return fail(Error, "%s", e.redact(err.Error()))
	}
	return nil
}

func (e *Engine) redact(s string) string { return strings.ReplaceAll(s, e.st.Secret(), "[redacted]") }

// ready restores the seed data and makes sure a suitable app is running.
func (e *Engine) ready(ctx context.Context) error {
	fresh := e.app == nil || e.dirty || !e.cfg.Reuse
	if fresh {
		e.stopApp()
		if err := e.st.WaitGone(ctx, 0); err != nil {
			return err
		}
	}
	if err := e.st.Reset(ctx); err != nil {
		return err
	}
	e.resetExpirable()
	if fresh {
		if err := e.st.ResetScripts(ctx); err != nil {
			return err
		}
		if err := e.startApp(); err != nil {
			e.dirty = true
			return err
		}
	}
	e.dirty = false
	return nil
}

func (e *Engine) resetExpirable() {
	var keys []string
	for _, kv := range e.scn.CacheSeed {
		if kv.Expires {
			keys = append(keys, kv.Key)
		}
	}
	e.rp.ResetExpirable(keys)
}

func statusOf(err error) (Status, string) {
	var re *runError
	if errors.As(err, &re) {
		return re.status, re.msg
	}
	if errors.Is(err, ErrDiverged) {
		return Diverged, err.Error()
	}
	return Error, err.Error()
}

// ProxyAddrs returns the Postgres and Redis proxy addresses.
func (e *Engine) ProxyAddrs() (pg, rd string) { return e.pp.Addr(), e.rp.Addr() }

// CloseProxies stops both proxies at once. Tests use it to simulate a proxy crash.
func (e *Engine) CloseProxies() {
	e.pp.Close()
	e.rp.Close()
}
