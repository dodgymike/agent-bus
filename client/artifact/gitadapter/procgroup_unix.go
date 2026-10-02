//go:build unix

package gitadapter

import (
	"os/exec"
	"syscall"
)

// setProcessGroup starts git in a new session. The session has no
// controlling terminal, so git and every child it starts (credential
// helpers, ssh, pack-objects) cannot open the terminal device to prompt:
// the open fails with ENXIO (TUI-25). Setpgid alone kept the terminal and
// only stopped a background read with SIGTTIN.
//
// setsid also makes git the leader of a new process group whose id is its
// pid, so killProcessGroup still reaches the children. Setpgid must NOT be
// set as well: os/exec calls setpgid after setsid, and the kernel refuses
// it for a session leader (EPERM), so Start would fail.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// killProcessGroup sends SIGKILL to git's whole process group.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// The group id equals git's pid because setsid made git the group
	// leader. A negative pid addresses the group.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
