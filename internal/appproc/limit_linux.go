package appproc

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

type limiter struct{}

func (*limiter) prepare(c *exec.Cmd) {
	// Own process group so children die too, and death with the checker.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

func (*limiter) apply(pid, memoryMB int) error {
	// RLIMIT_DATA counts private writable memory. RLIMIT_AS would also count address space
	// that runtimes such as Go reserve but never use.
	n := uint64(memoryMB) << 20
	err := unix.Prlimit(pid, unix.RLIMIT_DATA, &unix.Rlimit{Cur: n, Max: n}, nil)
	if err == unix.ESRCH {
		return nil // already exited; WaitReady reports it
	}
	return err
}

func (*limiter) kill(c *exec.Cmd) {
	syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	c.Process.Kill()
}

func (*limiter) release() {}
