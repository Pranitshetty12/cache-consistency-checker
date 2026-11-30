package proxy

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/resp"
)

func TestScriptsMustDeclareWhatTheyTouch(t *testing.T) {
	for _, s := range []string{
		"return redis.call('GET', KEYS[1])",
		`local c = redis.call("get", KEYS[1]) if c and cjson.decode(c).version >= tonumber(ARGV[1]) then return 0 end redis.call('SET', KEYS[1], ARGV[2]) return 1`,
		"return redis.call('DEL', KEYS[1], KEYS[2])",
		"return redis.error_reply('no')",
	} {
		if err := checkScript(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{
		"return redis.call('GET', 'other')", "return redis.call('SELECT', 0)", "return redis.call('FLUSHALL')", "redis.call('SELECT', KEYS[1])",
		"return redis.call('DEL', KEYS[1], ARGV[1])", "local r = redis return r.call('GET', 'x')", "return redis.call(ARGV[1], KEYS[1])",
		"redis.call('KEYS', KEYS[1])", "return _G['redis']", "loadstring(ARGV[1])()", "return redis.call('GET', ARGV[1])", "redis.call('RANDOMKEY')",
		"while true do end", "for i=1,1e12 do end", "-- redis\nreturn 1", strings.Repeat("x", 17<<10),
	} {
		if checkScript(s) == nil {
			t.Errorf("%.60q accepted", s)
		}
	}
}

func TestEvalshaOnlyRunsCheckedScripts(t *testing.T) {
	good := "return redis.call('GET', KEYS[1])"
	sum := sha1.Sum([]byte(good))
	sha := hex.EncodeToString(sum[:])
	_, rec, c, r, seen := redisSetup(t, ok, 0)
	c.Write(resp.Command("EVALSHA", sha, "1", "k"))
	if v, err := r.ReadValue(); err != nil || !strings.HasPrefix(string(v.Str), "NOSCRIPT") || len(seen()) != 0 {
		t.Fatal(v, err, seen())
	}
	c.Write(resp.Command("SCRIPT", "LOAD", good))
	r.ReadValue()
	c.Write(resp.Command("EVALSHA", sha, "1", "k"))
	if v, err := r.ReadValue(); err != nil || v.IsError() {
		t.Fatal(v, err)
	}
	if got := rec.texts(); len(got) != 1 {
		t.Fatal(got)
	}
	c.Write(resp.Command("SCRIPT", "LOAD", "return redis.call('FLUSHALL')"))
	if v, _ := r.ReadValue(); !v.IsError() {
		t.Fatal("unchecked script loaded")
	}
}

// Redis itself decides whether a script clears a key's lifetime.
func TestScriptLifetimes(t *testing.T) {
	pttl := ":-1\r\n"
	p, _, c, r, seen := redisSetup(t, func(a []string) string {
		if a[0] == "PTTL" {
			return pttl
		}
		return "+OK\r\n"
	}, 0)
	p.ResetExpirable([]string{"k"})
	c.Write(resp.Command("EVAL", "return redis.call('SET', KEYS[1], 'v')", "1", "k"))
	r.ReadValue()
	if got := p.Expirable(); len(got) != 0 {
		t.Fatal("a plain SET in a script must clear the lifetime", got)
	}
	if seen()[0] != "PEXPIRE k 1000000000" {
		t.Fatal(seen())
	}
	p.ResetExpirable([]string{"k"})
	pttl = ":999999999\r\n"
	c.Write(resp.Command("EVAL", "return redis.call('GET', KEYS[1])", "1", "k"))
	r.ReadValue()
	if got := p.Expirable(); len(got) != 1 {
		t.Fatal("a read must keep the lifetime", got)
	}
	if s := seen(); s[len(s)-1] != "PERSIST k" {
		t.Fatal(s)
	}
}
