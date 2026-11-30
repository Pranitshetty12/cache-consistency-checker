// Package sqlinfo classifies one SQL statement: what kind it is and which tables it touches.
// It is not a SQL parser. When it is unsure it says the statement touches everything, which
// costs search time but never hides a conflict.
package sqlinfo

import (
	"sort"
	"strings"
)

// Kind groups statements by what the scheduler must know about them.
type Kind int

// Statement kinds.
const (
	Empty Kind = iota
	Read
	Write
	Begin
	Commit
	Rollback
	Savepoint
	Unsupported
)

// All is the table name that stands for "any table".
const All = "*"

// Info describes one statement.
type Info struct {
	Kind      Kind
	Verb      string
	Reads     []string
	Writes    []string
	Isolation bool   // BEGIN that asks for more than READ COMMITTED
	Nondet    string // function whose result the scheduler cannot control
	Reason    string // why it is unsupported
}

type token struct {
	text string // keywords and unquoted names are lower-cased
	kind byte   // 'i' identifier, 'q' quoted identifier, 's' string, 'n' number, 'p' punctuation
}

// Analyze classifies sql.
func Analyze(sql string) Info {
	toks, ok := lex(sql)
	if !ok {
		return Info{Kind: Unsupported, Reason: "unterminated quote or comment"}
	}
	for len(toks) > 0 && toks[len(toks)-1].text == ";" && toks[len(toks)-1].kind == 'p' {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 {
		return Info{Kind: Empty, Verb: "EMPTY"}
	}
	for _, t := range toks {
		if t.kind == 'p' && t.text == ";" {
			return Info{Kind: Unsupported, Reason: "several statements in one query"}
		}
	}
	in := Info{Verb: strings.ToUpper(toks[0].text)}
	has := func(words ...string) bool {
		for _, t := range toks {
			for _, w := range words {
				if t.kind == 'i' && t.text == w {
					return true
				}
			}
		}
		return false
	}
	switch toks[0].text {
	case "begin", "start":
		in.Kind, in.Verb = Begin, "BEGIN"
		in.Isolation = has("repeatable", "serializable")
		return in
	case "commit", "end":
		in.Kind, in.Verb = Commit, "COMMIT"
		if has("prepared", "chain") {
			return Info{Kind: Unsupported, Verb: in.Verb, Reason: "COMMIT PREPARED and AND CHAIN are not supported"}
		}
		return in
	case "rollback", "abort":
		in.Kind, in.Verb = Rollback, "ROLLBACK"
		if has("prepared", "chain") {
			return Info{Kind: Unsupported, Verb: in.Verb, Reason: "ROLLBACK PREPARED and AND CHAIN are not supported"}
		}
		if has("to") {
			in.Kind, in.Verb = Rollback, "ROLLBACK TO" // releases row locks
		}
		return in
	case "savepoint", "release":
		in.Kind = Savepoint
		return in
	case "select":
		in.Kind = Read
		if has("into") {
			return Info{Kind: Unsupported, Verb: in.Verb, Reason: "SELECT INTO is not supported"}
		}
	case "insert", "update", "delete":
		in.Kind = Write
	case "with":
		in.Kind, in.Reads, in.Writes = Write, []string{All}, []string{All}
		return in
	default:
		return Info{Kind: Unsupported, Verb: in.Verb, Reason: in.Verb + " is not in the supported subset"}
	}
	footprint(toks, &in)
	return in
}

var safeFuncs = set("count", "sum", "max", "min", "avg", "coalesce", "lower", "upper", "length", "nullif",
	"greatest", "least", "abs", "cast", "concat", "row", "values", "in", "exists", "any", "all", "and", "or",
	"not", "over", "on", "as", "set", "where", "conflict", "then", "when", "else", "select", "from", "returning",
	"string_agg", "json_agg", "array_agg", "round", "floor", "ceil", "trim", "having", "by", "using", "join")

var nondetFuncs = set("random", "now", "clock_timestamp", "statement_timestamp", "transaction_timestamp",
	"timeofday", "gen_random_uuid", "current_timestamp", "current_time", "current_date", "localtime",
	"localtimestamp", "txid_current", "pg_current_xact_id")

func set(words ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range words {
		m[w] = true
	}
	return m
}

var endsFrom = set("where", "group", "order", "limit", "for", "on", "set", "returning", "having", "union",
	"join", "left", "right", "inner", "cross", "full", "values", "select", "offset", "using")

func footprint(toks []token, in *Info) {
	reads, writes := map[string]bool{}, map[string]bool{}
	name := func(i int) string { // table name starting at i, schema-qualified names keep the last part
		if i >= len(toks) || (toks[i].kind != 'i' && toks[i].kind != 'q') {
			return ""
		}
		n := toks[i].text
		for i+2 < len(toks) && toks[i+1].text == "." && (toks[i+2].kind == 'i' || toks[i+2].kind == 'q') {
			n = toks[i+2].text
			i += 2
		}
		return n
	}
	skipOnly := func(i int) int {
		if i < len(toks) && toks[i].kind == 'i' && toks[i].text == "only" {
			return i + 1
		}
		return i
	}
	depth, fromDepth := 0, -1
	for i, t := range toks {
		if t.kind == 'p' {
			switch t.text {
			case "(":
				if i > 0 && toks[i-1].kind != 'p' && callLike(toks, i-1) && !safeFuncs[toks[i-1].text] {
					reads[All], writes[All] = true, true
				}
				depth++
			case ")":
				depth--
				if depth < fromDepth {
					fromDepth = -1
				}
			case ",":
				if depth == fromDepth {
					if n := name(skipOnly(i + 1)); n != "" {
						reads[n] = true
					}
				}
			}
			continue
		}
		if t.kind != 'i' {
			continue
		}
		if nondetFuncs[t.text] {
			in.Nondet = t.text
		}
		prev := ""
		if i > 0 && toks[i-1].kind == 'i' {
			prev = toks[i-1].text
		}
		switch t.text {
		case "from":
			n := name(skipOnly(i + 1))
			if n == "" {
				continue
			}
			if prev == "delete" {
				writes[n] = true
			} else {
				reads[n] = true
				fromDepth = depth
			}
		case "join":
			if n := name(skipOnly(i + 1)); n != "" {
				reads[n] = true
			}
		case "into":
			if n := name(i + 1); n != "" {
				writes[n] = true
			}
		case "update":
			switch prev {
			case "for", "key": // row locks
				in.Verb = "SELECT FOR UPDATE"
				for r := range reads {
					writes[r] = true
				}
			case "do": // ON CONFLICT DO UPDATE
			default:
				if n := name(skipOnly(i + 1)); n != "" {
					writes[n] = true
				}
			}
		case "share":
			if prev == "for" || prev == "key" {
				for r := range reads {
					writes[r] = true
				}
			}
		}
		if endsFrom[t.text] && depth == fromDepth {
			fromDepth = -1
		}
	}
	if in.Kind == Write {
		if len(writes) == 0 {
			writes[All] = true
		}
		for w := range writes { // UPDATE and DELETE read the rows they change
			reads[w] = true
		}
	}
	in.Reads, in.Writes = keys(reads), keys(writes)
}

// callLike reports whether the name at i followed by "(" looks like a function call rather
// than a column list such as INSERT INTO t (a, b).
func callLike(toks []token, i int) bool {
	if toks[i].kind == 'q' {
		return !afterInto(toks, i)
	}
	return toks[i].kind == 'i' && !afterInto(toks, i)
}

func afterInto(toks []token, i int) bool {
	for i >= 2 && toks[i-1].text == "." {
		i -= 2
	}
	return i >= 1 && toks[i-1].kind == 'i' && toks[i-1].text == "into"
}

func keys(m map[string]bool) []string {
	if m[All] {
		return []string{All}
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isNameByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// lex splits SQL into tokens. ok is false for an unterminated quote or comment.
func lex(s string) (toks []token, ok bool) {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			depth := 0
			for {
				if i >= len(s) {
					return nil, false
				}
				if strings.HasPrefix(s[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(s[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case c == '\'' || c == '"':
			j, escape := i+1, false
			if c == '\'' && len(toks) > 0 && toks[len(toks)-1].text == "e" && i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') {
				escape = true
				toks = toks[:len(toks)-1]
			}
			var b strings.Builder
			for {
				if j >= len(s) {
					return nil, false
				}
				if escape && s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						b.WriteByte(c)
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			k := byte('s')
			if c == '"' {
				k = 'q'
			}
			toks = append(toks, token{b.String(), k})
			i = j + 1
		case c == '$':
			j := i + 1
			for j < len(s) && isNameByte(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '$' && (j == i+1 || s[i+1] < '0' || s[i+1] > '9') {
				tag := s[i : j+1]
				end := strings.Index(s[j+1:], tag)
				if end < 0 {
					return nil, false
				}
				toks = append(toks, token{s[j+1 : j+1+end], 's'})
				i = j + 1 + end + len(tag)
			} else {
				toks = append(toks, token{s[i:j], 'n'})
				i = j
			}
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && (isNameByte(s[j]) || s[j] == '.') {
				j++
			}
			toks = append(toks, token{s[i:j], 'n'})
			i = j
		case isNameByte(c):
			j := i
			for j < len(s) && (isNameByte(s[j]) || s[j] == '$') {
				j++
			}
			toks = append(toks, token{strings.ToLower(s[i:j]), 'i'})
			i = j
		default:
			toks = append(toks, token{string(c), 'p'})
			i++
		}
	}
	return toks, true
}
