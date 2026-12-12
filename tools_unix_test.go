//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFileToolsRejectFIFOAndDevicesWithoutBlocking(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "pipe-alias")
	makeTestLink(t, fifo, alias)
	done := make(chan error, 1)
	go func() {
		for _, p := range []string{fifo, alias, "/dev/zero"} {
			if _, err := s.readFile(dir, p, 0, 0); err == nil {
				done <- syscall.EINVAL
				return
			}
		}
		out, err := s.search(context.Background(), dir, "x", dir, false)
		if err == nil && !strings.Contains(out, "partial search: skipped 2") {
			err = syscall.EINVAL
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("special-file handling failed:", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("file tools blocked on a FIFO/device")
	}
}

func TestSkillRunPassesLiteralArgumentsWithoutShell(t *testing.T) {
	s := testServer(t)
	dir := filepath.Join(s.wsDir, "skills", "with space")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("#!/bin/sh\nfor arg; do printf '<%s>\\n' \"$arg\"; done\n")
	marker := filepath.Join(t.TempDir(), "injected")
	args := []string{"a b", "; touch " + marker, "$(touch " + marker + ")", ""}
	want := "<" + strings.Join(args, ">\n<") + ">\n"
	for _, script := range []string{"echo args.sh", "echo args.bin"} {
		if err := os.WriteFile(filepath.Join(dir, script), body, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, value := range []any{args, "'a b' '; touch " + marker + "' '$(touch " + marker + ")' ''"} {
			out, err := s.skillRun(context.Background(), "with space", script, value)
			if err != nil || out != want {
				t.Fatalf("script arguments were altered: %q, err=%v", out, err)
			}
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("skill args executed a shell injection")
	}
}

func TestShellTimeoutKillsDescendantProcessGroup(t *testing.T) {
	s := testServer(t)
	marker := filepath.Join(t.TempDir(), "orphaned")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := s.shell(ctx, "(sleep 0.4; : > '"+marker+"') & wait", 10, s.wsDir)
	if err == nil {
		t.Fatal("shell timeout was reported as success")
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a descendant survived timeout and wrote its marker")
	}
}

func TestShellTimeoutKillsChildrenAfterParentExits(t *testing.T) {
	s := testServer(t)
	marker := filepath.Join(t.TempDir(), "orphaned")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.shell(ctx, "(sleep 0.4; : > '"+marker+"') &", 10, s.wsDir)
	if err == nil {
		t.Fatal("shell timeout was reported as success")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("cancellation waited for inherited-pipe cleanup instead of killing the group")
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a descendant survived after its shell exited")
	}
}

func TestGitDiffPropagatesBothCommandFailures(t *testing.T) {
	s := testServer(t)
	bin := t.TempDir()
	// A local stand-in exercises command/error plumbing without invoking git.
	git := filepath.Join(bin, "git")
	t.Setenv("PATH", bin)
	for _, tc := range []struct {
		body, stage string
	}{
		{"#!/bin/sh\nexit 6\n", "git status"},
		{"#!/bin/sh\nif [ \"$2\" = status ]; then exit 0; fi\nexit 8\n", "git diff"},
	} {
		if err := os.WriteFile(git, []byte(tc.body), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := s.gitDiff(context.Background(), s.wsDir, ""); err == nil || !strings.Contains(err.Error(), tc.stage) {
			t.Errorf("%s failure was swallowed", tc.stage)
		}
	}
}
