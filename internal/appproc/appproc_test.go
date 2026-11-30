package appproc

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the child process.
func TestMain(m *testing.M) {
	switch os.Getenv("CHILD") {
	case "":
		os.Exit(m.Run())
	case "env":
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "SYSTEMROOT=") { // Windows adds this one itself
				fmt.Println(e)
			}
		}
	case "hog":
		var keep [][]byte
		for i := 0; i < 4096; i++ {
			b := make([]byte, 1<<20)
			for j := range b {
				b[j] = 1
			}
			keep = append(keep, b)
		}
		fmt.Println("survived", len(keep))
	case "listen":
		l, err := net.Listen("tcp", os.Getenv("ADDR"))
		if err != nil {
			os.Exit(1)
		}
		fmt.Println(strings.Repeat("x", 2*maxOutput))
		l.Accept()
		time.Sleep(time.Minute)
	case "exit":
		os.Exit(3)
	}
	os.Exit(0)
}

func start(t *testing.T, mode string, extra ...string) *Proc {
	t.Helper()
	p, err := Start([]string{os.Args[0]}, append([]string{"CHILD=" + mode}, extra...), 256)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Kill)
	return p
}

func wait(t *testing.T, p *Proc) {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(30 * time.Second):
		t.Fatalf("did not exit; output: %.300s", p.Output())
	}
}

func TestEnvironmentIsExplicit(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leak")
	p := start(t, "env", "ONLY=this")
	wait(t, p)
	if got := strings.Fields(p.Output()); len(got) != 2 || got[0] != "CHILD=env" || got[1] != "ONLY=this" {
		t.Fatalf("child saw %q", got)
	}
}

func TestMemoryLimit(t *testing.T) {
	p := start(t, "hog")
	// On Windows the Go runtime can hang while reporting that it is out of memory, so accept
	// its message as well as an exit.
	for i := 0; i < 300 && !strings.Contains(p.Output(), "out of memory"); i++ {
		select {
		case <-p.Done():
			i = 300
		case <-time.After(100 * time.Millisecond):
		}
	}
	p.Kill()
	if out := p.Output(); !strings.Contains(out, "out of memory") || strings.Contains(out, "survived") {
		t.Fatalf("the limit did not stop the child: %.200s", out)
	}
}

func TestReadyAndKillAndOutputBound(t *testing.T) {
	addr, err := FreeAddr()
	if err != nil {
		t.Fatal(err)
	}
	p := start(t, "listen", "ADDR="+addr)
	if err := p.WaitReady(addr, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	p.Kill()
	if len(p.Output()) > maxOutput {
		t.Fatal("output not bounded")
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		c.Close()
		t.Fatal("still listening after Kill")
	}
}

func TestExitBeforeReady(t *testing.T) {
	p := start(t, "exit")
	if err := p.WaitReady("127.0.0.1:1", 10*time.Second); err == nil || !strings.Contains(err.Error(), "exited before") {
		t.Fatal(err)
	}
}

func TestBadArguments(t *testing.T) {
	if _, err := Start(nil, nil, 256); err == nil {
		t.Fatal("empty command accepted")
	}
	if _, err := Start([]string{"x"}, nil, 1); err == nil {
		t.Fatal("tiny limit accepted")
	}
	if _, err := Start([]string{"/no/such/program"}, nil, 256); err == nil {
		t.Fatal("missing program accepted")
	}
}
