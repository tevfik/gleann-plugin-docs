//go:build unix

package engine

import (
	"os/exec"
	"syscall"
)

// killTree makes the end of the command's context kill the whole process group
// of the child, not only the child itself.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
