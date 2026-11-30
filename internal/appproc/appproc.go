// Package appproc runs the app under test: no shell, an explicit environment, a memory limit,
// and a guarantee that the process dies with the checker.
package appproc

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"time"
)

const maxOutput = 64 << 10

// Proc is a running app.
type Proc struct {
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
	out    tail
	limit  limiter
	killed sync.Once
}

// tail keeps the last part of the output.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > maxOutput {
		t.b = append([]byte(nil), t.b[len(t.b)-maxOutput:]...)
	}
	return len(p), nil
}

// Start runs argv with exactly the given environment.
func Start(argv, env []string, memoryMB int) (*Proc, error) {
	if len(argv) == 0 {
		return nil, errors.New("no app command")
	}
	if memoryMB < 16 {
		return nil, fmt.Errorf("memory limit %d MB is too small", memoryMB)
	}
	p := &Proc{cmd: exec.Command(argv[0], argv[1:]...), done: make(chan struct{})}
	p.cmd.Env = append([]string{}, env...)
	p.cmd.Stdout, p.cmd.Stderr = &p.out, &p.out
	p.cmd.WaitDelay = time.Second
	p.limit.prepare(p.cmd)
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the app: %w", err)
	}
	if err := p.limit.apply(p.cmd.Process.Pid, memoryMB); err != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		return nil, fmt.Errorf("limiting the app's memory: %w", err)
	}
	go func() {
		p.err = p.cmd.Wait()
		p.limit.release()
		close(p.done)
	}()
	return p, nil
}

// Done is closed when the process has exited.
func (p *Proc) Done() <-chan struct{} { return p.done }

// Err is the exit error, valid after Done.
func (p *Proc) Err() error { return p.err }

// Output returns the last part of stdout and stderr.
func (p *Proc) Output() string {
	p.out.mu.Lock()
	defer p.out.mu.Unlock()
	return string(p.out.b)
}

// Kill stops the process at once and waits for it.
func (p *Proc) Kill() {
	p.killed.Do(func() { p.limit.kill(p.cmd) })
	<-p.done
}

// WaitReady waits until the app accepts connections on addr.
func (p *Proc) WaitReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-p.done:
			return fmt.Errorf("the app exited before it was ready: %v\n%s", p.err, p.Output())
		case <-time.After(2 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the app did not listen on %s within %s", addr, timeout)
		}
	}
}

// FreeAddr picks a free loopback address.
func FreeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}
