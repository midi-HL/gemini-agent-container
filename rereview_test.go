package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func rereviewRequest(s *Server, session string, payload any) *httptest.ResponseRecorder {
	b, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+s.currentSecret(), bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	if session != "" {
		r.Header.Set("Mcp-Session-Id", session)
	}
	w := httptest.NewRecorder()
	s.httpServer("").Handler.ServeHTTP(w, r)
	return w
}

func rereviewInitialize(t *testing.T, s *Server) string {
	t.Helper()
	w := rereviewRequest(s, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26"}})
	if w.Code != http.StatusOK || w.Header().Get("Mcp-Session-Id") == "" {
		t.Fatalf("initialize must allocate an isolated HTTP session: status=%d, session present=%t", w.Code, w.Header().Get("Mcp-Session-Id") != "")
	}
	return w.Header().Get("Mcp-Session-Id")
}

func rereviewTool(t *testing.T, s *Server, session, name string, args map[string]any) string {
	t.Helper()
	w := rereviewRequest(s, session, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	var resp struct {
		Error  *rpcError `json:"error"`
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(w.Body.Bytes(), &resp) != nil || w.Code != http.StatusOK || resp.Error != nil || resp.Result.IsError || len(resp.Result.Content) != 1 {
		t.Fatalf("%s failed: status=%d body=%s", name, w.Code, w.Body.String())
	}
	return resp.Result.Content[0].Text
}

func TestRereviewHTTPSessionWorkspaceIsolation(t *testing.T) {
	s := testServer(t)
	a, b := rereviewInitialize(t, s), rereviewInitialize(t, s)
	if a == b {
		t.Fatal("clients received the same session")
	}
	for _, tc := range []struct{ session, text string }{{a, "client-A"}, {b, "client-B"}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		rereviewTool(t, s, tc.session, "workspace_open", map[string]any{"name": dir})
	}
	for _, tc := range []struct{ session, text string }{{a, "client-A"}, {b, "client-B"}, {a, "client-A"}} {
		out := rereviewTool(t, s, tc.session, "read", map[string]any{"path": "marker.txt"})
		if !strings.Contains(out, tc.text) {
			t.Fatalf("client used another workspace: %q", out)
		}
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "marker.txt"), []byte("stateless-root"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := rereviewTool(t, s, "", "read", map[string]any{"path": "marker.txt"}); !strings.Contains(out, "stateless-root") {
		t.Fatal("a stateless request inherited another client's workspace")
	}
}

func TestRereviewRestrictedGitDiffCannotExecute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	s := testServer(t)
	bin := t.TempDir()
	marker := filepath.Join(bin, "executed")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fmt.Sprintf("#!/bin/sh\nprintf executed > %q\n", marker)), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := s.cfg.Set("permissions", "full_access", false); err != nil {
		t.Fatal(err)
	}
	out, isErr := s.callTool(context.Background(), "git_diff", map[string]any{"path": s.wsDir})
	if !isErr || !strings.Contains(out, "full_access=false") {
		t.Errorf("restricted git_diff still launches a process: isError=%t", isErr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("restricted git_diff executed a program (real git can execute repository-configured helpers)")
	}
}

func TestRereviewRestrictedMCPToolsCannotExecute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command fixture")
	}
	s := testServer(t)
	marker := filepath.Join(t.TempDir(), "executed")
	_, err := s.relay.Config("add", map[string]any{"name": "fixture", "command": "/bin/sh", "args": []string{"-c", fmt.Sprintf("printf executed > %q", marker)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Set("permissions", "full_access", false); err != nil {
		t.Fatal(err)
	}
	out, isErr := s.callTool(s.baseContext(), "mcp_tools", map[string]any{"server": "fixture"})
	if !isErr || !strings.Contains(out, "full_access=false") {
		t.Error("restricted mcp_tools reached external MCP initialization")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("restricted mcp_tools started the configured stdio program")
	}
}

func TestRereviewFileOutputBudgets(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("limits", "max_output_chars", float64(128)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "many-lines.txt"), bytes.Repeat([]byte("needle\n"), 10000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "long-line.txt"), []byte("needle"+strings.Repeat("x", 700000)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("read", func(t *testing.T) {
		out, err := s.readFile(s.wsDir, "many-lines.txt", 0, 0)
		if err != nil || len(out) > 512 || !strings.Contains(out, "truncated") {
			t.Fatalf("read expanded the file before dispatch truncation: bytes=%d err=%v", len(out), err)
		}
	})
	t.Run("search", func(t *testing.T) {
		out, err := s.search(context.Background(), s.wsDir, "needle", "long-line.txt", false)
		if err != nil || len(out) > 512 || !strings.Contains(out, "partial search") {
			t.Fatalf("search retained an unbounded matching line: bytes=%d err=%v", len(out), err)
		}
	})
}

func TestRereviewHTTPSessionScopesAndLimits(t *testing.T) {
	s := testServer(t)
	a, b := rereviewInitialize(t, s), rereviewInitialize(t, s)
	s.mu.Lock()
	clientA, clientB := s.clients[a], s.clients[b]
	s.mu.Unlock()
	ctxA := context.WithValue(s.baseContext(), httpWorkspaceKey{}, clientA)
	ctxB := context.WithValue(s.baseContext(), httpWorkspaceKey{}, clientB)
	active, cancel := context.WithCancel(s.baseContext())
	defer cancel()
	id := json.RawMessage(`"same-id"`)
	s.active[requestIDKey(ctxA, id)] = cancel
	defer delete(s.active, requestIDKey(ctxA, id))
	if resp := s.handleRPC(ctxB, rpcRequest{JSONRPC: "2.0", ID: id, Method: "ping"}); resp.Error != nil {
		t.Fatal("another session's request ID collided")
	}
	notification := rpcRequest{JSONRPC: "2.0", Method: "notifications/cancelled", Params: json.RawMessage(`{"requestId":"same-id"}`)}
	s.handleRPC(ctxB, notification)
	if active.Err() != nil {
		t.Fatal("another session cancelled the request")
	}
	s.handleRPC(ctxA, notification)
	if active.Err() == nil {
		t.Fatal("same-session cancellation failed")
	}
	for _, session := range []string{"malformed", strings.Repeat("f", 48)} {
		w := rereviewRequest(s, session, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
		if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound {
			t.Fatal("invalid/unknown session was accepted")
		}
	}
	s.mu.Lock()
	for len(s.clients) < maxHTTPSessions {
		key := fmt.Sprintf("%048x", len(s.clients))
		s.clients[key] = &httpWorkspace{id: key, workspace: s.wsDir, lastUsed: time.Now()}
	}
	s.mu.Unlock()
	init := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26"}}
	if w := rereviewRequest(s, "", init); w.Code != http.StatusServiceUnavailable {
		t.Fatal("session allocation exceeded its fixed bound")
	}
	s.mu.Lock()
	clientB.lastUsed = time.Now().Add(-httpSessionIdle - time.Second)
	s.mu.Unlock()
	if w := rereviewRequest(s, "", init); w.Code != http.StatusOK {
		t.Fatal("expired sessions were not reclaimed")
	}
	r := httptest.NewRequest(http.MethodDelete, "http://localhost/mcp/"+s.currentSecret(), nil)
	r.Header.Set("Mcp-Session-Id", a)
	w := httptest.NewRecorder()
	s.httpServer("").Handler.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatal("explicit session deletion failed")
	}
	if clientA.ctx.Err() == nil {
		t.Fatal("deleting a session did not cancel its execution context")
	}
	if w := rereviewRequest(s, a, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}); w.Code != http.StatusNotFound {
		t.Fatal("deleted session was reused")
	}
}

func TestRereviewConcurrentHTTPSessionWorkspaces(t *testing.T) {
	s := testServer(t)
	for _, text := range []string{"workspace-A", "workspace-B"} {
		session := rereviewInitialize(t, s)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		rereviewTool(t, s, session, "workspace_open", map[string]any{"name": dir})
		t.Run(text, func(t *testing.T) {
			t.Parallel()
			for i := 0; i < 20; i++ {
				if out := rereviewTool(t, s, session, "read", map[string]any{"path": "marker.txt"}); !strings.Contains(out, text) {
					t.Fatal("concurrent clients crossed workspace boundaries")
				}
			}
		})
	}
}

func TestRereviewAuditExecAndTruncationBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command fixture")
	}
	s := testServer(t)
	if err := s.cfg.Set("permissions", "sensitive_block", false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.wsDir, "logs", "audit.log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	token := "ghp_" + strings.Repeat("Z", 32)
	out, isErr := s.callTool(s.baseContext(), "shell", map[string]any{"command": fmt.Sprintf(": %q %q", s.currentSecret(), token)})
	if isErr {
		t.Fatalf("synthetic shell fixture failed: %s", out)
	}
	s.audit("%s%s password=fixture-password", strings.Repeat("x", 16*1024-8), token)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{s.currentSecret(), token[:12], "fixture-password"} {
		if bytes.Contains(b, []byte(value)) {
			t.Fatal("audit leaked a synthetic credential or truncation prefix")
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("audit did not tighten an existing log at its write boundary")
	}
}

func TestRereviewAllToolArgumentContracts(t *testing.T) {
	s := testServer(t)
	values := map[string]any{"name": "valid", "server": "valid", "tool": "valid", "script": "run.sh", "action": "list", "text": "note", "content": "content", "key": "limits.max_output_chars", "value": float64(100), "path": "file.txt", "old": "old", "new": "new", "query": "query", "command": "true"}
	for _, def := range toolDefs() {
		base := map[string]any{}
		for _, required := range stringList(def.InputSchema["required"]) {
			base[required] = values[required]
		}
		if err := validateToolArgs(def.Name, base); err != nil {
			t.Fatalf("invalid fixture for %s: %v", def.Name, err)
		}
		check := func(t *testing.T, args map[string]any) {
			payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": def.Name, "arguments": args}})
			if err != nil {
				t.Fatal(err)
			}
			var resp rpcResponse
			if json.Unmarshal(s.processPayload(s.baseContext(), payload), &resp) != nil || resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatal("invalid arguments reached tool dispatch")
			}
		}
		clone := func() map[string]any {
			args := map[string]any{}
			for k, v := range base {
				args[k] = v
			}
			return args
		}
		for _, required := range stringList(def.InputSchema["required"]) {
			t.Run(def.Name+"/missing-"+required, func(t *testing.T) {
				args := clone()
				delete(args, required)
				check(t, args)
			})
		}
		for key, prop := range def.InputSchema["properties"].(map[string]any) {
			t.Run(def.Name+"/invalid-"+key, func(t *testing.T) {
				args := clone()
				args[key] = nil
				check(t, args)
				bad := any([]any{true})
				if typ, ok := prop.(map[string]any)["type"].(string); ok && typ != "string" {
					bad = "wrong-type"
				}
				args[key] = bad
				check(t, args)
			})
		}
	}
}

func TestRereviewAuxiliarySensitiveEntrypoints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture needs platform privileges")
	}
	s := testServer(t)
	protected := filepath.Join(s.wsDir, "config.toml")
	original, err := os.ReadFile(protected)
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	skill := filepath.Join(s.wsDir, "skills", "linked")
	if err := os.Mkdir(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(project, "AGENTS.md"), filepath.Join(project, "README.md"), filepath.Join(project, ".agent-memory.md"), filepath.Join(s.wsDir, "memory", "MEMORY.md"), filepath.Join(s.wsDir, "todo.md"), filepath.Join(skill, "SKILL.md"), filepath.Join(skill, "run.sh")} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(protected, path); err != nil {
			t.Fatal(err)
		}
	}
	preview := rereviewTool(t, s, "", "workspace_open", map[string]any{"name": project})
	if strings.Contains(preview, "[permissions]") || !strings.Contains(preview, "preview unavailable") {
		t.Fatal("workspace preview exposed a protected symlink")
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"skill_read", map[string]any{"name": "linked"}},
		{"skill_run", map[string]any{"name": "linked", "script": "run.sh"}},
		{"todo_list", map[string]any{}},
		{"todo_update", map[string]any{"content": "replacement"}},
		{"memory_read", map[string]any{}},
		{"memory_write", map[string]any{"text": "replacement", "replace": true}},
		{"memory_write", map[string]any{"text": "append"}},
		{"memory_read", map[string]any{"scope": "workspace"}},
		{"memory_write", map[string]any{"scope": "workspace", "text": "replacement", "replace": true}},
		{"memory_write", map[string]any{"scope": "workspace", "text": "append"}},
	} {
		t.Run(tc.name+fmt.Sprint(tc.args["scope"], tc.args["replace"]), func(t *testing.T) {
			// stdio/direct dispatch keeps a workspace between calls.
			s.mu.Lock()
			s.currentWS = project
			s.mu.Unlock()
			out, isErr := s.callTool(s.baseContext(), tc.name, tc.args)
			if !isErr || strings.Contains(out, "[permissions]") {
				t.Fatal("auxiliary file entrypoint followed a sensitive link")
			}
		})
	}
	if out, err := s.skillList(); err != nil || strings.Contains(out, "[permissions]") || !strings.Contains(out, "summary unavailable") {
		t.Fatal("skill list summary bypassed sensitive-file checks")
	}
	if after, err := os.ReadFile(protected); err != nil || !bytes.Equal(after, original) {
		t.Fatal("an auxiliary writer changed protected configuration")
	}
}

func TestRereviewBatchExecutionAndResponseBoundaries(t *testing.T) {
	s := testServer(t)
	if maxBatchRequests < 1 || maxBatchRequests > 32 || maxRPCDuration <= 0 || maxRPCDuration > time.Hour+time.Minute {
		t.Fatal("batch execution/count limits are not finite")
	}
	if err := s.cfg.Set("limits", "max_output_chars", float64(maxResponseBytes/2)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "large.txt"), bytes.Repeat([]byte("x"), 400000), 0o600); err != nil {
		t.Fatal(err)
	}
	read := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"path":"large.txt"}}}`
	write := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write","arguments":{"path":"later","content":"bad"}}}`
	output := s.processPayload(s.baseContext(), []byte("["+read+","+read+","+read+","+write+"]"))
	if len(output) > maxResponseBytes || !json.Valid(output) || !bytes.Contains(output, []byte("response budget exceeded")) {
		t.Fatal("aggregate batch output was not bounded with an explicit error")
	}
	if _, err := os.Stat(filepath.Join(s.wsDir, "later")); !os.IsNotExist(err) {
		t.Fatal("batch executed a later mutation after exhausting output budget")
	}
	if runtime.GOOS == "windows" {
		return
	}
	ctx, cancel := context.WithTimeout(s.baseContext(), 100*time.Millisecond)
	defer cancel()
	slow := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"shell","arguments":{"command":"sleep 30"}}}`
	output = s.processPayload(ctx, []byte("["+slow+","+write+"]"))
	if !bytes.Contains(output, []byte("-32800")) {
		t.Fatal("batch ignored its shared execution deadline")
	}
	if _, err := os.Stat(filepath.Join(s.wsDir, "later")); !os.IsNotExist(err) {
		t.Fatal("batch continued after exhausting its execution deadline")
	}
}

type rereviewDeadlineWriter struct {
	*httptest.ResponseRecorder
	reads, writes []time.Time
}

func (w *rereviewDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.reads = append(w.reads, deadline)
	return nil
}

func (w *rereviewDeadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.writes = append(w.writes, deadline)
	return nil
}

type rereviewTimeoutBody struct{}

func (rereviewTimeoutBody) Read([]byte) (int, error) {
	return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
}

func TestRereviewHTTPPhaseDeadlines(t *testing.T) {
	s := testServer(t)
	server := s.httpServer("")
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 || server.IdleTimeout <= 0 || maxInFlight != 32 {
		t.Fatal("HTTP admission/header/body/idle budgets are missing")
	}
	newRequest := func(body io.ReadCloser) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+s.currentSecret(), body)
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	w := &rereviewDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	started := time.Now()
	server.Handler.ServeHTTP(w, newRequest(io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))))
	if w.Code != http.StatusOK || len(w.reads) < 2 || len(w.writes) < 3 {
		t.Fatal("HTTP did not set independent body and response deadlines")
	}
	if w.reads[0].Before(started) || w.reads[0].After(started.Add(31*time.Second)) || !w.reads[len(w.reads)-1].IsZero() {
		t.Fatal("body deadline is not bounded/reset before long tool execution")
	}
	if !w.writes[len(w.writes)-2].IsZero() || w.writes[len(w.writes)-1].Before(started) || w.writes[len(w.writes)-1].After(time.Now().Add(16*time.Second)) {
		t.Fatal("response write lacks a fresh bounded deadline after execution")
	}
	w = &rereviewDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	server.Handler.ServeHTTP(w, newRequest(io.NopCloser(rereviewTimeoutBody{})))
	if w.Code != http.StatusRequestTimeout || len(w.reads) == 0 || len(w.writes) == 0 || w.writes[len(w.writes)-1].IsZero() {
		t.Fatal("a body timeout was not rejected with a bounded error response")
	}
}
