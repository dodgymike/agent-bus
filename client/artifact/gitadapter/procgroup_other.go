//go:build !unix

package gitadapter

import "os/exec"

// setProcessGroup is a no-op where process groups are not available.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills git only. On these platforms a child of git that
// outlives it can delay Wait until the child exits.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
