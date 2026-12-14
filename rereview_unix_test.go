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
	"time"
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

func TestStartScriptPIDIdentity(t *testing.T) {
	if os.Getenv("GO_WANT_PID_HELPER") == "1" {
		time.Sleep(time.Minute)
		return
	}
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("requires procfs executable identity")
	}
	script, err := os.ReadFile("start.sh")
	if err != nil {
		t.Fatal(err)
	}
	// A renamed uutils sleep dispatches to "test" for this filename and
	// exits immediately. Run a private copy of this test executable instead.
	binary, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const name = "gemini-agent-linux-test"
	if err := os.WriteFile(filepath.Join(dir, name), binary, 0o700); err != nil {
		t.Fatal(err)
	}
	running := exec.Command("./"+name, "-test.run=^TestStartScriptPIDIdentity$")
	running.Env = append(os.Environ(), "GO_WANT_PID_HELPER=1")
	running.Dir = dir
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = running.Process.Kill()
		_ = running.Wait()
	}()
	livePID := strconv.Itoa(running.Process.Pid)
	for _, tc := range []struct {
		name, dir, pid string
		replace        bool
	}{
		{"this install", dir, livePID, false},
		{"other install with same binary name", t.TempDir(), livePID, false},
		{"unrelated process", t.TempDir(), strconv.Itoa(os.Getpid()), false},
		{"process group", t.TempDir(), "0", false},
		{"this install after replacement", dir, livePID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(tc.dir, "start.sh"), script, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tc.dir, "gemini-agent.pid"), []byte(tc.pid+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.replace {
				// Linux now reports the old executable with a " (deleted)" suffix.
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.dir != dir || tc.replace {
				// A predictable exit code proves that the launch was attempted.
				if err := os.WriteFile(filepath.Join(tc.dir, name), []byte("#!/bin/sh\nexit 17\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "./start.sh")
			cmd.Dir = tc.dir
			out, err := cmd.CombinedOutput()
			if tc.dir == dir {
				if err != nil || strings.TrimSpace(string(out)) != "already running pid "+livePID {
					t.Fatalf("existing agent not recognized: %q, %v", out, err)
				}
			} else if cmd.ProcessState.ExitCode() != 17 || !strings.Contains(string(out), "agent failed to start") {
				t.Fatalf("stale PID blocked launch: %q, %v", out, err)
			}
		})
	}
}

func TestStartScriptProcFallback(t *testing.T) {
	script, err := os.ReadFile("start.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Use a temporary proc tree so both fallback paths run on Linux.
	script = bytes.ReplaceAll(script, []byte("/proc/"), []byte("./proc/"))
	dir := t.TempDir()
	app := filepath.Join(dir, "app")
	pid := strconv.Itoa(os.Getpid())
	proc := filepath.Join(app, "proc", pid)
	if err := os.MkdirAll(proc, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "start.sh"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "gemini-agent.pid"), []byte(pid+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(app, "gemini-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 17\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The script must resolve its own directory even with a matching CDPATH entry.
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CDPATH", other)
	for _, tc := range []struct{ name, argv0 string }{
		{"unavailable", ""},
		{"cmdline", bin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.argv0 != "" {
				if err := os.WriteFile(filepath.Join(proc, "cmdline"), []byte(tc.argv0+"\x00--dir\x00"+app+"\x00"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "app/start.sh")
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "already running pid "+pid {
				t.Fatalf("fallback failed: %q, %v", out, err)
			}
		})
	}
}
