//go:build unix

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestRereviewStartScriptColdAndFailure(t *testing.T) {
	script, err := os.ReadFile("start.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, binary string
		ok           bool
	}{
		{"cold", "#!/bin/sh\nprintf 'cold-start fixture\\n'\nexec sleep 30\n", true},
		{"exit-failure", "#!/bin/sh\nprintf 'startup-failed fixture\\n' >&2\nexit 7\n", false},
		{"missing-binary", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "start.sh"), script, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.binary != "" {
				if err := os.WriteFile(filepath.Join(dir, "gemini-agent"), []byte(tc.binary), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "./start.sh")
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			pidFile := filepath.Join(dir, "gemini-agent.pid")
			pidBytes, pidErr := os.ReadFile(pidFile)
			if !tc.ok {
				if err == nil || strings.Contains(string(out), "started pid") || !os.IsNotExist(pidErr) {
					t.Fatalf("failed startup reported success: err=%v pidErr=%v", err, pidErr)
				}
				if tc.binary != "" {
					log, err := os.ReadFile(filepath.Join(dir, "workspace", "logs", "server.log"))
					if err != nil || !bytes.Contains(log, []byte("startup-failed")) {
						t.Fatal("startup failure output was not preserved")
					}
				}
				return
			}
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
			if parseErr == nil && pid > 1 {
				t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGTERM) })
			}
			if err != nil || pidErr != nil || parseErr != nil || pid <= 1 || syscall.Kill(pid, 0) != nil || !bytes.Contains(out, []byte("started pid")) {
				t.Fatalf("cold startup failed: commandErr=%v pidErr=%v", err, pidErr)
			}
			log, err := os.ReadFile(filepath.Join(dir, "workspace", "logs", "server.log"))
			if err != nil || !bytes.Contains(log, []byte("cold-start fixture")) {
				t.Fatal("binary did not execute after log redirection on a fresh installation")
			}
		})
	}
}
