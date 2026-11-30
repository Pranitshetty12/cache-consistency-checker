// Package proxy contains the Redis and Postgres proxies that sit between the app under test
// and the real servers. A proxy turns traffic into operations and asks a Gate before running
// each one. Traffic outside the supported subset is refused with an error, never forwarded.
package proxy

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Action tells a proxy what to do at a gate.
type Action int

// Gate decisions.
const (
	Forward Action = iota
	Drop           // close the connection instead of continuing
)

// Operation kinds.
const (
	Redis    = "redis"
	Postgres = "pg"
)

// Op is one operation the scheduler may reorder.
type Op struct {
	Kind   string
	Conn   int64  // connection id, unique per proxy process
	Verb   string // GET, SELECT, COMMIT...
	Text   string // full operation as text, used to check that a replay is the same
	Reads  []string
	Writes []string
	// Commit means committed Postgres state may change when this runs.
	Commit bool
	// RedisWrite means Redis state may change when this runs.
	RedisWrite bool
	InTx       bool // the Postgres connection was inside a transaction before this
	PID        int  // Postgres backend
	Snapshot   bool // the transaction is above READ COMMITTED
	Nondet     string
	// Probe may be set by the gate on a commit: it runs inside the transaction just before the
	// commit and its single row is stored in Probed, by column position.
	Probe  string
	Probed []*string
	// Gone is closed if the client disconnects while the operation is waiting.
	Gone <-chan struct{}
}

// Reply summarizes a server reply.
type Reply struct {
	Text string // readable and free of server-chosen ids, used to check replays
	Err  bool
	InTx bool
}

// Gate is implemented by the scheduler.
type Gate interface {
	// Before blocks until op may run.
	Before(op *Op) Action
	// After reports the reply and blocks until it may be delivered to the app.
	After(op *Op, r Reply) Action
	// Rejected reports refused traffic.
	Rejected(kind, msg string)
	// Failed reports that the proxy itself could not do its job.
	Failed(kind string, err error)
}

// PassThrough is a Gate that lets everything run.
type PassThrough struct{}

// Before implements Gate.
func (PassThrough) Before(*Op) Action { return Forward }

// After implements Gate.
func (PassThrough) After(*Op, Reply) Action { return Forward }

// Rejected implements Gate.
func (PassThrough) Rejected(string, string) {}

// Failed implements Gate.
func (PassThrough) Failed(string, error) {}

var connIDs atomic.Int64

// base holds what both proxies share.
type base struct {
	kind    string
	ln      net.Listener
	gate    atomic.Pointer[Gate]
	mu      sync.Mutex
	conns   map[*pair]struct{}
	closed  bool
	opening atomic.Int64 // connections that are not ready for commands yet
	last    atomic.Int64 // time of the last unscheduled traffic
}

type pair struct {
	id             int64
	client, server net.Conn
	once           sync.Once
	opened         sync.Once
	gone           chan struct{} // closed when the client is gone
	done           chan struct{} // closed when the handler has returned
}

// ready ends the opening phase once.
func (p *pair) ready(b *base) {
	p.opened.Do(func() { b.touch(); b.opening.Add(-1) })
}

func (p *pair) close() {
	p.once.Do(func() { close(p.gone) })
	p.client.Close()
	if p.server != nil {
		p.server.Close()
	}
}

func (b *base) start(kind, listen string, handle func(*pair)) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("proxy must listen on a loopback address, got %q", listen)
	}
	b.kind, b.conns = kind, map[*pair]struct{}{}
	b.SetGate(PassThrough{})
	if b.ln, err = net.Listen("tcp", listen); err != nil {
		return err
	}
	go func() {
		for {
			c, err := b.ln.Accept()
			if err != nil {
				return
			}
			p := &pair{id: connIDs.Add(1), client: c, gone: make(chan struct{}), done: make(chan struct{})}
			b.mu.Lock()
			if b.closed || len(b.conns) >= 256 {
				b.mu.Unlock()
				c.Close()
				continue
			}
			b.conns[p] = struct{}{}
			b.mu.Unlock()
			b.opening.Add(1)
			b.touch()
			go func() {
				defer p.ready(b)
				defer func() {
					if r := recover(); r != nil {
						b.Gate().Failed(kind, fmt.Errorf("proxy panic: %v", r))
					}
					p.close()
					b.mu.Lock()
					delete(b.conns, p)
					b.mu.Unlock()
					close(p.done)
				}()
				handle(p)
			}()
		}
	}()
	return nil
}

// touch notes unscheduled traffic, such as a handshake or a prepare.
func (b *base) touch() { b.last.Store(time.Now().UnixNano()) }

// Busy reports whether a connection is being opened or unscheduled traffic was seen recently.
func (b *base) Busy(within time.Duration) bool {
	return b.opening.Load() > 0 || time.Now().UnixNano()-b.last.Load() < int64(within)
}

// Running reports whether the proxy was started.
func (b *base) Running() bool { return b.ln != nil }

// Addr is the listening address.
func (b *base) Addr() string { return b.ln.Addr().String() }

// SetGate swaps the gate used for later operations.
func (b *base) SetGate(g Gate) { b.gate.Store(&g) }

// Gate returns the current gate.
func (b *base) Gate() Gate { return *b.gate.Load() }

// CloseConns drops every connection and waits for its handler to finish.
func (b *base) CloseConns() {
	b.mu.Lock()
	var open []*pair
	for p := range b.conns {
		p.close()
		open = append(open, p)
	}
	b.mu.Unlock()
	for _, p := range open {
		<-p.done
	}
}

// Close stops the proxy.
func (b *base) Close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.ln.Close()
	b.CloseConns()
}

func (b *base) dial(p *pair, addr string) bool {
	s, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		b.Gate().Failed(b.kind, fmt.Errorf("cannot reach the %s server: %w", b.kind, err))
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || isClosed(p.gone) {
		s.Close()
		return false
	}
	p.server = s
	return true
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// serverLost reports a broken server connection unless we or the client closed it.
func (b *base) serverLost(p *pair, err error) {
	if isClosed(p.gone) || errors.Is(err, net.ErrClosed) {
		return
	}
	b.Gate().Failed(b.kind, fmt.Errorf("%s server connection: %w", b.kind, err))
}

// run executes fn between the gate's Before and After. It returns false if the connection
// must be closed.
func (b *base) run(p *pair, op *Op, fn func() (Reply, error)) bool {
	op.Kind, op.Conn, op.Gone = b.kind, p.id, p.gone
	g := b.Gate()
	if g.Before(op) == Drop {
		return false
	}
	r, err := fn()
	if err != nil {
		b.serverLost(p, err)
		g.After(op, Reply{Text: "connection lost", Err: true})
		return false
	}
	return g.After(op, r) == Forward
}
