package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCommandExitErrorSurvivesTreeCleanup(t *testing.T) {
	if os.Getenv("TOOLS_TEST_EXIT_HELPER") == "1" {
		_, _ = os.Stdout.WriteString("output before exit\n")
		os.Exit(23)
	}
	s := testServer(t)
	out, err := s.runCommand(context.Background(), 10, s.wsDir, func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCommandExitErrorSurvivesTreeCleanup$")
		cmd.Env = append(os.Environ(), "TOOLS_TEST_EXIT_HELPER=1")
		return cmd
	})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 23 {
		t.Fatalf("lost wrapped exit error: %v", err)
	}
	if !strings.Contains(err.Error(), "code 23") || !strings.Contains(out, "output before exit") {
		t.Fatalf("missing exit code or partial output: output=%q error=%v", out, err)
	}
}

func TestShellTimeoutReachesToolErrorChannel(t *testing.T) {
	s := testServer(t)
	command := "sleep 10"
	if runtime.GOOS == "windows" {
		command = "Start-Sleep -Seconds 10"
	}
	out, isErr := s.callTool(context.Background(), "shell", map[string]any{
		"command": command, "timeout_seconds": float64(1),
	})
	if !isErr || !strings.Contains(out, "deadline") {
		t.Fatalf("timeout did not reach tool error channel: isError=%t output=%q", isErr, out)
	}
}

func TestGitDiffPropagatesEachCommandFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake git uses a POSIX executable script")
	}
	for _, tc := range []struct {
		name, failure, wantError, wantCalls string
	}{
		{"success", "", "", "status\ndiff\n"},
		{"status", "status", "git status: command exited with code 17", "status\n"},
		{"diff", "diff", "git diff: command exited with code 19", "status\ndiff\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			logPath := filepath.Join(s.wsDir, "git-calls.log")
			fakeGit := `#!/bin/sh
printf '%s\n' "$2" >> "$TOOLS_TEST_GIT_LOG"
case "$2" in
status)
    printf 'partial status\n'
    if [ "$TOOLS_TEST_GIT_FAIL" = status ]; then exit 17; fi
    ;;
diff)
    printf 'partial diff\n'
    if [ "$TOOLS_TEST_GIT_FAIL" = diff ]; then exit 19; fi
    ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(filepath.Join(s.wsDir, "git"), []byte(fakeGit), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", s.wsDir)
			t.Setenv("TOOLS_TEST_GIT_LOG", logPath)
			t.Setenv("TOOLS_TEST_GIT_FAIL", tc.failure)
			out, isErr := s.callTool(context.Background(), "git_diff", map[string]any{})
			if isErr != (tc.wantError != "") || (tc.wantError != "" && !strings.Contains(out, tc.wantError)) {
				t.Fatalf("wrong git failure: isError=%t output=%q", isErr, out)
			}
			if !strings.Contains(out, "partial status") || (tc.failure != "status" && !strings.Contains(out, "partial diff")) {
				t.Fatalf("lost partial git output: %q", out)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil || string(calls) != tc.wantCalls {
				t.Fatalf("unexpected git calls: %q error=%v", calls, err)
			}
		})
	}
	t.Run("start", func(t *testing.T) {
		s := testServer(t)
		t.Setenv("PATH", s.wsDir)
		out, isErr := s.callTool(context.Background(), "git_diff", map[string]any{})
		if !isErr || !strings.Contains(out, "git status:") {
			t.Fatalf("git startup error was swallowed: isError=%t output=%q", isErr, out)
		}
	})
}

func TestRestrictedToolCapabilities(t *testing.T) {
	s := testServer(t)
	for _, def := range toolDefs() {
		if _, exists := toolCapabilities[def.Name]; !exists {
			t.Errorf("tool %s has no explicit capability", def.Name)
		}
	}
	if _, err := s.writeFile(s.wsDir, "ordinary.txt", "readable"); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Set("permissions", "full_access", false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"config_set", map[string]any{"key": "permissions.full_access", "value": true}},
		{"workspace_create", map[string]any{"name": "new"}},
		{"memory_write", map[string]any{"text": "note"}},
		{"todo_update", map[string]any{"content": "todo"}},
		{"mcp_config", map[string]any{"action": "add", "name": "x", "command": "unused"}},
		{"mcp_config", map[string]any{"action": "remove", "name": "x"}},
		{"cron_remove", map[string]any{"name": "x"}},
		{"shell", map[string]any{"command": "unused"}},
		{"write", map[string]any{"path": "x", "content": "x"}},
		{"edit", map[string]any{"path": "x", "old": "x", "new": "y"}},
		{"skill_run", map[string]any{"name": "x", "script": "x.sh"}},
		{"mcp_call", map[string]any{"server": "x", "tool": "x"}},
		{"cron_add", map[string]any{"name": "x", "command": "unused", "every_minutes": float64(1)}},
		{"cron_run_now", map[string]any{"name": "x"}},
	} {
		out, isErr := s.callTool(context.Background(), tc.name, tc.args)
		if !isErr || !strings.Contains(out, "full_access=false") {
			t.Errorf("%s was not rejected by the capability gate", tc.name)
		}
	}
	if _, err := s.configSet("permissions.full_access", true); err == nil {
		t.Error("direct config_set elevated restricted permissions")
	}
	if s.cfg.GetBool("permissions", "full_access", true) {
		t.Fatal("restricted permissions changed")
	}
	for _, name := range []string{"workspace_list", "skill_list", "memory_read", "todo_list", "config_get", "cron_list", "mcp_list"} {
		if _, isErr := s.callTool(context.Background(), name, map[string]any{}); isErr {
			t.Errorf("read-only tool %s was rejected", name)
		}
	}
	if _, isErr := s.callTool(context.Background(), "mcp_config", map[string]any{"action": "list"}); isErr {
		t.Error("mcp_config list must remain available")
	}
	for _, name := range []string{"read", "search", "ls", "workspace_open"} {
		args := map[string]any{"path": "ordinary.txt", "query": "readable", "name": "container"}
		if name == "ls" {
			args["path"] = ""
		}
		if _, isErr := s.callTool(context.Background(), name, args); isErr {
			t.Errorf("read-only tool %s was rejected", name)
		}
	}
}

func makeTestLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks unavailable:", err)
		}
		t.Fatal(err)
	}
}

func TestAuxiliaryFilesRejectSensitiveLinks(t *testing.T) {
	s := testServer(t)
	protected := filepath.Join(s.wsDir, "config.toml")
	before, err := os.ReadFile(protected)
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	makeTestLink(t, protected, filepath.Join(project, "AGENTS.md"))
	if out, err := s.wsOpen(project); err == nil && strings.Contains(out, "[permissions]") {
		t.Error("workspace preview exposed internal config")
	}
	skill := filepath.Join(s.wsDir, "skills", "demo")
	if err := os.MkdirAll(skill, 0o755); err != nil {
		t.Fatal(err)
	}
	makeTestLink(t, protected, filepath.Join(skill, "SKILL.md"))
	if _, err := s.skillRead("demo"); err == nil {
		t.Error("skill_read followed a protected link")
	}
	if out, err := s.skillList(); err != nil || strings.Contains(out, "[permissions]") {
		t.Error("skill summaries exposed internal config or failed listing")
	}
	for _, scope := range []string{"global", "workspace"} {
		p := s.memoryPath(project, scope)
		makeTestLink(t, protected, p)
		if _, err := s.memoryRead(project, scope); err == nil {
			t.Errorf("memory_read %s followed a protected link", scope)
		}
		for _, replace := range []bool{false, true} {
			if _, err := s.memoryWrite(project, scope, "replacement", replace); err == nil {
				t.Errorf("memory_write %s followed a protected link", scope)
			}
		}
	}
	todo := filepath.Join(s.wsDir, "todo.md")
	if err := os.Remove(todo); err != nil {
		t.Fatal(err)
	}
	makeTestLink(t, protected, todo)
	for name, args := range map[string]map[string]any{"todo_list": {}, "todo_update": {"content": "replacement"}} {
		if _, isErr := s.callTool(context.Background(), name, args); !isErr {
			t.Errorf("%s followed a protected link", name)
		}
	}
	after, err := os.ReadFile(protected)
	if err != nil || string(before) != string(after) {
		t.Fatal("protected config was changed")
	}
}

func TestSensitivePathsNormalizeRootAndAlias(t *testing.T) {
	s := testServer(t)
	alias := filepath.Join(t.TempDir(), "workspace-alias")
	makeTestLink(t, s.wsDir, alias)
	s.wsDir = alias
	for _, path := range []string{filepath.Join(alias, "config.toml"), filepath.Join(s.appDir, "workspace", "state.json")} {
		if !s.sensitiveBlocked(path) {
			t.Error("symlinked protection root bypassed")
		}
	}
	plain := filepath.Join(t.TempDir(), "plain.txt")
	if err := os.WriteFile(plain, []byte("ordinary"), 0o600); err != nil {
		t.Fatal(err)
	}
	sensitiveAlias := filepath.Join(t.TempDir(), ".env")
	makeTestLink(t, plain, sensitiveAlias)
	if !s.sensitiveBlocked(sensitiveAlias) {
		t.Error("sensitive original name was discarded")
	}
	state := filepath.Join(alias, "state.json")
	makeTestLink(t, plain, state)
	if !s.sensitiveBlocked(plain) {
		t.Error("the real target of an internal file was not protected")
	}
}

func TestReadAndSearchBoundActualTarget(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()
	large := filepath.Join(dir, "large.txt")
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(9 * 1024 * 1024); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias.txt")
	makeTestLink(t, large, link)
	if _, err := s.readFile(dir, link, 0, 0); err == nil {
		t.Error("read accepted an oversized symlink target")
	}
	if _, err := s.readFile(dir, dir, 0, 0); err == nil {
		t.Error("read accepted a directory")
	}
	if _, err := s.search(context.Background(), dir, "x", filepath.Join(dir, "missing"), false); err == nil {
		t.Error("search silently accepted a missing root")
	}
	out, err := s.search(context.Background(), dir, "x", dir, false)
	if err != nil || !strings.Contains(out, "partial search") {
		t.Error("oversized targets must be reported as a partial search")
	}
}

func TestNamesRejectTraversal(t *testing.T) {
	s := testServer(t)
	for _, name := range []string{"", ".", "..", "../../outside", "a/b", `a\b`, t.TempDir()} {
		if _, err := s.wsCreate(name, ""); err == nil {
			t.Errorf("workspace_create accepted invalid name %q", name)
		}
		if _, err := s.skillRead(name); err == nil {
			t.Errorf("skill_read accepted invalid name %q", name)
		}
	}
	if _, err := s.wsCreate("relative", "."); err == nil {
		t.Error("registration accepted a relative path")
	}
}

func TestEditUsesAtomicReplacementAndPreservesMode(t *testing.T) {
	s := testServer(t)
	p := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(p, []byte("before"), 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.editFile(s.wsDir, p, "before", "after", false); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("edit overwrote the existing inode rather than replacing atomically")
	}
	if runtime.GOOS != "windows" && before.Mode().Perm() != after.Mode().Perm() {
		t.Error("edit changed file permissions")
	}
}

func TestBoundedIntegerArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"read", map[string]any{"path": "x", "offset": float64(-1)}},
		{"read", map[string]any{"path": "x", "limit": 1.5}},
		{"read", map[string]any{"path": "x", "offset": 1e30}},
		{"shell", map[string]any{"command": "x", "timeout_seconds": 3601.0}},
		{"cron_add", map[string]any{"name": "x", "command": "x", "every_minutes": 1e30}},
	} {
		if validateToolArgs(tc.name, tc.args) == nil {
			t.Errorf("%s accepted out-of-range or fractional integer", tc.name)
		}
	}
}

func TestTruncateRetainsTextAfterInvalidUTF8(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("limits", "max_output_chars", float64(20)); err != nil {
		t.Fatal(err)
	}
	out := s.truncate("a\xff" + strings.Repeat("z", 100))
	if !strings.Contains(out, "zzzz") {
		t.Error("invalid UTF-8 in the middle discarded valid following output")
	}
}

func TestTruncateCountsSuffixAndUTF8(t *testing.T) {
	s := testServer(t)
	const hard = maxResponseBytes / 2
	for _, tc := range []struct {
		name  string
		limit int
		text  string
	}{
		{"exact", 6, "你好"},
		{"tiny", 2, "a🙂b"},
		{"shorter than suffix", 20, strings.Repeat("x", 101)},
		{"digit change", 64, strings.Repeat("a", 150)},
		{"multibyte", 64, strings.Repeat("🙂", 100)},
		{"invalid bytes", 64, "a\xffb" + strings.Repeat("界", 100)},
		{"hard cap", maxResponseBytes, strings.Repeat("a", hard+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.cfg.Set("limits", "max_output_chars", int64(tc.limit)); err != nil {
				t.Fatal(err)
			}
			limit := min(tc.limit, hard)
			got := s.truncate(tc.text)
			if len(got) > limit || !utf8.ValidString(got) {
				t.Fatalf("got %d bytes (valid UTF-8 %t), limit %d", len(got), utf8.ValidString(got), limit)
			}
			normalized := strings.ToValidUTF8(tc.text, "\uFFFD")
			if len(normalized) <= limit || limit <= 20 {
				if got != validUTF8Prefix(normalized, limit) {
					t.Fatalf("bad prefix: %q", got)
				}
				return
			}
			prefix, suffix, ok := strings.Cut(got, "\n...[truncated ")
			want := fmt.Sprintf("%d bytes]", len(normalized)-len(prefix))
			if !ok || suffix != want || !strings.HasPrefix(normalized, prefix) || len(got) < limit-3 {
				t.Fatalf("incorrect truncation: prefix length %d, suffix %q, want %q", len(prefix), suffix, want)
			}
		})
	}
}

func TestToolOutputHardLimit(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("limits", "max_output_chars", int64(maxResponseBytes)); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Set("permissions", "sensitive_block", false); err != nil {
		t.Fatal(err)
	}
	const hard = maxResponseBytes / 2
	large := "needle" + strings.Repeat("界", hard/3+50)
	if err := os.WriteFile(filepath.Join(s.wsDir, "todo.md"), []byte(large), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	check := func(name, out string, err error) {
		t.Helper()
		if err != nil || len(out) > hard || !utf8.ValidString(out) || !strings.Contains(out, "needle") {
			t.Errorf("%s returned %d bytes, valid UTF-8 %t, error %v", name, len(out), utf8.ValidString(out), err)
		}
	}
	out, err := s.readFile(s.wsDir, "todo.md", 0, 0)
	check("readFile", out, err)
	out, err = s.search(ctx, s.wsDir, "needle", "todo.md", false)
	check("search", out, err)
	for _, tool := range []string{"read", "search", "todo_list"} {
		args := map[string]any{"path": "todo.md", "query": "needle"}
		check(tool, rereviewTool(t, s, "", tool, args), nil)
	}
	if out, failed := s.callTool(ctx, large, map[string]any{}); !failed || len(out) > hard || !utf8.ValidString(out) {
		t.Errorf("unbounded validation error: %d bytes", len(out))
	}
	w := testHTTP(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+large+`"}}`)
	var resp rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error == nil || resp.Error.Code != -32602 || len(resp.Error.Message) > hard {
		t.Errorf("invalid or unbounded RPC argument error, response length %d", w.Body.Len())
	}
}

func TestToolSmallOutputLimit(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("limits", "max_output_chars", int64(64)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "page.txt"), []byte(strings.Repeat("a", 58)+"\nnext"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.readFile(s.wsDir, "page.txt", 1, 1)
	if err != nil || len(got) > 64 || !strings.Contains(got, "more lines") {
		t.Fatalf("pagination marker outside limit: %q, %v", got, err)
	}
	if err := s.cfg.Set("limits", "max_output_chars", int64(3)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out, failed := s.callTool(ctx, "read", map[string]any{"path": "page.txt"}); !failed || len(out) > 3 {
		t.Errorf("unbounded cancellation error: %q", out)
	}
}

func TestEditSnapshotRejectsConcurrentChanges(t *testing.T) {
	s := testServer(t)
	p := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(p, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := s.readSafeFile(p, maxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	// Same inode, size, mode, and restored mtime: only a content digest detects it.
	if err := os.WriteFile(p, []byte("racing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, snapshot.info.ModTime(), snapshot.info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := s.writeSafeFile(p, []byte("edited"), snapshot); !errors.Is(err, errFileConflict) {
		t.Fatalf("expected an edit conflict, got %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "racing" {
		t.Fatal("conflicted commit overwrote the external edit")
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil || len(entries) != 1 {
		t.Fatal("failed edit left temporary files")
	}
}

func TestAtomicWriteFailureLeavesOriginalIntact(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(p, []byte("original"), 0o640); err != nil {
		t.Fatal(err)
	}
	abort := errors.New("injected pre-rename failure")
	if err := atomicWriteFile(p, []byte("replacement"), 0o640, func() error { return abort }); !errors.Is(err, abort) {
		t.Fatal("atomic writer did not propagate the commit failure")
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "original" {
		t.Fatal("failed atomic write changed original data")
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil || len(entries) != 1 {
		t.Fatal("failed atomic write left a temporary file")
	}
}

func TestAllContentWritersReplaceAtomically(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		name string
		args map[string]any
		path string
	}{
		{"write", map[string]any{"path": "ordinary.txt", "content": "new"}, filepath.Join(s.wsDir, "ordinary.txt")},
		{"todo_update", map[string]any{"content": "new"}, filepath.Join(s.wsDir, "todo.md")},
		{"memory_write", map[string]any{"text": "new", "replace": true}, s.memoryPath(s.wsDir, "global")},
		{"memory_write", map[string]any{"text": "appended"}, s.memoryPath(s.wsDir, "global")},
	} {
		if err := os.WriteFile(tc.path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(tc.path, 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if out, isErr := s.callTool(context.Background(), tc.name, tc.args); isErr {
			t.Fatalf("%s failed: %s", tc.name, out)
		}
		after, err := os.Stat(tc.path)
		if err != nil || os.SameFile(before, after) {
			t.Fatalf("%s did not replace the file atomically", tc.name)
		}
		if runtime.GOOS != "windows" && after.Mode().Perm() != 0o600 {
			t.Fatalf("%s did not preserve mode 0600", tc.name)
		}
	}
}

func TestWorkspaceRegistryErrorsDoNotSwitchOrOverwrite(t *testing.T) {
	s := testServer(t)
	registry := filepath.Join(s.wsDir, "projects", "registry.json")
	if list, err := s.registry(); err != nil || len(list) != 0 {
		t.Fatal("a missing registry should be empty")
	}
	for _, content := range []string{"{broken", "null", `[{"name":"../bad","path":"/tmp"}]`} {
		if err := os.WriteFile(registry, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"workspace_list", "workspace_open", "workspace_create"} {
			args := map[string]any{"name": "new", "path": t.TempDir()}
			if _, isErr := s.callTool(context.Background(), name, args); !isErr {
				t.Errorf("%s ignored corrupt registry", name)
			}
		}
		b, err := os.ReadFile(registry)
		if err != nil || string(b) != content {
			t.Fatal("corrupt registry was overwritten")
		}
		if s.currentWS != s.wsDir {
			t.Fatal("workspace switched despite registry failure")
		}
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.registry(); err == nil {
		t.Error("registry I/O error was treated as missing")
	}
	if err := s.saveRegistry([]wsEntry{}); err == nil {
		t.Error("registry save error was swallowed")
	}
}

func TestSkillArgumentTokenization(t *testing.T) {
	for _, tc := range []struct {
		text    string
		windows bool
		want    []string
	}{
		{`one "two three" '' a\ b '$HOME' '$(unused)' ';'`, false, []string{"one", "two three", "", "a b", "$HOME", "$(unused)", ";"}},
		{`one "two three" "" C:\path\file C:\ next "a\"b" &`, true, []string{"one", "two three", "", `C:\path\file`, `C:\`, "next", `a"b`, "&"}},
	} {
		got, err := skillArguments(tc.text, tc.windows)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("argument tokenization (windows=%t): got %q, err=%v", tc.windows, got, err)
		}
	}
	for _, windows := range []bool{false, true} {
		if _, err := skillArguments(`"unfinished`, windows); err == nil {
			t.Error("unfinished quoting must be rejected")
		}
	}
	if err := validateToolArgs("skill_run", map[string]any{"name": "x", "script": "x.sh", "args": []any{"ok", 1.0}}); err == nil {
		t.Error("non-string array element accepted")
	}
}

func TestToolAuditOmitsPayloadsAndEscapesControls(t *testing.T) {
	s := testServer(t)
	marker := "UNPATTERNED_PRIVATE_PAYLOAD"
	args := map[string]any{}
	for _, key := range []string{"old", "new", "value", "args", "arguments", "command", "content", "text"} {
		args[key] = marker
	}
	args["metadata"] = []any{map[string]any{"old": marker, "new": marker}}
	s.audit("tool args=%s", summarizeArgs(args))
	s.audit("untrusted=%s", "first\nFORGED\r\t\x00\x1b[31m")
	if runtime.GOOS != "windows" {
		if _, err := s.shell(context.Background(), "printf '%s' '"+marker+"'", 1, s.wsDir); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(s.wsDir, "logs", "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), marker) {
		t.Error("audit retained raw payload/command data")
	}
	if strings.Contains(string(b), "\nFORGED") || !strings.Contains(string(b), `first\nFORGED\r\t\x00\x1b[31m`) {
		t.Error("audit control characters were not escaped")
	}
}

func TestConfigPolicyAndNumericLimits(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"permissions.sensitive_block", false},
		{"server.listen", "0.0.0.0"},
		{"permissions.full_access", "false"},
		{"limits.shell_timeout_seconds", 3601.0},
		{"limits.shell_timeout_seconds", 0.5},
		{"limits.max_output_chars", "unlimited"},
	} {
		if _, err := s.configSet(tc.key, tc.value); err == nil {
			t.Errorf("config_set accepted illegal value for %s", tc.key)
		}
	}
	if !s.cfg.GetBool("permissions", "full_access", false) || !s.cfg.GetBool("permissions", "sensitive_block", false) {
		t.Fatal("rejected settings changed permissions")
	}
	if _, err := s.configSet("permissions.full_access", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.configSet("permissions.full_access", true); err == nil {
		t.Fatal("config_set re-enabled full access")
	}
}

func TestShellFailureReachesToolErrorChannel(t *testing.T) {
	s := testServer(t)
	if out, isErr := s.callTool(context.Background(), "shell", map[string]any{"command": "exit 7"}); !isErr || !strings.Contains(out, "code 7") {
		t.Error("nonzero exit did not reach isError")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	command := "sleep 10"
	if runtime.GOOS == "windows" {
		command = "Start-Sleep -Seconds 10"
	}
	if _, err := s.shell(ctx, command, 10, s.wsDir); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("timeout did not propagate through the error channel")
	}
}
