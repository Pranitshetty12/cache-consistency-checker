package proxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/pgwire"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/resp"
)

// recorder is a Gate that records everything and can hold or drop operations.
type recorder struct {
	mu       sync.Mutex
	ops      []*Op
	replies  []Reply
	rejected []string
	failed   []error
	before   func(*Op) Action
	after    func(*Op, Reply) Action
}

func (r *recorder) Before(op *Op) Action {
	r.mu.Lock()
	r.ops = append(r.ops, op)
	f := r.before
	r.mu.Unlock()
	if f != nil {
		return f(op)
	}
	return Forward
}

func (r *recorder) After(op *Op, rep Reply) Action {
	r.mu.Lock()
	r.replies = append(r.replies, rep)
	f := r.after
	r.mu.Unlock()
	if f != nil {
		return f(op, rep)
	}
	return Forward
}

func (r *recorder) Rejected(_, msg string) {
	r.mu.Lock()
	r.rejected = append(r.rejected, msg)
	r.mu.Unlock()
}

func (r *recorder) Failed(_ string, err error) {
	r.mu.Lock()
	r.failed = append(r.failed, err)
	r.mu.Unlock()
}

func (r *recorder) rej() []string  { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.rejected) }
func (r *recorder) fails() []error { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.failed) }
func (r *recorder) list() []*Op    { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.ops) }
func (r *recorder) reps() []Reply  { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.replies) }
func (r *recorder) set(b func(*Op) Action, a func(*Op, Reply) Action) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.before, r.after = b, a
}

func (r *recorder) texts() (out []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, o := range r.ops {
		out = append(out, o.Text)
	}
	return out
}

// fakeRedis answers every command through fn and records what it saw.
func fakeRedis(t *testing.T, fn func(args []string) string) (addr string, seen func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var log []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := resp.NewReader(c)
				for {
					a, _, err := r.ReadCommand()
					if err != nil {
						return
					}
					var s []string
					for _, x := range a {
						s = append(s, string(x))
					}
					mu.Lock()
					log = append(log, strings.Join(s, " "))
					mu.Unlock()
					out := fn(s)
					if out == "" {
						return
					}
					io.WriteString(c, out)
				}
			}()
		}
	}()
	return ln.Addr().String(), func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(log) }
}

func ok(args []string) string { return "+OK\r\n" }

func redisSetup(t *testing.T, fn func([]string) string, db int) (*RedisProxy, *recorder, net.Conn, *resp.Reader, func() []string) {
	t.Helper()
	addr, seen := fakeRedis(t, fn)
	p, err := NewRedis("127.0.0.1:0", addr, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	rec := &recorder{}
	p.SetGate(rec)
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	return p, rec, c, resp.NewReader(c), seen
}

func TestRedisRefusesNonLoopback(t *testing.T) {
	if _, err := NewRedis("0.0.0.0:0", "x", 0); err == nil {
		t.Fatal("listened on all interfaces")
	}
}

func TestRedisSplitAndPipelined(t *testing.T) {
	_, rec, c, r, _ := redisSetup(t, ok, 0)
	all := append(resp.Command("SET", "a", "1"), resp.Command("DEL", "a", "b")...)
	go func() {
		for _, b := range all { // one byte at a time, two commands back to back
			c.Write([]byte{b})
		}
	}()
	for i := 0; i < 2; i++ {
		if v, err := r.ReadValue(); err != nil || v.String() != "OK" {
			t.Fatal(v, err)
		}
	}
	if got := rec.texts(); !slices.Equal(got, []string{"SET a 1", "DEL a b"}) {
		t.Fatal(got)
	}
	if !slices.Equal(rec.list()[1].Writes, []string{"a", "b"}) || !rec.list()[1].RedisWrite {
		t.Fatalf("%+v", rec.list()[1])
	}
}

func TestRedisUnsupportedIsNeverForwarded(t *testing.T) {
	for _, cmd := range [][]string{
		{"FLUSHALL"}, {"KEYS", "*"}, {"SUBSCRIBE", "x"}, {"CONFIG", "GET", "x"}, {"SELECT", "3"}, {"SET", "k", "v", "EX", "0"},
		{"SET", "k", "v", "EX"}, {"SET", "k", "v", "WAT"}, {"GETEX", "k"}, {"TTL", "k"}, {"EVAL", "return 1", "0"}, {"CLIENT", "TRACKING", "ON"},
		{"GET"}, {"HELLO", "3", "AUTH", "a", "b"}, {"BLPOP", "x", "0"}, {"EXPIRE", "k", "0"}, {"PEXPIRE", "k", "-1"}, {"SETEX", "k", "0", "v"}, {"EXPIRE", "k", "x"}, {"EXPIRE", "k", "1", "NX"},
	} {
		_, rec, c, r, seen := redisSetup(t, ok, 0)
		c.Write(resp.Command(cmd...))
		v, err := r.ReadValue()
		if err != nil || !v.IsError() || !strings.Contains(v.String(), "ccc: unsupported") {
			t.Errorf("%v: %v %v", cmd, v, err)
		}
		if len(seen()) != 0 || len(rec.rej()) != 1 {
			t.Errorf("%v: server saw %v, rejected %v", cmd, seen(), rec.rej())
		}
		if _, err := r.ReadValue(); err == nil {
			t.Errorf("%v: connection stayed open", cmd)
		}
	}
}

func TestRedisMalformedInput(t *testing.T) {
	_, rec, c, r, seen := redisSetup(t, ok, 0)
	io.WriteString(c, "*1\r\n$-5\r\n")
	if v, err := r.ReadValue(); err != nil || !v.IsError() {
		t.Fatal(v, err)
	}
	if len(seen()) != 0 || len(rec.rej()) != 1 {
		t.Fatal(seen(), rec.rej())
	}
}

func TestRedisLifetimesBecomeEvents(t *testing.T) {
	p, _, c, r, seen := redisSetup(t, func(a []string) string {
		if a[0] == "EXISTS" {
			return ":1\r\n"
		}
		if a[0] == "SET" && slices.Contains(a, "NX") {
			return "$-1\r\n" // NX did not set
		}
		return "+OK\r\n"
	}, 0)
	for _, step := range []struct {
		cmd  []string
		want []string
	}{
		{[]string{"SET", "a", "1", "EX", "10"}, []string{"a"}},
		{[]string{"SETEX", "b", "10", "1"}, []string{"a", "b"}},
		{[]string{"SET", "n", "1", "NX", "PX", "10"}, []string{"a", "b"}}, // reply was nil
		{[]string{"SET", "a", "2"}, []string{"b"}},
		{[]string{"SET", "b", "2", "KEEPTTL"}, []string{"b"}},
		{[]string{"EXPIRE", "c", "5"}, []string{"b", "c"}},
		{[]string{"DEL", "c"}, []string{"b"}},
	} {
		c.Write(resp.Command(step.cmd...))
		if _, err := r.ReadValue(); err != nil {
			t.Fatal(step.cmd, err)
		}
		if got := p.Expirable(); !slices.Equal(got, step.want) {
			t.Fatalf("%v: lifetimes %v, want %v", step.cmd, got, step.want)
		}
	}
	for _, s := range seen() {
		if strings.Contains(s, "EX 10") || strings.Contains(s, "PX") || strings.Contains(s, "SETEX") || strings.HasPrefix(s, "EXPIRE") {
			t.Fatalf("a lifetime reached the server: %q", s)
		}
	}
}

func TestRedisTransactionIsOneOperation(t *testing.T) {
	_, rec, c, r, _ := redisSetup(t, func(a []string) string {
		switch a[0] {
		case "EXEC":
			return "*2\r\n+OK\r\n:1\r\n"
		case "SET", "DEL":
			return "+QUEUED\r\n"
		}
		return "+OK\r\n"
	}, 0)
	for _, cmd := range [][]string{{"WATCH", "w"}, {"MULTI"}, {"SET", "a", "1"}, {"DEL", "b"}, {"EXEC"}} {
		c.Write(resp.Command(cmd...))
		if v, err := r.ReadValue(); err != nil || v.IsError() {
			t.Fatal(cmd, v, err)
		}
	}
	if got := rec.texts(); !slices.Equal(got, []string{"WATCH w", "EXEC | SET a 1 | DEL b"}) {
		t.Fatal(got)
	}
	if o := rec.list()[1]; !slices.Equal(o.Writes, []string{"a", "b"}) || !slices.Equal(o.Reads, []string{"w"}) {
		t.Fatalf("%+v", o)
	}
}

func TestRedisSelectsItsOwnDatabase(t *testing.T) {
	_, _, c, r, seen := redisSetup(t, ok, 7)
	c.Write(resp.Command("SELECT", "0"))
	r.ReadValue()
	c.Write(resp.Command("GET", "a"))
	r.ReadValue()
	if got := seen(); !slices.Equal(got, []string{"SELECT 7", "GET a"}) {
		t.Fatal(got)
	}
}

func TestRedisServerDownAndDropped(t *testing.T) {
	p, err := NewRedis("127.0.0.1:0", "127.0.0.1:1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	rec := &recorder{}
	p.SetGate(rec)
	c, _ := net.Dial("tcp", p.Addr())
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the connection to close")
	}
	if len(rec.fails()) != 1 {
		t.Fatal(rec.fails())
	}
	// A server that closes the connection mid-operation is a failure, not a reply.
	_, rec, c2, r, _ := redisSetup(t, func([]string) string { return "" }, 0)
	c2.Write(resp.Command("GET", "a"))
	if _, err := r.ReadValue(); err == nil {
		t.Fatal("expected an error")
	}
	if len(rec.fails()) != 1 || rec.reps()[0].Text != "connection lost" {
		t.Fatal(rec.fails(), rec.reps())
	}
}

func TestDropBeforeAndAfter(t *testing.T) {
	_, rec, c, r, seen := redisSetup(t, ok, 0)
	rec.set(func(*Op) Action { return Drop }, nil)
	c.Write(resp.Command("SET", "a", "1"))
	if _, err := r.ReadValue(); err == nil || len(seen()) != 0 {
		t.Fatal("drop before: the operation ran", seen())
	}
	_, rec, c, r, seen = redisSetup(t, ok, 0)
	rec.set(nil, func(*Op, Reply) Action { return Drop })
	c.Write(resp.Command("SET", "a", "1"))
	if _, err := r.ReadValue(); err == nil || len(seen()) != 1 {
		t.Fatal("drop after: the operation should run and the reply be lost", seen())
	}
}

func TestClientDisconnectWhilePaused(t *testing.T) {
	_, rec, c, _, _ := redisSetup(t, ok, 0)
	entered, gone := make(chan struct{}), make(chan struct{})
	rec.set(func(op *Op) Action { close(entered); <-op.Gone; close(gone); return Drop }, nil)
	c.Write(resp.Command("SET", "a", "1"))
	<-entered
	c.Close()
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("disconnect not noticed")
	}
}

// --- Postgres with a scripted fake server ---

func pgClient(t *testing.T, server func(net.Conn, *bufio.Reader)) (*recorder, net.Conn, *bufio.Reader) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		if _, err := pgwire.ReadStartup(r); err != nil {
			return
		}
		c.Write(pgwire.Message{Type: 'R', Body: []byte{0, 0, 0, 0}}.Encode())
		c.Write(pgwire.Message{Type: 'K', Body: []byte{0, 0, 0, 42, 0, 0, 0, 1}}.Encode())
		c.Write(pgwire.Message{Type: 'Z', Body: []byte{'I'}}.Encode())
		server(c, r)
	}()
	p, err := NewPG("127.0.0.1:0", ln.Addr().String(), "db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	rec := &recorder{}
	p.SetGate(rec)
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	return rec, c, bufio.NewReader(c)
}

func startupPacket(code uint32, body string) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	b = binary.BigEndian.AppendUint32(b, code)
	return append(b, body...)
}

func readTo(t *testing.T, r *bufio.Reader, typ byte) pgwire.Message {
	t.Helper()
	for {
		m, err := pgwire.ReadMessage(r)
		if err != nil {
			t.Fatalf("waiting for %q: %v", typ, err)
		}
		if m.Type == typ {
			return m
		}
	}
}

func query(sql string) []byte {
	return pgwire.Message{Type: 'Q', Body: append([]byte(sql), 0)}.Encode()
}

func TestPGHandshakeAndQuery(t *testing.T) {
	rec, c, r := pgClient(t, func(s net.Conn, sr *bufio.Reader) {
		for {
			m, err := pgwire.ReadMessage(sr)
			if err != nil {
				return
			}
			status := byte('T')
			if strings.HasPrefix(string(m.Body), "commit") {
				status = 'I'
			}
			s.Write(pgwire.Message{Type: 'C', Body: []byte("DONE 1\x00")}.Encode())
			s.Write(pgwire.Message{Type: 'Z', Body: []byte{status}}.Encode())
		}
	})
	c.Write(startupPacket(pgwire.CodeSSL, ""))
	if b, _ := r.ReadByte(); b != 'N' {
		t.Fatalf("SSL answer %q", b)
	}
	c.Write(startupPacket(196608, "user\x00u\x00database\x00db\x00\x00"))
	readTo(t, r, 'Z')
	// Pipelined and split across writes.
	all := append(query("begin"), query("update items set a=1")...)
	all = append(all, query("commit")...)
	go func() {
		for _, b := range all {
			c.Write([]byte{b})
		}
	}()
	for i := 0; i < 3; i++ {
		readTo(t, r, 'Z')
	}
	if got := rec.texts(); !slices.Equal(got, []string{"update items set a=1", "commit"}) {
		t.Fatal(got)
	}
	if o := rec.list()[1]; !o.Commit || o.PID != 42 || !slices.Equal(o.Writes, []string{"items"}) || !rec.list()[0].InTx {
		t.Fatalf("%+v", o)
	}
}

func TestPGRefusals(t *testing.T) {
	ready := startupPacket(196608, "user\x00u\x00database\x00db\x00\x00")
	for name, in := range map[string][]byte{
		"other database":  startupPacket(196608, "user\x00u\x00database\x00prod\x00\x00"),
		"replication":     startupPacket(196608, "user\x00u\x00database\x00db\x00replication\x00true\x00\x00"),
		"old protocol":    startupPacket(131072, ""),
		"cancel":          startupPacket(pgwire.CodeCancel, "12345678"),
		"copy":            append(slices.Clone(ready), query("copy items to stdout")...),
		"multi statement": append(slices.Clone(ready), query("select 1; select 2")...),
		"function call":   append(slices.Clone(ready), pgwire.Message{Type: 'F'}.Encode()...),
		"flush":           append(slices.Clone(ready), pgwire.Message{Type: 'H'}.Encode()...),
		"unknown portal":  append(slices.Clone(ready), append(pgwire.Message{Type: 'E', Body: []byte{0, 0, 0, 0, 0}}.Encode(), pgwire.Message{Type: 'S'}.Encode()...)...),
		"bad length":      append(slices.Clone(ready), 'Q', 0, 0, 0, 1),
		"query in unit":   append(slices.Clone(ready), append(pgwire.Message{Type: 'D', Body: []byte{'S', 0}}.Encode(), query("select 1")...)...),
	} {
		var forwarded atomic.Bool
		rec, c, r := pgClient(t, func(_ net.Conn, sr *bufio.Reader) {
			if _, err := pgwire.ReadMessage(sr); err == nil {
				forwarded.Store(true)
			}
		})
		c.Write(in)
		var err error
		for err == nil {
			_, err = pgwire.ReadMessage(r)
		}
		if len(rec.rej()) != 1 || forwarded.Load() || len(rec.list()) != 0 {
			t.Errorf("%s: rejected=%v forwarded=%v", name, rec.rej(), forwarded.Load())
		}
	}
}

func TestPGServerLostMidQuery(t *testing.T) {
	rec, c, r := pgClient(t, func(s net.Conn, sr *bufio.Reader) { pgwire.ReadMessage(sr) })
	c.Write(startupPacket(196608, "user\x00u\x00database\x00db\x00\x00"))
	readTo(t, r, 'Z')
	c.Write(query("select 1"))
	if _, err := pgwire.ReadMessage(r); err == nil {
		t.Fatal("expected a closed connection")
	}
	if len(rec.fails()) != 1 || !errors.Is(rec.fails()[0], io.ErrUnexpectedEOF) {
		t.Fatal(rec.fails())
	}
}

// --- Real servers. Set CCC_TEST_PG and CCC_TEST_REDIS to run these. ---

func TestRealClients(t *testing.T) {
	pgAddr, rdAddr := os.Getenv("CCC_TEST_PG"), os.Getenv("CCC_TEST_REDIS")
	if pgAddr == "" || rdAddr == "" {
		t.Skip("set CCC_TEST_PG and CCC_TEST_REDIS (host:port)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rec := &recorder{}
	pgp, err := NewPG("127.0.0.1:0", pgAddr, "ccc")
	if err != nil {
		t.Fatal(err)
	}
	defer pgp.Close()
	pgp.SetGate(rec)
	conn, err := pgx.Connect(ctx, "postgres://ccc:ccc-local-only@"+pgp.Addr()+"/ccc?sslmode=prefer")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, "select $1::int + 1", 41).Scan(&n); err != nil || n != 42 {
		t.Fatal(n, err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "create table nope()"); err == nil || !strings.Contains(err.Error(), "ccc: unsupported") {
		t.Fatal(err)
	}
	if got := rec.texts(); !slices.Equal(got, []string{"select $1::int + 1 [41]", "commit"}) {
		t.Fatal(got)
	}

	rec = &recorder{}
	rp, err := NewRedis("127.0.0.1:0", rdAddr, 15)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()
	rp.SetGate(rec)
	rdb := redis.NewClient(&redis.Options{Addr: rp.Addr()})
	defer rdb.Close()
	key := fmt.Sprintf("proxytest:%d", os.Getpid())
	if err := rdb.Set(ctx, key, "v", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if v, err := rdb.Get(ctx, key).Result(); err != nil || v != "v" {
		t.Fatal(v, err)
	}
	if !slices.Equal(rp.Expirable(), []string{key}) {
		t.Fatal(rp.Expirable())
	}
	if n, err := rdb.Eval(ctx, "redis.call('set',KEYS[1],'x','PX',60000) return 7", []string{key}).Int(); err != nil || n != 7 {
		t.Fatal(n, err)
	}
	if _, err := rdb.TxPipelined(ctx, func(p redis.Pipeliner) error { p.Incr(ctx, key+"n"); p.Del(ctx, key, key+"n"); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(rec.rej()) != 0 || len(rec.list()) != 4 || len(rp.Expirable()) != 0 {
		t.Fatal(rec.rej(), rec.texts(), rp.Expirable())
	}
}
