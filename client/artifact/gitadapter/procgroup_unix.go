//go:build unix

package gitadapter

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts git in a new process group, so killProcessGroup
// also reaches the children git starts (for example pack-objects).
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup sends SIGKILL to git's whole process group.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// The group id equals git's pid because of Setpgid. A negative pid
	// addresses the group.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
