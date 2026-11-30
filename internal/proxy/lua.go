package proxy

import (
	"regexp"
	"strings"
)

// A script runs as one operation whose footprint is its declared keys. To make that true, the
// proxy accepts only scripts whose every Redis call names a listed command literally and takes
// its keys from KEYS. Loops are refused too, because an endless one would block the server.
var (
	luaRedis = regexp.MustCompile(`\bredis\b`)
	luaCall  = regexp.MustCompile(`^redis\.p?call\(\s*(?:'([A-Za-z]+)'|"([A-Za-z]+)")\s*,\s*KEYS\[\d+\]\s*([,)])`)
	luaReply = regexp.MustCompile(`^redis\.(error_reply|status_reply)\(`)
	luaKeys  = regexp.MustCompile(`^(\s*KEYS\[\d+\]\s*,?)*\s*\)`)
	luaBad   = regexp.MustCompile(`\b(load|loadstring|dofile|require|getfenv|setfenv|rawget|rawset|getmetatable|setmetatable|_G|struct|bit|math\.random|os|while|repeat|for|goto)\b`)
)

var luaCommands = map[string]bool{"GET": true, "SET": true, "DEL": true, "EXISTS": true, "INCR": true, "INCRBY": true, "DECR": true, "DECRBY": true,
	"HGET": true, "HSET": true, "HDEL": true, "HINCRBY": true, "HGETALL": true, "EXPIRE": true, "PEXPIRE": true, "SETEX": true, "PSETEX": true, "SETNX": true,
	"LPUSH": true, "RPUSH": true, "LPOP": true, "RPOP": true, "LLEN": true, "SADD": true, "SREM": true, "SISMEMBER": true, "TTL": true, "PTTL": true}

// checkScript explains why a script is refused, or returns nil.
func checkScript(body string) error {
	if len(body) > 16<<10 {
		return unsup("script longer than 16 KB")
	}
	if strings.Contains(body, "--") || strings.Contains(body, "[[") {
		return unsup("script with comments or long strings")
	}
	if m := luaBad.FindString(body); m != "" {
		return unsup("script that uses %s", m)
	}
	for _, at := range luaRedis.FindAllStringIndex(body, -1) {
		rest := body[at[0]:]
		if luaReply.MatchString(rest) {
			continue
		}
		m := luaCall.FindStringSubmatch(rest)
		if m == nil {
			return unsup("script call that does not have the form redis.call('COMMAND', KEYS[n], ...)")
		}
		cmd := strings.ToUpper(m[1] + m[2])
		if !luaCommands[cmd] {
			return unsup("script command %s", cmd)
		}
		if (cmd == "DEL" || cmd == "EXISTS") && m[3] == "," && !luaKeys.MatchString(rest[len(m[0]):]) {
			return unsup("script %s of keys that are not in KEYS", cmd)
		}
	}
	return nil
}
