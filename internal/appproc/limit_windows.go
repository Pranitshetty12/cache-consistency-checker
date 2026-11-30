package appproc

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// limiter puts the app in a job object, which limits memory and dies with the checker.
type limiter struct{ job windows.Handle }

func (*limiter) prepare(*exec.Cmd) {}

func (l *limiter) apply(pid, memoryMB int) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	l.job = job
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_JOB_MEMORY
	info.JobMemoryLimit = uintptr(memoryMB) << 20
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.AssignProcessToJobObject(job, h)
}

func (l *limiter) kill(c *exec.Cmd) {
	windows.TerminateJobObject(l.job, 1)
	c.Process.Kill()
}

func (l *limiter) release() {
	if l.job != 0 {
		windows.CloseHandle(l.job)
	}
}
