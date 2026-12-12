//go:build !unix && !windows

package main

import "os/exec"

// Platforms without Unix process groups or Windows tree termination retain
// exec.CommandContext's immediate-child cancellation.
func configureCommand(cmd *exec.Cmd) {}

func prepareCommandTree(cmd *exec.Cmd) (func() error, func(), error) {
	return func() error { return nil }, func() {}, nil
}
