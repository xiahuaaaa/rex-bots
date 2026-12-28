//go:build unix

package agyacp

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup puts the subprocess into its own process group so
// Close() can terminate the full process tree (including grandchildren that
// inherited stdio descriptors) without affecting the parent process group.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminateProcessGroup kills the entire process group (-pgid) associated with
// cmd, falling back to cmd.Process.Kill() if group signalling fails.
func terminateProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		// Negative pid targets the entire process group led by pid (Setpgid: true).
		if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
			return
		}
	}
	_ = cmd.Process.Kill()
}
