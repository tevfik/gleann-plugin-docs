//go:build unix

package engine

import (
	"errors"
	"os/exec"
	"syscall"
)

// killTree makes the end of the command's context kill the whole process group
// of the child, not only the child itself.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// childCrashed reports that err is the end of a child by a fault of its own
// (abort, segmentation fault), not by a kill from outside such as the OOM killer.
func childCrashed(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	ws, ok := exit.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && (ws.Signal() == syscall.SIGABRT || ws.Signal() == syscall.SIGSEGV || ws.Signal() == syscall.SIGBUS)
}
