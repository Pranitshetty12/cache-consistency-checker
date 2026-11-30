package resp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"
)

func gen(r *rand.Rand, depth int) string {
	kinds := "+-:$_#,(!=N"
	if depth < 4 {
		kinds += "*~%"
	}
	word := func() string { return strings.Repeat("ab c", r.Intn(4)) }
	switch k := kinds[r.Intn(len(kinds))]; k {
	case '+', '-':
		return string(k) + word() + "\r\n"
	case ':':
		return fmt.Sprintf(":%d\r\n", r.Int63()-r.Int63())
	case ',':
		return fmt.Sprintf(",%g\r\n", r.NormFloat64())
	case '(':
		return fmt.Sprintf("(-%d\r\n", r.Int63())
	case '#':
		return "#t\r\n"
	case '_':
		return "_\r\n"
	case 'N':
		return "$-1\r\n"
	case '*', '~', '%':
		n := r.Intn(4)
		s := fmt.Sprintf("%c%d\r\n", k, n)
		if k == '%' {
			n *= 2
		}
		for i := 0; i < n; i++ {
			s += gen(r, depth+1)
		}
		return s
	default:
		b := make([]byte, r.Intn(20))
		r.Read(b)
		return fmt.Sprintf("%c%d\r\n%s\r\n", k, len(b), b)
	}
}

// Property: any valid stream parses to the same values however it is split, and Raw
// reproduces the input exactly.
func TestRoundTripPropertySplitAndPipelined(t *testing.T) {
	for seed := int64(0); seed < 300; seed++ {
		r := rand.New(rand.NewSource(seed))
		var all string
		n := 1 + r.Intn(5)
		for i := 0; i < n; i++ {
			all += gen(r, 0)
		}
		for name, src := range map[string]io.Reader{
			"whole":    strings.NewReader(all),
			"bytewise": iotest.OneByteReader(strings.NewReader(all)),
			"half":     iotest.HalfReader(strings.NewReader(all)),
		} {
			rd := NewReader(src)
			var got bytes.Buffer
			for i := 0; i < n; i++ {
				v, err := rd.ReadValue()
				if err != nil {
					t.Fatalf("seed %d %s: %v in %q", seed, name, err, all)
				}
				got.Write(v.Raw)
			}
			if got.String() != all {
				t.Fatalf("seed %d %s: raw differs", seed, name)
			}
			if _, err := rd.ReadValue(); err != io.EOF {
				t.Fatalf("seed %d: want EOF, got %v", seed, err)
			}
		}
	}
}

func TestTruncationNeverSucceeds(t *testing.T) {
	full := string(Command("SET", "k", "value"))
	for i := 1; i < len(full); i++ {
		_, _, err := NewReader(strings.NewReader(full[:i])).ReadCommand()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("prefix %d: got %v", i, err)
		}
	}
}

func TestMalformedRejected(t *testing.T) {
	for _, in := range []string{
		"PING\r\n", "*1\r\n:1\r\n", "*0\r\n", "*-1\r\n", "*1\r\n$-1\r\n", "$+3\r\nabc\r\n", "$3\r\nabcd\r\n",
		"$99999999\r\n", "*99999\r\n", "*-2\r\n", "\r\n", "+a\nb\r\n", "+a\rb\r\n", "#x\r\n", "_x\r\n",
		":1x\r\n", ",zz\r\n", "(1a\r\n", ">1\r\n+x\r\n", "|1\r\n+a\r\n+b\r\n", "@1\r\n", "!-1\r\n", "~-1\r\n",
		strings.Repeat("*1\r\n", 20), "$\r\n\r\n",
	} {
		if _, _, err := NewReader(strings.NewReader(in)).ReadCommand(); !errors.Is(err, ErrProtocol) {
			t.Errorf("%q: want protocol error, got %v", in, err)
		}
	}
	long := "+" + strings.Repeat("a", MaxLine+2)
	if _, err := NewReader(strings.NewReader(long)).ReadValue(); !errors.Is(err, ErrProtocol) {
		t.Errorf("long line: %v", err)
	}
}

func TestTotalSizeIsBounded(t *testing.T) {
	one := fmt.Sprintf("$%d\r\n%s\r\n", MaxBulk, strings.Repeat("a", MaxBulk))
	in := "*5\r\n" + strings.Repeat(one, 5)
	if _, err := NewReader(strings.NewReader(in)).ReadValue(); !errors.Is(err, ErrProtocol) {
		t.Fatalf("want protocol error, got %v", err)
	}
}

func TestErrorReplyStaysOneLine(t *testing.T) {
	if got := string(ErrorReply("ERR a\r\n+OK")); got != "-ERR a  +OK\r\n" {
		t.Fatalf("%q", got)
	}
}

func FuzzReadValue(f *testing.F) {
	f.Add(Command("SET", "a", "b"))
	f.Add([]byte("%1\r\n+a\r\n*2\r\n:1\r\n_\r\n"))
	f.Add([]byte("$-1\r\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		v, err := NewReader(bytes.NewReader(in)).ReadValue()
		if err != nil {
			return
		}
		if !bytes.HasPrefix(in, v.Raw) {
			t.Fatal("raw is not a prefix of the input")
		}
		v2, err := NewReader(bytes.NewReader(v.Raw)).ReadValue()
		if err != nil || v2.String() != v.String() {
			t.Fatalf("reparse differs: %v", err)
		}
	})
}
