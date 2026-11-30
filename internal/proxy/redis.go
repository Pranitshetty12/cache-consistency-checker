package proxy

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/resp"
)

// RedisProxy forwards a subset of Redis commands. Key lifetimes are removed from commands and
// remembered in Expirable, so that expiry becomes an event the scheduler chooses.
type RedisProxy struct {
	base
	server string
	db     int
	mu     sync.Mutex
	ttl    map[string]bool
	known  map[string]bool // SHA-1 of scripts that passed the check
}

// NewRedis starts a Redis proxy on listen in front of server, using database db.
func NewRedis(listen, server string, db int) (*RedisProxy, error) {
	p := &RedisProxy{server: server, db: db, ttl: map[string]bool{}, known: map[string]bool{}}
	return p, p.start(Redis, listen, p.handle)
}

// Expirable lists keys the app gave a lifetime, sorted.
func (r *RedisProxy) Expirable() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for k, on := range r.ttl {
		if on {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ResetExpirable replaces the set of keys with a lifetime.
func (r *RedisProxy) ResetExpirable(keys []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ttl = map[string]bool{}
	for _, k := range keys {
		r.ttl[k] = true
	}
}

// Forget removes one key's lifetime.
func (r *RedisProxy) Forget(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.ttl, key)
}

// ttlEffect is how a successful command changes a key's lifetime.
type ttlEffect struct {
	key string
	on  bool
}

type redisCmd struct {
	verb    string
	pass    bool   // connection handling, not a scheduled operation
	local   []byte // answered by the proxy
	args    [][]byte
	reads   []string
	writes  []string
	effects []ttlEffect
	// onlyIfOK: effects apply only when the reply is not nil, zero or an error.
	onlyIfOK bool
	script   bool
	body     string // of a script to remember once it passed the check
	sha      string // of an EVALSHA
}

type keySpec struct {
	write  bool
	read   bool
	first  int // index of first key
	last   int // index of last key, -1 for all remaining
	step   int
	min    int // minimum argument count including the verb
	clears bool
}

var redisCommands = map[string]keySpec{
	"GET": {read: true, first: 1, last: 1, step: 1, min: 2}, "MGET": {read: true, first: 1, last: -1, step: 1, min: 2},
	"EXISTS": {read: true, first: 1, last: -1, step: 1, min: 2}, "STRLEN": {read: true, first: 1, last: 1, step: 1, min: 2},
	"HGET": {read: true, first: 1, last: 1, step: 1, min: 3}, "HMGET": {read: true, first: 1, last: 1, step: 1, min: 3},
	"HGETALL": {read: true, first: 1, last: 1, step: 1, min: 2}, "HEXISTS": {read: true, first: 1, last: 1, step: 1, min: 3},
	"LRANGE": {read: true, first: 1, last: 1, step: 1, min: 4}, "LLEN": {read: true, first: 1, last: 1, step: 1, min: 2},
	"SISMEMBER": {read: true, first: 1, last: 1, step: 1, min: 3}, "SMEMBERS": {read: true, first: 1, last: 1, step: 1, min: 2},
	"DEL": {write: true, first: 1, last: -1, step: 1, min: 2, clears: true}, "UNLINK": {write: true, first: 1, last: -1, step: 1, min: 2, clears: true},
	"INCR": {write: true, read: true, first: 1, last: 1, step: 1, min: 2}, "DECR": {write: true, read: true, first: 1, last: 1, step: 1, min: 2},
	"INCRBY": {write: true, read: true, first: 1, last: 1, step: 1, min: 3}, "DECRBY": {write: true, read: true, first: 1, last: 1, step: 1, min: 3},
	"SETNX": {write: true, read: true, first: 1, last: 1, step: 1, min: 3}, "GETDEL": {write: true, read: true, first: 1, last: 1, step: 1, min: 2, clears: true},
	"MSET": {write: true, first: 1, last: -1, step: 2, min: 3, clears: true}, "GETSET": {write: true, read: true, first: 1, last: 1, step: 1, min: 3, clears: true},
	"HSET": {write: true, first: 1, last: 1, step: 1, min: 4}, "HDEL": {write: true, first: 1, last: 1, step: 1, min: 3},
	"HINCRBY": {write: true, read: true, first: 1, last: 1, step: 1, min: 4}, "HSETNX": {write: true, read: true, first: 1, last: 1, step: 1, min: 4},
	"LPUSH": {write: true, first: 1, last: 1, step: 1, min: 3}, "RPUSH": {write: true, first: 1, last: 1, step: 1, min: 3},
	"LPOP": {write: true, read: true, first: 1, last: 1, step: 1, min: 2}, "RPOP": {write: true, read: true, first: 1, last: 1, step: 1, min: 2},
	"SADD": {write: true, first: 1, last: 1, step: 1, min: 3}, "SREM": {write: true, first: 1, last: 1, step: 1, min: 3},
	"WATCH": {read: true, first: 1, last: -1, step: 1, min: 2},
}

var errUnsupported = errors.New("unsupported")

func unsup(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUnsupported, fmt.Sprintf(format, a...))
}

func classifyRedis(args [][]byte) (redisCmd, error) {
	c := redisCmd{verb: strings.ToUpper(string(args[0])), args: args}
	up := func(i int) string {
		if i >= len(args) {
			return ""
		}
		return strings.ToUpper(string(args[i]))
	}
	switch c.verb {
	case "PING", "ECHO", "QUIT":
		c.pass = true
		return c, nil
	case "HELLO":
		for i := 2; i < len(args); i++ {
			if up(i) == "AUTH" {
				return c, unsup("HELLO with AUTH; the checker's Redis has no password")
			}
		}
		c.pass = true
		return c, nil
	case "CLIENT":
		switch up(1) {
		case "SETINFO", "SETNAME", "ID", "GETNAME":
			c.pass = true
			return c, nil
		case "MAINT_NOTIFICATIONS":
			// Answer as servers without this feature do, so clients turn it off.
			c.local = resp.ErrorReply("ERR unknown subcommand 'MAINT_NOTIFICATIONS'")
			return c, nil
		}
		return c, unsup("CLIENT %s", up(1))
	case "SELECT":
		if up(1) != "0" {
			return c, unsup("SELECT of a database other than 0")
		}
		c.local = []byte("+OK\r\n")
		return c, nil
	case "SCRIPT":
		if up(1) != "LOAD" || len(args) != 3 {
			return c, unsup("SCRIPT %s", up(1))
		}
		c.pass, c.body = true, string(args[2])
		return c, checkScript(c.body)
	case "MULTI", "DISCARD", "UNWATCH":
		c.pass = true
		return c, nil
	case "EXEC":
		return c, nil
	case "SET":
		return c.set()
	case "SETEX", "PSETEX":
		if len(args) != 4 {
			return c, unsup("%s needs 3 arguments", c.verb)
		}
		if !lifetime(args[2]) {
			return c, unsup("%s with a bad lifetime", c.verb)
		}
		k := string(args[1])
		c.args = [][]byte{[]byte("SET"), args[1], args[3]}
		c.writes, c.effects = []string{k}, []ttlEffect{{k, true}}
		return c, nil
	case "EXPIRE", "PEXPIRE":
		if len(args) != 3 {
			return c, unsup("%s with options", c.verb)
		}
		if !lifetime(args[2]) { // zero or less deletes the key at once
			return c, unsup("%s with a lifetime that is not positive", c.verb)
		}
		k := string(args[1])
		c.args = [][]byte{[]byte("EXISTS"), args[1]}
		c.reads, c.writes = []string{k}, []string{k}
		c.effects, c.onlyIfOK = []ttlEffect{{k, true}}, true
		return c, nil
	case "EVAL", "EVALSHA":
		n := -1
		if len(args) >= 3 {
			n, _ = strconv.Atoi(string(args[2]))
		}
		if n < 1 || 3+n > len(args) {
			return c, unsup("%s must declare at least one key", c.verb)
		}
		for _, k := range args[3 : 3+n] {
			c.reads = append(c.reads, string(k))
			c.writes = append(c.writes, string(k))
		}
		c.script = true
		if c.verb == "EVALSHA" {
			c.sha = strings.ToLower(string(args[1]))
			return c, nil
		}
		c.body = string(args[1])
		return c, checkScript(c.body)
	}
	spec, ok := redisCommands[c.verb]
	if !ok {
		return c, unsup("Redis command %s", c.verb)
	}
	if len(args) < spec.min {
		return c, unsup("%s has too few arguments", c.verb)
	}
	last := spec.last
	if last < 0 {
		last = len(args) - 1
	}
	for i := spec.first; i <= last; i += spec.step {
		k := string(args[i])
		if spec.read {
			c.reads = append(c.reads, k)
		}
		if spec.write {
			c.writes = append(c.writes, k)
		}
		if spec.clears {
			c.effects = append(c.effects, ttlEffect{k, false})
		}
	}
	return c, nil
}

func lifetime(b []byte) bool {
	n, err := strconv.ParseInt(string(b), 10, 64)
	return err == nil && n > 0
}

// set strips lifetimes from SET and records them.
func (c redisCmd) set() (redisCmd, error) {
	a := c.args
	if len(a) < 3 {
		return c, unsup("SET has too few arguments")
	}
	k := string(a[1])
	out := [][]byte{a[0], a[1], a[2]}
	c.writes = []string{k}
	effect := &ttlEffect{k, false}
	for i := 3; i < len(a); i++ {
		switch o := strings.ToUpper(string(a[i])); o {
		case "EX", "PX", "EXAT", "PXAT":
			if i+1 >= len(a) {
				return c, unsup("SET %s without a value", o)
			}
			if !lifetime(a[i+1]) {
				return c, unsup("SET %s with a bad lifetime", o)
			}
			i++
			effect.on = true
		case "NX", "XX":
			c.onlyIfOK = true
			c.reads = []string{k}
			out = append(out, a[i])
		case "GET":
			return c, unsup("SET with GET")
		case "KEEPTTL":
			effect = nil
		default:
			return c, unsup("SET option %s", o)
		}
	}
	c.args = out
	if effect != nil {
		c.effects = []ttlEffect{*effect}
	}
	return c, nil
}

func text(args [][]byte) string {
	var parts []string
	for _, a := range args {
		s := string(a)
		if !utf8.ValidString(s) {
			s = fmt.Sprintf("%x", s)
		}
		if len(s) > 300 {
			s = s[:300] + "..."
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

type redisConn struct {
	*RedisProxy
	p      *pair
	rd     *resp.Reader
	inTx   bool
	queued []redisCmd
	watch  []string
}

func (r *RedisProxy) handle(p *pair) {
	if !r.dial(p, r.server) {
		return
	}
	c := &redisConn{RedisProxy: r, p: p, rd: resp.NewReader(p.server)}
	if r.db != 0 {
		v, err := c.roundTrip(resp.Command("SELECT", strconv.Itoa(r.db)))
		if err != nil || v.IsError() {
			r.Gate().Failed(Redis, fmt.Errorf("SELECT %d: %v %v", r.db, v, err))
			return
		}
	}
	p.ready(&r.base)
	cmds := make(chan [][]byte, 64)
	done := make(chan struct{})
	defer close(done)
	go func() { // reader: notices a client that disconnects while an operation is paused
		defer close(cmds)
		in := resp.NewReader(p.client)
		for {
			args, _, err := in.ReadCommand()
			if err != nil {
				if errors.Is(err, resp.ErrProtocol) {
					r.Gate().Rejected(Redis, err.Error())
					p.client.Write(resp.ErrorReply("ERR ccc: " + err.Error()))
				}
				p.once.Do(func() { close(p.gone) })
				return
			}
			select {
			case cmds <- args:
			case <-done:
				return
			}
		}
	}()
	for args := range cmds {
		if !c.one(args) {
			return
		}
	}
}

func (c *redisConn) roundTrip(b []byte) (resp.Value, error) {
	if _, err := c.p.server.Write(b); err != nil {
		return resp.Value{}, err
	}
	v, err := c.rd.ReadValue()
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return v, err
}

func (c *redisConn) send(b []byte) bool {
	_, err := c.p.client.Write(b)
	return err == nil
}

// one handles a single command and reports whether the connection stays open.
func (c *redisConn) one(args [][]byte) bool {
	cmd, err := classifyRedis(args)
	if err == nil && c.inTx && !cmd.pass && cmd.verb != "EXEC" {
		switch {
		case cmd.verb == "EXPIRE" || cmd.verb == "PEXPIRE" || cmd.onlyIfOK || cmd.script || cmd.verb == "WATCH":
			err = unsup("%s inside MULTI", cmd.verb)
		}
	}
	if err != nil {
		c.Gate().Rejected(Redis, err.Error())
		c.send(resp.ErrorReply("ERR ccc: " + err.Error()))
		return false
	}
	c.mu.Lock()
	if cmd.body != "" {
		sum := sha1.Sum([]byte(cmd.body))
		c.known[hex.EncodeToString(sum[:])] = true
	}
	if cmd.sha != "" && !c.known[cmd.sha] {
		cmd.local = resp.ErrorReply("NOSCRIPT No matching script. Please use EVAL.")
	}
	c.mu.Unlock()
	if cmd.local != nil {
		return c.send(cmd.local)
	}
	if cmd.pass || (c.inTx && cmd.verb != "EXEC") {
		c.touch()
		defer c.touch()
		v, err := c.roundTrip(resp.CommandBytes(cmd.args))
		if err != nil {
			c.serverLost(c.p, err)
			return false
		}
		switch {
		case v.IsError():
		case cmd.verb == "MULTI":
			c.inTx = true
		case cmd.verb == "DISCARD":
			c.inTx, c.queued, c.watch = false, nil, nil
		case cmd.verb == "UNWATCH":
			c.watch = nil
		case c.inTx:
			c.queued = append(c.queued, cmd)
		}
		return c.send(v.Raw)
	}
	op := &Op{Verb: cmd.verb, Text: text(args), Reads: cmd.reads, Writes: cmd.writes}
	if cmd.verb == "EXEC" {
		op.Reads = append(op.Reads, c.watch...)
		for _, q := range c.queued {
			op.Text += " | " + text(q.args)
			op.Reads = append(op.Reads, q.reads...)
			op.Writes = append(op.Writes, q.writes...)
		}
	}
	op.RedisWrite = len(op.Writes) > 0
	var out []byte
	ok := c.run(c.p, op, func() (Reply, error) {
		if cmd.script {
			if err := c.lendTTL(cmd.writes); err != nil {
				return Reply{}, err
			}
		}
		v, err := c.roundTrip(resp.CommandBytes(cmd.args))
		if err != nil {
			return Reply{}, err
		}
		out = v.Raw
		return Reply{Text: v.String(), Err: v.IsError()}, c.applyTTL(cmd, v)
	})
	switch cmd.verb {
	case "EXEC":
		c.inTx, c.queued, c.watch = false, nil, nil
	case "WATCH":
		c.watch = append(c.watch, cmd.reads...)
	}
	return ok && c.send(out)
}

// lendTTL gives keys with a remembered lifetime a real but very long one while a script runs,
// so that Redis itself decides whether the script clears it. applyTTL takes it back.
func (c *redisConn) lendTTL(keys []string) error {
	for _, k := range keys {
		c.mu.Lock()
		on := c.ttl[k]
		c.mu.Unlock()
		if on {
			if _, err := c.roundTrip(resp.Command("PEXPIRE", k, "1000000000")); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *redisConn) applyTTL(cmd redisCmd, v resp.Value) error {
	if v.IsError() && !cmd.script { // a script may fail half way
		return nil
	}
	apply := func(es []ttlEffect) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range es {
			if e.on {
				c.ttl[e.key] = true
			} else {
				delete(c.ttl, e.key)
			}
		}
	}
	switch {
	case cmd.verb == "EXEC":
		if !v.Null {
			for _, q := range c.queued {
				apply(q.effects)
			}
		}
	case cmd.script:
		// A script may set a lifetime itself. Turn it into an event as well.
		for _, k := range cmd.writes {
			t, err := c.roundTrip(resp.Command("PTTL", k))
			if err != nil {
				return err
			}
			n, _ := strconv.ParseInt(string(t.Str), 10, 64)
			switch {
			case n >= 0:
				if _, err := c.roundTrip(resp.Command("PERSIST", k)); err != nil {
					return err
				}
				apply([]ttlEffect{{k, true}})
			default: // no lifetime, or no key
				apply([]ttlEffect{{k, false}})
			}
		}
	case cmd.onlyIfOK && (v.Null || string(v.Str) == "0"):
	default:
		apply(cmd.effects)
	}
	return nil
}
