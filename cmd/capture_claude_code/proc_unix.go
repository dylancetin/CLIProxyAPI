//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// prepareProcessGroup puts Claude Code (and script(1), when used) in its own
// process group so the whole tree can be stopped together.
func prepareProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
