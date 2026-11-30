// Package pgwire parses the subset of the PostgreSQL v3 frontend/backend protocol that the
// proxy supports. Messages are length-bounded and anything unexpected is an error.
package pgwire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"
)

// MaxMessage bounds one protocol message.
const MaxMessage = 1 << 20

// Special startup codes.
const (
	CodeCancel = 80877102
	CodeSSL    = 80877103
	CodeGSSENC = 80877104
)

// ErrProtocol marks malformed or unsupported protocol data.
var ErrProtocol = errors.New("postgres protocol error")

func perr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// Message is one typed protocol message. Body excludes the type byte and length.
type Message struct {
	Type byte
	Body []byte
}

// Encode returns the wire bytes.
func (m Message) Encode() []byte {
	b := make([]byte, 5, 5+len(m.Body))
	b[0] = m.Type
	binary.BigEndian.PutUint32(b[1:], uint32(len(m.Body)+4))
	return append(b, m.Body...)
}

// ReadMessage reads one typed message. io.EOF is returned only between messages.
func ReadMessage(r io.Reader) (Message, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:1]); err != nil {
		return Message{}, err
	}
	if _, err := io.ReadFull(r, h[1:]); err != nil {
		return Message{}, unexpected(err)
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n < 4 || n > MaxMessage {
		return Message{}, perr("message %q has bad length %d", h[0], n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(r, body); err != nil {
		return Message{}, unexpected(err)
	}
	return Message{h[0], body}, nil
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Startup is the first packet a client sends.
type Startup struct {
	Code   uint32
	Params map[string]string
	Raw    []byte
}

// ReadStartup reads a startup, SSL, GSS or cancel packet.
func ReadStartup(r io.Reader) (Startup, error) {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Startup{}, err
	}
	n := binary.BigEndian.Uint32(h[:4])
	s := Startup{Code: binary.BigEndian.Uint32(h[4:])}
	if n < 8 || n > 10000 {
		return s, perr("startup packet has bad length %d", n)
	}
	rest := make([]byte, n-8)
	if _, err := io.ReadFull(r, rest); err != nil {
		return s, unexpected(err)
	}
	s.Raw = append(h[:], rest...)
	if s.Code>>16 != 3 {
		return s, nil
	}
	s.Params = map[string]string{}
	c := cursor{b: rest}
	for {
		k := c.str()
		if c.err != nil {
			return s, c.err
		}
		if k == "" {
			break
		}
		v := c.str()
		if c.err != nil {
			return s, c.err
		}
		if _, dup := s.Params[k]; dup {
			return s, perr("duplicate startup parameter %q", k)
		}
		s.Params[k] = v
	}
	if len(c.b) != 0 {
		return s, perr("trailing startup bytes")
	}
	return s, nil
}

type cursor struct {
	b   []byte
	err error
}

func (c *cursor) take(n int) []byte {
	if c.err != nil {
		return nil
	}
	if n < 0 || n > len(c.b) {
		c.err = perr("message too short")
		return nil
	}
	out := c.b[:n]
	c.b = c.b[n:]
	return out
}

func (c *cursor) i16() int {
	if b := c.take(2); b != nil {
		return int(int16(binary.BigEndian.Uint16(b)))
	}
	return 0
}

func (c *cursor) i32() int {
	if b := c.take(4); b != nil {
		return int(int32(binary.BigEndian.Uint32(b)))
	}
	return 0
}

func (c *cursor) str() string {
	if c.err != nil {
		return ""
	}
	i := bytes.IndexByte(c.b, 0)
	if i < 0 {
		c.err = perr("string not terminated")
		return ""
	}
	s := string(c.b[:i])
	c.b = c.b[i+1:]
	return s
}

func (c *cursor) done() error {
	if c.err == nil && len(c.b) != 0 {
		c.err = perr("trailing bytes in message")
	}
	return c.err
}

// Query parses a simple Query message body.
func Query(body []byte) (string, error) {
	c := cursor{b: body}
	s := c.str()
	return s, c.done()
}

// Parse parses a Parse message body.
func Parse(body []byte) (name, sql string, err error) {
	c := cursor{b: body}
	name, sql = c.str(), c.str()
	n := c.i16()
	if n < 0 {
		return "", "", perr("negative parameter count")
	}
	c.take(4 * n)
	return name, sql, c.done()
}

// Bind is a parsed Bind message.
type Bind struct {
	Portal, Statement string
	Params            [][]byte // nil means SQL NULL
}

// ParseBind parses a Bind message body.
func ParseBind(body []byte) (Bind, error) {
	c := cursor{b: body}
	b := Bind{Portal: c.str(), Statement: c.str()}
	nf := c.i16()
	if nf < 0 {
		return b, perr("negative format count")
	}
	c.take(2 * nf)
	np := c.i16()
	if np < 0 {
		return b, perr("negative parameter count")
	}
	for i := 0; i < np && c.err == nil; i++ {
		n := c.i32()
		if n == -1 {
			b.Params = append(b.Params, nil)
			continue
		}
		if n < -1 {
			return b, perr("bad parameter length %d", n)
		}
		b.Params = append(b.Params, c.take(n))
	}
	nr := c.i16()
	if nr < 0 {
		return b, perr("negative result format count")
	}
	c.take(2 * nr)
	return b, c.done()
}

// Execute parses an Execute message body.
func Execute(body []byte) (portal string, maxRows int, err error) {
	c := cursor{b: body}
	portal = c.str()
	maxRows = c.i32()
	return portal, maxRows, c.done()
}

// Target parses the body of Describe and Close: 'S' statement or 'P' portal.
func Target(body []byte) (kind byte, name string, err error) {
	c := cursor{b: body}
	k := c.take(1)
	name = c.str()
	if err := c.done(); err != nil {
		return 0, "", err
	}
	if k[0] != 'S' && k[0] != 'P' {
		return 0, "", perr("bad target kind %q", k[0])
	}
	return k[0], name, nil
}

// Columns splits a DataRow body. A nil column is SQL NULL.
func Columns(body []byte) ([][]byte, error) {
	c := cursor{b: body}
	n := c.i16()
	if n < 0 {
		return nil, perr("negative column count")
	}
	var out [][]byte
	for i := 0; i < n && c.err == nil; i++ {
		l := c.i32()
		if l == -1 {
			out = append(out, nil)
			continue
		}
		if b := c.take(l); b != nil {
			out = append(out, b)
		}
	}
	return out, c.done()
}

// DataRow renders each column of a DataRow body for humans and digests.
func DataRow(body []byte) ([]string, error) {
	cols, err := Columns(body)
	var out []string
	for _, c := range cols {
		out = append(out, Render(c))
	}
	return out, err
}

// Render shows a parameter or column. Text is shown as text, 2/4/8 byte binary as an integer,
// and anything else as hex.
func Render(b []byte) string {
	if b == nil {
		return "NULL"
	}
	if printable(b) {
		if len(b) > 200 {
			return string(b[:200]) + "..."
		}
		return string(b)
	}
	switch len(b) {
	case 1:
		return strconv.Itoa(int(b[0]))
	case 2:
		return strconv.Itoa(int(int16(binary.BigEndian.Uint16(b))))
	case 4:
		return strconv.Itoa(int(int32(binary.BigEndian.Uint32(b))))
	case 8:
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(b)), 10)
	}
	if len(b) > 64 {
		b = b[:64]
	}
	return "0x" + hex.EncodeToString(b)
}

func printable(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\t' {
			return false
		}
	}
	return true
}

// Fields parses the body of ErrorResponse and NoticeResponse.
func Fields(body []byte) (map[byte]string, error) {
	c := cursor{b: body}
	out := map[byte]string{}
	for {
		k := c.take(1)
		if c.err != nil {
			return nil, c.err
		}
		if k[0] == 0 {
			return out, c.done()
		}
		out[k[0]] = c.str()
		if c.err != nil {
			return nil, c.err
		}
	}
}

// ErrorMessage builds an ErrorResponse.
func ErrorMessage(severity, code, msg string) Message {
	var b bytes.Buffer
	for _, f := range []struct {
		k byte
		v string
	}{{'S', severity}, {'V', severity}, {'C', code}, {'M', msg}} {
		b.WriteByte(f.k)
		b.WriteString(f.v)
		b.WriteByte(0)
	}
	b.WriteByte(0)
	return Message{'E', b.Bytes()}
}

// CString reads a zero-terminated string body such as CommandComplete.
func CString(body []byte) string {
	c := cursor{b: body}
	return c.str()
}

// BackendPID reads the process id from BackendKeyData.
func BackendPID(body []byte) (int, error) {
	c := cursor{b: body}
	pid := c.i32()
	return pid, c.err
}

// AuthCode reads the request code of an Authentication message.
func AuthCode(body []byte) (int, error) {
	c := cursor{b: body}
	code := c.i32()
	return code, c.err
}
