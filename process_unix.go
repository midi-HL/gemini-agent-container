//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Kill a command's process group on cancellation so ordinary shell children do
// not outlive a cancelled request or service shutdown.
func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func prepareCommandTree(cmd *exec.Cmd) (func() error, func(), error) {
	return func() error { return nil }, func() {}, nil
}
