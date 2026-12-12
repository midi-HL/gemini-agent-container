package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{appDir: dir, wsDir: filepath.Join(dir, "workspace"), ctx: ctx}
	if err := s.bootstrap(); err != nil {
		t.Fatal(err)
	}
	s.relay = NewRelay(s)
	cron, cronErr := NewCron(s)
	if cronErr != nil {
		t.Fatal(cronErr)
	}
	s.cron = cron
	t.Cleanup(func() {
		cancel()
		s.cron.Stop()
		s.relay.Close()
	})
	return s
}

func testHTTP(s *Server, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+s.currentSecret(), strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.httpServer("").Handler.ServeHTTP(w, r)
	return w
}

func TestToolArgumentsBeforeSideEffects(t *testing.T) {
	s := testServer(t)
	path := filepath.Join(s.wsDir, "kept.txt")
	for _, args := range []string{
		`{"path":"kept.txt"}`,
		`{"path":"kept.txt","content":false}`,
		`null`,
	} {
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		w := testHTTP(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write","arguments":`+args+`}}`)
		var resp rpcResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("invalid arguments must return -32602")
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != "keep" {
			t.Errorf("invalid arguments changed the file")
		}
	}
	w := testHTTP(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write","arguments":{"path":"kept.txt","content":""}}}`)
	var resp rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != nil {
		t.Fatal("explicit empty content must be accepted")
	}
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatal("explicit empty content did not empty the file")
	}
}

func TestBatchLimitBeforeSideEffects(t *testing.T) {
	s := testServer(t)
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write","arguments":{"path":"marker","content":"changed"}}}`
	w := testHTTP(s, "["+strings.TrimSuffix(strings.Repeat(req+",", 33), ",")+"]")
	if _, err := os.Stat(filepath.Join(s.wsDir, "marker")); !os.IsNotExist(err) {
		t.Fatal("oversized batch executed a tool")
	}
	var resp rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error == nil {
		t.Fatal("oversized batch must return a JSON-RPC error")
	}
}

func TestExistingSecretPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode assertion")
	}
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(ws, "secret.key")
	if err := os.WriteFile(p, []byte(strings.Repeat("a1", 24)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{appDir: dir, wsDir: ws}
	if err := s.bootstrap(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("existing secret must be tightened to 0600")
	}
}

func TestAuditRedactsAtDiskBoundary(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("permissions", "sensitive_block", false); err != nil {
		t.Fatal(err)
	}
	token := "ghp_" + strings.Repeat("X", 32)
	s.audit("shell cmd=%s token=%s password=hunter2", s.currentSecret(), token)
	b, err := os.ReadFile(filepath.Join(s.wsDir, "logs", "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(s.currentSecret())) || bytes.Contains(b, []byte(token)) || bytes.Contains(b, []byte("hunter2")) {
		t.Fatal("audit leaked a synthetic credential")
	}
}

func TestSchemaTypesAndEnums(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"edit", map[string]any{"path": "x", "old": "a", "new": "b", "replace_all": "yes"}},
		{"read", map[string]any{"path": "x", "limit": "12"}},
		{"mcp_call", map[string]any{"server": "x", "tool": "x", "arguments": nil}},
		{"memory_write", map[string]any{"text": "x", "scope": "unknown"}},
		{"mcp_config", map[string]any{"action": "unknown"}},
		{"config_set", map[string]any{"key": "x.y", "value": nil}},
	} {
		if validateToolArgs(tc.name, tc.args) == nil {
			t.Errorf("%s accepted invalid arguments", tc.name)
		}
	}
	for _, def := range toolDefs() {
		for _, required := range stringList(def.InputSchema["required"]) {
			args := map[string]any{}
			props := def.InputSchema["properties"].(map[string]any)
			for key, prop := range props {
				if key == required {
					continue
				}
				s := prop.(map[string]any)
				switch s["type"] {
				case "string":
					args[key] = "x"
				case "number":
					args[key] = float64(1)
				case "boolean":
					args[key] = true
				case "object":
					args[key] = map[string]any{}
				default:
					args[key] = "x"
				}
				if values, ok := s["enum"].([]string); ok {
					args[key] = values[0]
				}
			}
			if validateToolArgs(def.Name, args) == nil {
				t.Errorf("%s accepted missing %s", def.Name, required)
			}
		}
	}
}

func TestJSONRPCValidation(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":true,"method":"ping"}`, -32600},
		{`null`, -32600},
		{`[]`, -32600},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, -32602},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":3}}`, -32602},
		{`{"jsonrpc":"2.0","id":1,"method":"ping"}garbage`, -32700},
	} {
		w := testHTTP(s, tc.body)
		var resp rpcResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error == nil || resp.Error.Code != tc.code {
			t.Errorf("expected code %d for invalid message", tc.code)
		}
	}
	for _, id := range []string{`"string"`, `17.5`, `null`} {
		w := testHTTP(s, `{"jsonrpc":"2.0","id":`+id+`,"method":"ping"}`)
		var resp rpcResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != nil || string(resp.ID) != id {
			t.Error("legal id not preserved")
		}
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	} {
		if w := testHTTP(s, body); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
			t.Error("response/notification must not produce a reply")
		}
	}
	w := testHTTP(s, `[null,42,{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	var batch []rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &batch); err != nil || len(batch) != 3 || batch[0].Error == nil || batch[1].Error == nil || batch[2].Error != nil {
		t.Fatal("invalid batch elements were not classified independently")
	}
}

func TestHTTPOriginAndMediaType(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		host, origin, media string
		status              int
	}{
		{"localhost", "", "application/json; charset=utf-8", 200},
		{"localhost", "http://localhost:1234", "application/json", 200},
		{"localhost", "https://untrusted.invalid", "application/json", 403},
		{"localhost", "null", "application/json", 403},
		{"localhost", "", "text/plain", 415},
		{"localhost", "", "", 415},
		{"untrusted.invalid", "", "application/json", 403},
		{"machine.tailnet.ts.net", "https://machine.tailnet.ts.net", "application/json", 200},
		{"machine.tailnet.ts.net", "https://other.tailnet.ts.net", "application/json", 403},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+s.currentSecret(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", tc.media)
		w := httptest.NewRecorder()
		s.httpServer("").Handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("origin/media check returned %d, want %d", w.Code, tc.status)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+s.currentSecret(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "image/png")
	w := httptest.NewRecorder()
	s.httpServer("").Handler.ServeHTTP(w, r)
	if w.Code != http.StatusNotAcceptable {
		t.Fatal("incompatible Accept type was ignored")
	}
}

func TestCompleteBodyBeforeDispatch(t *testing.T) {
	s := testServer(t)
	prefix := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write","arguments":{"path":"marker","content":"bad"}}}`
	body := prefix + strings.Repeat(" ", maxBodyBytes-len(prefix)) + "invalid suffix"
	if w := testHTTP(s, body); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body returned %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(s.wsDir, "marker")); !os.IsNotExist(err) {
		t.Fatal("oversized body executed its valid prefix")
	}
	if w := testHTTP(s, prefix+"suffix"); !bytes.Contains(w.Body.Bytes(), []byte(`-32700`)) {
		t.Fatal("in-limit malformed body accepted")
	}
	if _, err := os.Stat(filepath.Join(s.wsDir, "marker")); !os.IsNotExist(err) {
		t.Fatal("malformed body executed its valid prefix")
	}
}

func TestBatchResponseBudget(t *testing.T) {
	s := testServer(t)
	if err := s.cfg.Set("limits", "max_output_chars", float64(maxResponseBytes)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.wsDir, "large.txt"), bytes.Repeat([]byte("x"), 400000), 0o600); err != nil {
		t.Fatal(err)
	}
	read := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"path":"large.txt"}}}`
	write := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write","arguments":{"path":"marker","content":"bad"}}}`
	w := testHTTP(s, "["+read+","+read+","+read+","+write+"]")
	if w.Body.Len() > maxResponseBytes || !json.Valid(w.Body.Bytes()) || !bytes.Contains(w.Body.Bytes(), []byte("response budget exceeded")) {
		t.Fatal("response budget was not enforced")
	}
	if _, err := os.Stat(filepath.Join(s.wsDir, "marker")); !os.IsNotExist(err) {
		t.Fatal("batch continued after exceeding response budget")
	}
}

func TestSecretReloadAndInvalidSecret(t *testing.T) {
	s := testServer(t)
	old := s.currentSecret()
	newKey := strings.Repeat("b2", 24)
	p := filepath.Join(s.wsDir, "secret.key")
	if err := os.WriteFile(p+".new", []byte(newKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".new", p); err != nil {
		t.Fatal(err)
	}
	ping := func(key string) int {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp/"+key, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.httpServer("").Handler.ServeHTTP(w, r)
		return w.Code
	}
	if ping(old) != 404 || ping(newKey) != 200 {
		t.Fatal("rotation did not revoke the old key")
	}
	if err := os.WriteFile(p, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ping(newKey) != 200 || s.currentSecret() != newKey {
		t.Fatal("invalid reload must preserve the last valid key")
	}
	for _, invalid := range []string{strings.Repeat("a", 32), strings.Repeat("z", 48), strings.Repeat("a", 129)} {
		if err := os.WriteFile(p, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readSecret(p); err == nil {
			t.Fatal("invalid secret accepted")
		}
	}
}

func TestConcurrentBootstrapDoesNotOverwriteSecret(t *testing.T) {
	dir := t.TempDir()
	const count = 8
	results := make(chan *Server, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := &Server{appDir: dir, wsDir: filepath.Join(dir, "workspace")}
			if s.bootstrap() == nil {
				results <- s
			}
		}()
	}
	wg.Wait()
	close(results)
	key, _, err := readSecret(filepath.Join(dir, "workspace", "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	successes := 0
	for s := range results {
		successes++
		if s.currentSecret() != key {
			t.Fatal("concurrent bootstrap overwrote another instance's secret")
		}
	}
	if successes == 0 {
		t.Fatal("no bootstrap completed")
	}
}

func TestAuditRotationPermissionsAndFailure(t *testing.T) {
	s := testServer(t)
	p := filepath.Join(s.wsDir, "logs", "audit.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxAuditBytes); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	s.audit("rotation marker")
	for _, path := range []string{p, p + ".1"} {
		fi, err := os.Stat(path)
		if err != nil || fi.Size() > maxAuditBytes {
			t.Fatal("audit rotation did not keep bounded files")
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Fatal("audit logs must be 0600")
		}
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	s.audit("failure marker")
	firstErrorTime := s.auditErrTime
	s.audit("failure marker again")
	if !s.auditFailed || !s.auditErrTime.Equal(firstErrorTime) {
		t.Fatal("audit failure was not tracked/rate-limited")
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("injected read failure") }

type errorWriter struct{ short bool }

func (w errorWriter) Write([]byte) (int, error) {
	if w.short {
		return 0, nil
	}
	return 0, errors.New("injected write failure")
}

func TestStdioBatchAndIOErrors(t *testing.T) {
	s := testServer(t)
	ctx := s.baseContext()
	var out bytes.Buffer
	if err := s.serveStdio(ctx, strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var batch []rpcResponse
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &batch) != nil || len(batch) != 1 {
		t.Fatal("stdio batch failed")
	}
	for _, r := range []io.Reader{errorReader{}, strings.NewReader(strings.Repeat("x", maxBodyBytes+1) + "\n")} {
		if err := s.serveStdio(ctx, r, io.Discard); err == nil {
			t.Fatal("stdio input failure was swallowed")
		}
	}
	for _, w := range []io.Writer{errorWriter{}, errorWriter{short: true}} {
		if err := s.serveStdio(ctx, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), w); err == nil {
			t.Fatal("stdio output failure was swallowed")
		}
	}
	if err := s.serveStdio(ctx, strings.NewReader(""), io.Discard); err != nil {
		t.Fatal("EOF must be normal")
	}
}

func TestGlobalInFlightLimit(t *testing.T) {
	s := testServer(t)
	entered := make(chan struct{}, maxInFlight)
	release := make(chan struct{})
	h := s.limitHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	var wg sync.WaitGroup
	for i := 0; i < maxInFlight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		}()
	}
	for i := 0; i < maxInFlight; i++ {
		<-entered
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	close(release)
	wg.Wait()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatal("overloaded HTTP server did not return 503")
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for isolated shell fixture")
}

func TestHTTPCancellationStopsShellAndBatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	s := testServer(t)
	session := rereviewInitialize(t, s)
	server := httptest.NewServer(s.httpServer("").Handler)
	defer server.Close()
	endpoint := server.URL + "/mcp/" + s.currentSecret()
	post := func(body string) ([]byte, int, error) {
		r, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
		if err != nil {
			return nil, 0, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Mcp-Session-Id", session)
		resp, err := server.Client().Do(r)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return b, resp.StatusCode, err
	}
	done := make(chan error, 1)
	go func() {
		b, _, err := post(`[{"jsonrpc":"2.0","id":"long","method":"tools/call","params":{"name":"shell","arguments":{"command":"touch ready; sleep 30; touch marker"}}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write","arguments":{"path":"later","content":"bad"}}}]`)
		if err == nil && !bytes.Contains(b, []byte("-32800")) {
			err = fmt.Errorf("cancelled call did not return cancellation error")
		}
		done <- err
	}()
	waitForFile(t, filepath.Join(s.wsDir, "ready"))
	if _, status, err := post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"long"}}`); err != nil || status != 202 {
		t.Fatal("cancellation notification failed")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not stop promptly")
	}
	for _, name := range []string{"marker", "later"} {
		if _, err := os.Stat(filepath.Join(s.wsDir, name)); !os.IsNotExist(err) {
			t.Fatal("cancelled execution continued with side effects")
		}
	}
}

func TestWorkspaceSnapshotUnderConcurrentSwitches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	s := testServer(t)
	a, b := t.TempDir(), t.TempDir()
	if _, bad := s.callTool(s.baseContext(), "workspace_open", map[string]any{"name": a}); bad {
		t.Fatal("cannot open fixture workspace")
	}
	done := make(chan string, 1)
	go func() {
		out, _ := s.callTool(s.baseContext(), "shell", map[string]any{"command": "pwd; touch ready; sleep 0.15; pwd"})
		done <- out
	}()
	waitForFile(t, filepath.Join(a, "ready"))
	for i := 0; i < 20; i++ {
		for _, path := range []string{b, a} {
			if _, bad := s.callTool(s.baseContext(), "workspace_open", map[string]any{"name": path}); bad {
				t.Fatal("concurrent workspace switch failed")
			}
		}
	}
	if out := <-done; strings.TrimSpace(out) != a+"\n"+a {
		t.Fatal("one shell call used multiple workspace snapshots")
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.callTool(s.baseContext(), "workspace_open", map[string]any{"name": b})
		}()
		go func() {
			defer wg.Done()
			s.callTool(s.baseContext(), "search", map[string]any{"query": "fixture"})
		}()
	}
	wg.Wait()
}

func TestStateFailureDoesNotSwitchWorkspace(t *testing.T) {
	s := testServer(t)
	if err := os.Mkdir(filepath.Join(s.wsDir, "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, bad := s.callTool(s.baseContext(), "workspace_open", map[string]any{"name": t.TempDir()}); !bad {
		t.Fatal("failed state save returned success")
	}
	s.mu.Lock()
	current := s.currentWS
	s.mu.Unlock()
	if current != s.wsDir {
		t.Fatal("failed save changed in-memory workspace")
	}
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(filepath.Join(ws, "todo.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&Server{appDir: dir, wsDir: ws}).bootstrap(); err == nil {
		t.Fatal("bootstrap silently accepted a non-file todo.md")
	}
}
