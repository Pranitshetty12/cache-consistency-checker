package proxy

import (
	"net"
	"testing"
	"time"
)

// A connection that is still being opened must count as busy, or a slow handshake would look
// like a request that waits inside the app.
func TestBusyWhileOpening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts but never answers
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p, err := NewRedis("127.0.0.1:0", ln.Addr().String(), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Busy(time.Second) {
		t.Fatal("busy before any connection")
	}
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if !p.Busy(time.Millisecond) {
		t.Fatal("an opening connection is not busy")
	}
	c.Close()
	p.CloseConns()
	time.Sleep(20 * time.Millisecond)
	if p.Busy(time.Millisecond) {
		t.Fatal("still busy after closing")
	}
}
