package pgwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"testing"
	"testing/iotest"
)

func i16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) }
func i32(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }
func cat(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}
func z(s string) []byte { return append([]byte(s), 0) }

func startup(code int, body []byte) []byte {
	return cat(i32(len(body)+8), i32(code), body)
}

// Property: messages survive being split at any byte and sent back to back.
func TestMessagesRoundTripSplit(t *testing.T) {
	for seed := int64(0); seed < 200; seed++ {
		r := rand.New(rand.NewSource(seed))
		var want []Message
		var all []byte
		for i := 0; i < 1+r.Intn(6); i++ {
			m := Message{byte('A' + r.Intn(26)), make([]byte, r.Intn(50))}
			r.Read(m.Body)
			want = append(want, m)
			all = append(all, m.Encode()...)
		}
		rd := iotest.OneByteReader(bytes.NewReader(all))
		for i, w := range want {
			got, err := ReadMessage(rd)
			if err != nil || got.Type != w.Type || !bytes.Equal(got.Body, w.Body) {
				t.Fatalf("seed %d message %d: %v", seed, i, err)
			}
		}
		if _, err := ReadMessage(rd); err != io.EOF {
			t.Fatalf("want EOF, got %v", err)
		}
	}
}

func TestTruncatedMessage(t *testing.T) {
	full := Message{'Q', z("select 1")}.Encode()
	for i := 1; i < len(full); i++ {
		if _, err := ReadMessage(bytes.NewReader(full[:i])); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("prefix %d: %v", i, err)
		}
	}
}

func TestBadLengths(t *testing.T) {
	for _, n := range []int{0, 3, -1, MaxMessage + 1} {
		if _, err := ReadMessage(bytes.NewReader(append([]byte{'Q'}, i32(n)...))); !errors.Is(err, ErrProtocol) {
			t.Errorf("length %d: %v", n, err)
		}
	}
}

func TestStartup(t *testing.T) {
	s, err := ReadStartup(bytes.NewReader(startup(196608, cat(z("user"), z("u"), z("database"), z("d"), []byte{0}))))
	if err != nil || s.Params["database"] != "d" {
		t.Fatalf("%v %v", s, err)
	}
	for name, b := range map[string][]byte{
		"unterminated": startup(196608, []byte("user")),
		"trailing":     startup(196608, cat([]byte{0}, []byte("x"))),
		"duplicate":    startup(196608, cat(z("user"), z("a"), z("user"), z("b"), []byte{0})),
		"short":        cat(i32(4), i32(196608)),
		"huge":         cat(i32(99999), i32(196608)),
	} {
		if _, err := ReadStartup(bytes.NewReader(b)); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s, err := ReadStartup(bytes.NewReader(startup(CodeSSL, nil))); err != nil || s.Code != CodeSSL {
		t.Fatal(err)
	}
}

func TestBind(t *testing.T) {
	body := cat(z(""), z("s1"), i16(1), i16(1), i16(3), i32(4), i32(7), i32(-1), i32(2), []byte("hi"), i16(0))
	b, err := ParseBind(body)
	if err != nil || b.Statement != "s1" || len(b.Params) != 3 {
		t.Fatalf("%+v %v", b, err)
	}
	if Render(b.Params[0]) != "7" || Render(b.Params[1]) != "NULL" || Render(b.Params[2]) != "hi" {
		t.Fatalf("render: %q", b.Params)
	}
	for i := 0; i < len(body); i++ {
		if _, err := ParseBind(body[:i]); !errors.Is(err, ErrProtocol) {
			t.Fatalf("truncated bind %d accepted: %v", i, err)
		}
	}
	for name, bad := range map[string][]byte{
		"negative formats": cat(z(""), z(""), i16(-1)),
		"negative params":  cat(z(""), z(""), i16(0), i16(-1)),
		"bad param length": cat(z(""), z(""), i16(0), i16(1), i32(-5), i16(0)),
		"negative results": cat(z(""), z(""), i16(0), i16(0), i16(-1)),
		"trailing":         append(bytes.Clone(body), 1),
	} {
		if _, err := ParseBind(bad); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func TestSmallBodies(t *testing.T) {
	if n, s, err := Parse(cat(z("a"), z("select 1"), i16(1), i32(23))); err != nil || n != "a" || s != "select 1" {
		t.Fatal(n, s, err)
	}
	if _, _, err := Parse(cat(z("a"), z("b"), i16(-1))); !errors.Is(err, ErrProtocol) {
		t.Fatal("negative parameter count accepted")
	}
	if p, n, err := Execute(cat(z("p"), i32(3))); err != nil || p != "p" || n != 3 {
		t.Fatal(p, n, err)
	}
	if k, n, err := Target(cat([]byte("S"), z("x"))); err != nil || k != 'S' || n != "x" {
		t.Fatal(k, n, err)
	}
	if _, _, err := Target(cat([]byte("Q"), z("x"))); !errors.Is(err, ErrProtocol) {
		t.Fatal("bad target accepted")
	}
	row, err := DataRow(cat(i16(2), i32(1), []byte("v"), i32(-1)))
	if err != nil || row[0] != "v" || row[1] != "NULL" {
		t.Fatal(row, err)
	}
	f, err := Fields(ErrorMessage("ERROR", "0A000", "no").Body)
	if err != nil || f['C'] != "0A000" || f['M'] != "no" {
		t.Fatal(f, err)
	}
}

func FuzzMessages(f *testing.F) {
	f.Add(Message{'B', cat(z(""), z("s"), i16(0), i16(1), i32(1), []byte("a"), i16(0))}.Encode())
	f.Add(Message{'P', cat(z("a"), z("select"), i16(0))}.Encode())
	f.Add(startup(196608, cat(z("user"), z("u"), []byte{0})))
	f.Fuzz(func(t *testing.T, in []byte) {
		_, _ = ReadStartup(bytes.NewReader(in))
		m, err := ReadMessage(bytes.NewReader(in))
		if err != nil {
			return
		}
		if !bytes.HasPrefix(in, m.Encode()) {
			t.Fatal("encode does not reproduce the input")
		}
		_, _ = Query(m.Body)
		_, _, _ = Parse(m.Body)
		_, _ = ParseBind(m.Body)
		_, _, _ = Execute(m.Body)
		_, _, _ = Target(m.Body)
		_, _ = DataRow(m.Body)
		_, _ = Fields(m.Body)
		_ = CString(m.Body)
	})
}
