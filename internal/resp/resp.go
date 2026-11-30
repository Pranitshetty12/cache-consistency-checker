// Package resp parses and writes the Redis serialization protocol (RESP2 and RESP3).
//
// It is deliberately strict: every length is bounded, nesting is bounded, and anything
// outside the documented subset is an error rather than something passed through.
package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// Limits protect the proxy from hostile or corrupt peers.
const (
	MaxBulk     = 1 << 20 // 1 MiB per string
	MaxElements = 4096    // per aggregate
	MaxDepth    = 8
	MaxLine     = 4096
	MaxTotal    = 4 << 20 // bytes in one value
)

// ErrProtocol marks malformed or unsupported protocol data.
var ErrProtocol = errors.New("redis protocol error")

func perr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// Value is one parsed RESP value. Raw holds the exact bytes it was parsed from.
type Value struct {
	Type byte // one of + - : $ * _ # , ( ! = % ~
	Str  []byte
	Null bool
	Elem []Value // for maps: key, value, key, value...
	Raw  []byte
}

// IsError reports whether the value is a Redis error reply.
func (v Value) IsError() bool { return v.Type == '-' || v.Type == '!' }

// Reader reads RESP values from a stream.
type Reader struct {
	br  *bufio.Reader
	buf bytes.Buffer
}

// NewReader wraps r.
func NewReader(r io.Reader) *Reader { return &Reader{br: bufio.NewReaderSize(r, 16<<10)} }

// ReadValue reads one complete value. io.EOF is returned only between values; a stream that
// ends inside a value yields io.ErrUnexpectedEOF.
func (r *Reader) ReadValue() (Value, error) {
	r.buf.Reset()
	v, err := r.read(0)
	if err != nil {
		if errors.Is(err, io.EOF) && r.buf.Len() > 0 {
			err = io.ErrUnexpectedEOF
		}
		return Value{}, err
	}
	v.Raw = bytes.Clone(r.buf.Bytes())
	return v, nil
}

// ReadCommand reads a client command: a non-empty array of bulk strings.
// Inline commands are not supported.
func (r *Reader) ReadCommand() ([][]byte, []byte, error) {
	v, err := r.ReadValue()
	if err != nil {
		return nil, nil, err
	}
	if v.Type != '*' || v.Null || len(v.Elem) == 0 {
		return nil, nil, perr("a command must be a non-empty array")
	}
	args := make([][]byte, len(v.Elem))
	for i, e := range v.Elem {
		if e.Type != '$' || e.Null {
			return nil, nil, perr("command argument %d is not a bulk string", i)
		}
		args[i] = e.Str
	}
	return args, v.Raw, nil
}

func (r *Reader) line() ([]byte, error) {
	var out []byte
	for {
		b, err := r.br.ReadByte()
		if err != nil {
			return nil, err
		}
		r.buf.WriteByte(b)
		if b == '\n' {
			if len(out) == 0 || out[len(out)-1] != '\r' {
				return nil, perr("line not terminated by CRLF")
			}
			return out[:len(out)-1], nil
		}
		if len(out) > 0 && out[len(out)-1] == '\r' {
			return nil, perr("bare CR in line")
		}
		out = append(out, b)
		if len(out) > MaxLine || r.buf.Len() > MaxTotal {
			return nil, perr("line too long")
		}
	}
}

func length(line []byte, limit int) (int, error) {
	if len(line) == 0 || len(line) > 10 {
		return 0, perr("bad length %q", line)
	}
	n, err := strconv.Atoi(string(line))
	if err != nil || line[0] == '+' || n < -1 || n > limit {
		return 0, perr("bad length %q", line)
	}
	return n, nil
}

func (r *Reader) read(depth int) (Value, error) {
	if depth > MaxDepth {
		return Value{}, perr("nesting too deep")
	}
	line, err := r.line()
	if err != nil {
		return Value{}, err
	}
	if len(line) == 0 {
		return Value{}, perr("empty type line")
	}
	v := Value{Type: line[0]}
	rest := line[1:]
	switch v.Type {
	case '+', '-':
		v.Str = rest
	case ':':
		if _, err := strconv.ParseInt(string(rest), 10, 64); err != nil {
			return Value{}, perr("bad integer %q", rest)
		}
		v.Str = rest
	case ',':
		if _, err := strconv.ParseFloat(string(rest), 64); err != nil {
			return Value{}, perr("bad double %q", rest)
		}
		v.Str = rest
	case '(':
		if !isBigInt(rest) {
			return Value{}, perr("bad big number %q", rest)
		}
		v.Str = rest
	case '#':
		if string(rest) != "t" && string(rest) != "f" {
			return Value{}, perr("bad boolean %q", rest)
		}
		v.Str = rest
	case '_':
		if len(rest) != 0 {
			return Value{}, perr("bad null")
		}
		v.Null = true
	case '$', '!', '=':
		return r.bulk(v, rest)
	case '*', '~', '%':
		return r.aggregate(v, rest, depth)
	case '>', '|':
		return Value{}, perr("push and attribute messages are not supported")
	default:
		return Value{}, perr("unknown type byte %q", v.Type)
	}
	return v, nil
}

func (r *Reader) bulk(v Value, rest []byte) (Value, error) {
	n, err := length(rest, MaxBulk)
	if err != nil {
		return Value{}, err
	}
	if n == -1 {
		if v.Type != '$' {
			return Value{}, perr("null length on type %q", v.Type)
		}
		v.Null = true
		return v, nil
	}
	if r.buf.Len()+n > MaxTotal {
		return Value{}, perr("value too large")
	}
	data := make([]byte, n+2)
	k, err := io.ReadFull(r.br, data)
	r.buf.Write(data[:k])
	if err != nil {
		return Value{}, err
	}
	if data[n] != '\r' || data[n+1] != '\n' {
		return Value{}, perr("string not terminated by CRLF")
	}
	v.Str = data[:n:n]
	return v, nil
}

func (r *Reader) aggregate(v Value, rest []byte, depth int) (Value, error) {
	n, err := length(rest, MaxElements)
	if err != nil {
		return Value{}, err
	}
	if n == -1 {
		if v.Type != '*' {
			return Value{}, perr("null length on type %q", v.Type)
		}
		v.Null = true
		return v, nil
	}
	if v.Type == '%' {
		n *= 2
	}
	v.Elem = make([]Value, 0, min(n, 64))
	for i := 0; i < n; i++ {
		e, err := r.read(depth + 1)
		if err != nil {
			return Value{}, err
		}
		v.Elem = append(v.Elem, e)
	}
	return v, nil
}

func isBigInt(b []byte) bool {
	if len(b) > 0 && b[0] == '-' {
		b = b[1:]
	}
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Command encodes a command as an array of bulk strings.
func Command(args ...string) []byte {
	bs := make([][]byte, len(args))
	for i, a := range args {
		bs[i] = []byte(a)
	}
	return CommandBytes(bs)
}

// CommandBytes encodes a command as an array of bulk strings.
func CommandBytes(args [][]byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n", len(a))
		b.Write(a)
		b.WriteString("\r\n")
	}
	return b.Bytes()
}

// ErrorReply encodes a simple error. Line breaks are replaced so the reply stays one line.
func ErrorReply(msg string) []byte {
	clean := bytes.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, []byte(msg))
	return []byte("-" + string(clean) + "\r\n")
}

// String renders a value for humans, shortened.
func (v Value) String() string {
	switch {
	case v.Null:
		return "(nil)"
	case v.IsError():
		return "ERR " + string(v.Str)
	case v.Type == '*' || v.Type == '~' || v.Type == '%':
		s := "["
		for i, e := range v.Elem {
			if i > 0 {
				s += ", "
			}
			s += e.String()
		}
		return s + "]"
	}
	if len(v.Str) > 200 {
		return string(v.Str[:200]) + "..."
	}
	return string(v.Str)
}
