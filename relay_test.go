package main

import (
	"bufio"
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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func relayTestRequest(r *http.Request) (string, json.RawMessage) {
	var req struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	return req.Method, req.ID
}

func relayTestResult(w http.ResponseWriter, id json.RawMessage, result string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
}

func pagedToolsRelay(t *testing.T, page func(context.Context, int, map[string]string) string) *Relay {
	t.Helper()
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     json.RawMessage
			Params json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch req.Method {
		case "initialize":
			relayTestResult(w, req.ID, `{}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			var params map[string]string
			if err := json.Unmarshal(req.Params, &params); err != nil {
				t.Error(err)
				return
			}
			relayTestResult(w, req.ID, page(r.Context(), int(lists.Add(1)), params))
		default:
			t.Errorf("unexpected method %q", req.Method)
		}
	}))
	t.Cleanup(srv.Close)
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "paged", URL: srv.URL})
	return s.relay
}

func TestRelayToolsPagination(t *testing.T) {
	r := pagedToolsRelay(t, func(_ context.Context, n int, params map[string]string) string {
		switch n {
		case 1:
			if _, ok := params["cursor"]; ok {
				t.Error("sent a cursor for the first page")
			}
			return `{"tools":[{"name":"one","description":"first"}],"nextCursor":" page /2 "}`
		case 2:
			if params["cursor"] != " page /2 " {
				t.Errorf("lost opaque cursor: %v", params)
			}
			return `{"tools":[],"nextCursor":"three"}`
		case 3:
			if params["cursor"] != "three" {
				t.Errorf("wrong third cursor: %v", params)
			}
			return `{"tools":[{"name":"two"},{"name":"three","description":"last"}],"nextCursor":""}`
		default:
			t.Error("requested another page after empty cursor")
			return `{"tools":[]}`
		}
	})
	out, err := r.Tools("paged")
	if err != nil || out != "paged tools (3):\n- one: first\n- two: \n- three: last" {
		t.Fatalf("pagination: %q, %v", out, err)
	}
}

func TestRelayToolsCountBeyondOutputLimit(t *testing.T) {
	desc := strings.Repeat("界", 50)
	r := pagedToolsRelay(t, func(_ context.Context, n int, _ map[string]string) string {
		cursor := ""
		if n < 3 {
			cursor = fmt.Sprintf(`,"nextCursor":"%d"`, n)
		}
		return fmt.Sprintf(`{"tools":[{"name":"tool%d","description":%q}]%s}`, n, desc, cursor)
	})
	if err := r.s.cfg.Set("limits", "max_output_chars", int64(96)); err != nil {
		t.Fatal(err)
	}
	complete := "paged tools (3):\n- tool1: " + desc + "\n- tool2: " + desc + "\n- tool3: " + desc
	if got, err := r.Tools("paged"); err != nil || got != r.s.truncate(complete) {
		t.Fatalf("incorrect paginated output: %q, %v", got, err)
	}
}

func TestRelayToolsBadPaginationEvicts(t *testing.T) {
	for _, tc := range []struct {
		name, cursor string
	}{
		{"number", "42"}, {"null", "null"}, {"object", "{}"}, {"cycle", `"first"`}, {"runaway", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pagedToolsRelay(t, func(_ context.Context, n int, _ map[string]string) string {
				if n == 1 {
					return `{"tools":[{"name":"incomplete"}],"nextCursor":"first"}`
				}
				if tc.name == "cycle" && n == 2 {
					return `{"tools":[],"nextCursor":"second"}`
				}
				if tc.name == "runaway" && n <= 100 {
					return fmt.Sprintf(`{"tools":[],"nextCursor":"page%d"}`, n)
				}
				if n > 100 || (tc.name == "cycle" && n > 3) {
					t.Error("pagination did not stop")
					return `{"tools":[]}`
				}
				return `{"tools":[],"nextCursor":` + tc.cursor + `}`
			})
			out, err := r.Tools("paged")
			if err == nil || out != "" || !strings.Contains(err.Error(), "tools/list") {
				t.Fatalf("expected pagination error without partial results: %q, %v", out, err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.clients["paged"] != nil {
				t.Error("broken client still cached")
			}
		})
	}
}

func TestRelayToolsLaterPageDeadline(t *testing.T) {
	var requested atomic.Bool
	r := pagedToolsRelay(t, func(ctx context.Context, n int, _ map[string]string) string {
		if n == 1 {
			return `{"tools":[],"nextCursor":"second"}`
		}
		requested.Store(true)
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			t.Error("second page did not inherit caller deadline")
		}
		return `{"tools":[]}`
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := r.ToolsContext(ctx, "paged"); !errors.Is(err, context.DeadlineExceeded) || !requested.Load() {
		t.Fatalf("expected a timeout on the second page: %v", err)
	}
}

func TestRelayHTTPValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"status", 401, `{"jsonrpc":"2.0","id":1,"result":{}}`},
		{"id", 200, `{"jsonrpc":"2.0","id":9,"result":{}}`},
		{"notification", 200, `{"jsonrpc":"2.0","method":"notifications/progress"}`},
		{"version", 200, `{"jsonrpc":"1.0","id":1,"result":{}}`},
		{"both", 200, `{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-32602,"message":"bad"}}`},
		{"neither", 200, `{"jsonrpc":"2.0","id":1}`},
		{"null-error", 200, `{"jsonrpc":"2.0","id":1,"error":null}`},
		{"bad-error", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":"bad","message":"bad"}}`},
		{"string-id", 200, `{"jsonrpc":"2.0","id":"1","result":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer cl.close()
			if _, err := cl.call("tools/list", nil); err == nil {
				t.Fatal("invalid response accepted")
			}
		})
	}
}

func TestRelayHTTPSessionAndRPCError(t *testing.T) {
	var inits atomic.Int32
	var missingSession atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			inits.Add(1)
			w.Header().Set("Mcp-Session-Id", "test-session")
			relayTestResult(w, id, `{"protocolVersion":"2025-03-26"}`)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "test-session" {
			missingSession.Store(true)
		}
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"invalid params"}}`, id)
	}))
	defer srv.Close()
	s := testServer(t)
	if _, err := s.relay.Config("add", map[string]any{"name": "test", "url": srv.URL}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.relay.Tools("test"); err == nil {
			t.Fatal("RPC error lost")
		}
	}
	if missingSession.Load() {
		t.Error("session not sent on subsequent requests")
	}
	if n := inits.Load(); n != 1 {
		t.Errorf("business errors evicted client: %d initializations", n)
	}
}

func TestRelaySSEMultiline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, id := relayTestRequest(r)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\ndata: \"result\":{\"ok\":true}}\n\n", id)
	}))
	defer srv.Close()
	cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.close()
	res, err := cl.call("tools/list", nil)
	if err != nil || !strings.Contains(string(res), `"ok":true`) {
		t.Fatalf("multiline SSE: %s, %v", res, err)
	}
}

func TestRelayCorruptConfigNotOverwritten(t *testing.T) {
	s := testServer(t)
	const bad = `[{"name":"preserve"},`
	if err := os.WriteFile(s.relay.configPath(), []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.relay.Config("add", map[string]any{"name": "new", "command": "unused"}); err == nil {
		t.Error("corrupt config accepted")
	}
	data, err := os.ReadFile(s.relay.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != bad {
		t.Errorf("corrupt config overwritten: %s", data)
	}
}

func TestRelayConfigSaveAtomicallyReplacesFile(t *testing.T) {
	s := testServer(t)
	if _, err := s.relay.Config("add", map[string]any{"name": "one", "command": "unused"}); err != nil {
		t.Fatal(err)
	}
	path := s.relay.configPath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := s.relay.Config("add", map[string]any{"name": "two", "command": "unused"}); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(f)
	if err != nil || string(old) != string(before) {
		t.Fatalf("open original was modified instead of atomically replaced: %q, %v", old, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %o", info.Mode().Perm())
	}
}

func TestRelayConfigSaveFailureKeepsClientAndDisk(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX directory write permissions")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, id := relayTestRequest(r)
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		relayTestResult(w, id, `{"tools":[]}`)
	}))
	defer srv.Close()
	for _, action := range []string{"add", "remove"} {
		t.Run(action, func(t *testing.T) {
			s := testServer(t)
			if _, err := s.relay.Config("add", map[string]any{"name": "keep", "url": srv.URL}); err != nil {
				t.Fatal(err)
			}
			cl, err := s.relay.client("keep")
			if err != nil {
				t.Fatal(err)
			}
			path := s.relay.configPath()
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(path)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Error(err)
				}
			}()
			out, err := s.relay.Config(action, map[string]any{"name": "keep", "command": "replacement"})
			if err == nil || out != "" {
				t.Fatalf("failed persistence reported success: %q, %v", out, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("failed save changed original: %q, %v", after, err)
			}
			s.relay.mu.Lock()
			cached := s.relay.clients["keep"]
			s.relay.mu.Unlock()
			if cached != cl || !cl.available() {
				t.Fatal("failed save evicted or closed the original client")
			}
		})
	}
}

func TestRelayHTTPSessionLifecycleAllMethods(t *testing.T) {
	var inits, initialized, lists, calls, deletes atomic.Int32
	var badHeaders atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, id := "", json.RawMessage(nil)
		if r.Method != http.MethodDelete {
			method, id = relayTestRequest(r)
		}
		if method == "initialize" {
			if r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("Mcp-Protocol-Version") != "" {
				badHeaders.Store(true)
			}
			n := inits.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("all-methods-%d", n))
			relayTestResult(w, id, `{"protocolVersion":"2025-03-26"}`)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != fmt.Sprintf("all-methods-%d", inits.Load()) || r.Header.Get("Mcp-Protocol-Version") != relayProtocol {
			badHeaders.Store(true)
		}
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch method {
		case "notifications/initialized":
			initialized.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			lists.Add(1)
			relayTestResult(w, id, `{"tools":[]}`)
		case "tools/call":
			calls.Add(1)
			if inits.Load() == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			relayTestResult(w, id, `{"content":[{"type":"text","text":"recovered"}]}`)
		default:
			t.Errorf("unexpected MCP method %q", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	s := testServer(t)
	if _, err := s.relay.Config("add", map[string]any{"name": "lifecycle", "url": srv.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.relay.Tools("lifecycle"); err != nil {
		t.Fatal(err)
	}
	if out, err := s.relay.Call("lifecycle", "test", nil); err != nil || out != "recovered" {
		t.Fatalf("session recovery failed: %q, %v", out, err)
	}
	if _, err := s.relay.Tools("lifecycle"); err != nil {
		t.Fatal(err)
	}
	s.relay.Close()
	s.relay.Close()
	if badHeaders.Load() || inits.Load() != 2 || initialized.Load() != 2 || lists.Load() != 2 || calls.Load() != 2 || deletes.Load() != 1 {
		t.Fatalf("session lifecycle: headers=%t init=%d initialized=%d list=%d call=%d delete=%d", badHeaders.Load(), inits.Load(), initialized.Load(), lists.Load(), calls.Load(), deletes.Load())
	}
}

func TestRelayHTTPRejectsInvalidSessionIDs(t *testing.T) {
	for _, session := range []string{"internal space", "non-ascii-\u00e9", strings.Repeat("x", 1025)} {
		t.Run(fmt.Sprintf("%d-bytes", len(session)), func(t *testing.T) {
			var notified atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, id := relayTestRequest(r)
				if method != "initialize" {
					notified.Store(true)
				}
				w.Header().Set("Mcp-Session-Id", session)
				relayTestResult(w, id, `{}`)
			}))
			defer srv.Close()
			cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer cl.close()
			if err := cl.initializeContext(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid MCP session id") {
				t.Fatalf("invalid session accepted: %v", err)
			}
			if notified.Load() || cl.available() {
				t.Fatal("invalid session remained usable")
			}
		})
	}
}

func relayTestConfig(t *testing.T, r *Relay, cfgs ...relayConfig) {
	t.Helper()
	data, err := json.Marshal(cfgs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.configPath(), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// The test binary is a portable stdio MCP fixture; no shell, installed server
// or network is needed. os.Exit keeps the testing harness off protocol stdout.
func TestRelayHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_RELAY_HELPER") != "1" {
		return
	}
	mode := os.Args[len(os.Args)-1]
	if mode == "blocked" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var req struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		if json.Unmarshal(line, &req) != nil {
			os.Exit(2)
		}
		if mode == "oversize" {
			_, _ = io.WriteString(os.Stdout, strings.Repeat("x", relayMaxFrame+1))
			time.Sleep(time.Minute)
			os.Exit(0)
		}
		if mode == "reply-error" || mode == "reply-blocked" {
			id := "server-request"
			if mode == "reply-error" {
				_ = os.Stdin.Close()
			} else {
				id = strings.Repeat("x", 256*1024)
			}
			_, _ = fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%q,\"method\":\"sampling/createMessage\"}\n", id)
			time.Sleep(time.Minute)
			os.Exit(0)
		}
		if len(req.ID) == 0 {
			continue
		}
		if req.Method == "initialize" {
			_, _ = fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2025-03-26\"}}\n", req.ID)
			continue
		}
		if mode == "rpc-error" {
			_, _ = fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":-32602,\"message\":\"invalid params\"}}\n", req.ID)
		} else {
			_, _ = fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[]}}\n", req.ID)
			if mode == "exit" {
				os.Exit(0)
			}
		}
	}
}

func relayTestProcessConfig(t *testing.T, mode string) relayConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return relayConfig{Name: "process", Command: exe, Args: []string{"-test.run=^TestRelayHelperProcess$", "--", mode}, Env: []string{"GO_WANT_RELAY_HELPER=1"}}
}

func relayTestProcess(t *testing.T, mode string) *relayClient {
	t.Helper()
	cl, err := dialRelay(context.Background(), relayTestProcessConfig(t, mode))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.close)
	return cl
}

func TestRelayStdioWriteAndReplyTimeout(t *testing.T) {
	for _, mode := range []string{"blocked", "reply-blocked"} {
		t.Run(mode, func(t *testing.T) {
			cl := relayTestProcess(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			params := map[string]any{}
			if mode == "blocked" {
				params["large"] = strings.Repeat("x", 2*1024*1024)
			}
			start := time.Now()
			_, err := cl.callContext(ctx, "tools/call", params)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline, got %v", err)
			}
			if time.Since(start) > 2*time.Second {
				t.Fatal("blocked write was not cancelled promptly")
			}
			select {
			case <-cl.processDone:
			default:
				t.Fatal("timed-out process was not reaped")
			}
			if cl.available() {
				t.Fatal("timed-out process is still available")
			}
		})
	}
}

func TestRelayStopFallsBackToProcessKill(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"tree-cancel-succeeded", nil},
		{"tree-cancel-failed", errors.New("process tree unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := relayTestProcess(t, "blocked")
			// A Windows child can still be suspended outside its Job when
			// startup fails. Neither a successful nor a failed tree cancel
			// guarantees that the direct child has actually been terminated.
			cl.cmd.Cancel = func() error { return tc.err }
			start := time.Now()
			cl.close()
			if time.Since(start) > 2*time.Second {
				t.Fatal("relay waited for the process grace period instead of killing the direct child")
			}
			select {
			case <-cl.processDone:
			default:
				t.Fatal("direct child was not reaped")
			}
		})
	}
}

func TestRelayStdioQueueDeadline(t *testing.T) {
	cl := relayTestProcess(t, "blocked")
	first := make(chan error, 1)
	go func() {
		_, err := cl.call("tools/call", map[string]any{"large": strings.Repeat("x", 2*1024*1024)})
		first <- err
	}()
	deadline := time.After(2 * time.Second)
	for len(cl.gate) != 0 {
		select {
		case <-deadline:
			t.Fatal("first request never acquired gate")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := cl.callContext(ctx, "tools/list", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued deadline: %v", err)
	}
	select {
	case err := <-first:
		if err == nil {
			t.Fatal("blocked call succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first write leaked")
	}
	select {
	case <-cl.processDone:
	default:
		t.Fatal("queue timeout did not reap process")
	}
}

func TestRelayStdioServerReplyWriteError(t *testing.T) {
	cl := relayTestProcess(t, "reply-error")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := cl.callContext(ctx, "tools/list", nil)
	if err == nil || !strings.Contains(err.Error(), "reply to MCP server request") {
		t.Fatalf("reply write failure lost: %v", err)
	}
	select {
	case <-cl.processDone:
	default:
		t.Fatal("broken pipe process not reaped")
	}
}

func TestRelayStdioFrameLimitWithoutNewline(t *testing.T) {
	cl := relayTestProcess(t, "oversize")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := cl.callContext(ctx, "tools/list", nil)
	if !errors.Is(err, errRelayFrameTooLarge) {
		t.Fatalf("no-newline frame: %v", err)
	}
	select {
	case <-cl.processDone:
	default:
		t.Fatal("oversize producer not reaped")
	}
}

func TestRelayFrameBoundary(t *testing.T) {
	for _, size := range []int{15, 16, 17, 31, 32, 33, 63, 64, 65} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			frame := strings.Repeat("x", size-1) + "\n"
			reader := bufio.NewReaderSize(strings.NewReader(frame+"next\n"), 16)
			got, err := readRelayFrame(reader, size)
			if err != nil || string(got) != frame {
				t.Fatalf("exact boundary: %q %v", got, err)
			}
			got, err = readRelayFrame(reader, size)
			if err != nil || string(got) != "next\n" {
				t.Fatalf("next frame lost: %q %v", got, err)
			}
			_, err = readRelayFrame(bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", size+1)), 16), size)
			if !errors.Is(err, errRelayFrameTooLarge) {
				t.Fatalf("overflow: %v", err)
			}
		})
	}
}

func TestRelayStdioExitAndRPCError(t *testing.T) {
	for _, mode := range []string{"exit", "rpc-error"} {
		t.Run(mode, func(t *testing.T) {
			s := testServer(t)
			relayTestConfig(t, s.relay, relayTestProcessConfig(t, mode))
			cl, err := s.relay.client("process")
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.relay.Tools("process")
			if mode == "rpc-error" {
				var rpc *relayRPCError
				if !errors.As(err, &rpc) {
					t.Fatalf("RPC error lost: %v", err)
				}
				next, err := s.relay.client("process")
				if err != nil || next != cl || !cl.available() {
					t.Fatalf("RPC business error evicted live process: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("final response lost at process exit: %v", err)
			}
			select {
			case <-cl.processDone:
			case <-time.After(2 * time.Second):
				t.Fatal("idle exited process not reaped")
			}
			s.relay.mu.Lock()
			cached := s.relay.clients["process"]
			s.relay.mu.Unlock()
			if cached != nil || cl.available() {
				t.Fatal("exited process retained in cache")
			}
		})
	}
}

func TestRelaySSEDoesNotWaitForEOF(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, id := relayTestRequest(r)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprint(w, ": keepalive\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\r\n\r\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{\"wrong\":true}}\n\n")
		fmt.Fprintf(w, "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\r\ndata: \"result\":{\"ok\":true}}\r\n\r\n", id)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := cl.callContext(ctx, "tools/list", nil)
	if err != nil || !strings.Contains(string(res), `"ok":true`) {
		t.Fatalf("did not return matching SSE event before EOF: %s %v", res, err)
	}
}

func TestRelayHTTPSessionExpiryAndDelete(t *testing.T) {
	var inits, deletes atomic.Int32
	var badHeaders atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			if r.Header.Get("Mcp-Session-Id") != "session-2" {
				badHeaders.Store(true)
			}
			w.WriteHeader(http.StatusMethodNotAllowed) // ending sessions is optional for servers
			return
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			if r.Header.Get("Mcp-Session-Id") != "" {
				badHeaders.Store(true)
			}
			n := inits.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", n))
			relayTestResult(w, id, `{"protocolVersion":"2025-03-26"}`)
			return
		}
		if r.Header.Get("Mcp-Protocol-Version") != relayProtocol {
			badHeaders.Store(true)
		}
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Header.Get("Mcp-Session-Id") == "session-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "session-2" {
			badHeaders.Store(true)
		}
		relayTestResult(w, id, `{"tools":[]}`)
	}))
	defer srv.Close()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "session", URL: srv.URL})
	if _, err := s.relay.Tools("session"); err != nil {
		t.Fatal(err)
	}
	s.relay.Close()
	if inits.Load() != 2 || deletes.Load() != 1 || badHeaders.Load() {
		t.Fatalf("session lifecycle: init=%d delete=%d badHeaders=%v", inits.Load(), deletes.Load(), badHeaders.Load())
	}
}

func TestRelayInitializedFailure(t *testing.T) {
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			w.WriteHeader(204)
			return
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "session")
			relayTestResult(w, id, `{}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "fail", URL: srv.URL})
	if _, err := s.relay.Tools("fail"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("initialized notification error lost: %v", err)
	}
	if deletes.Load() != 1 {
		t.Fatal("failed initialization leaked session")
	}
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	if s.relay.clients["fail"] != nil {
		t.Fatal("partially initialized client was cached")
	}
}

type relayTestBrokenBody struct {
	io.Reader
	err error
}

func (r relayTestBrokenBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		return n, r.err
	}
	return n, err
}

func TestRelayHTTPBodyLimitsAndErrors(t *testing.T) {
	broken := errors.New("response stream broke")
	if _, err := readRelayBody(relayTestBrokenBody{Reader: strings.NewReader(`{"valid":"prefix"}`), err: broken}); !errors.Is(err, broken) {
		t.Fatalf("body read error not propagated: %v", err)
	}
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprint(extra), func(t *testing.T) {
			const response = `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, response)
				_, _ = io.WriteString(w, strings.Repeat(" ", relayMaxFrame-len(response)+extra))
			}))
			defer srv.Close()
			cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer cl.close()
			_, err = cl.call("tools/list", nil)
			if extra == 0 && err != nil {
				t.Fatalf("exact body limit rejected: %v", err)
			}
			if extra == 1 && !errors.Is(err, errRelayFrameTooLarge) {
				t.Fatalf("limit+1 accepted: %v", err)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "999")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer srv.Close()
	cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.close()
	if _, err := cl.call("tools/list", nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated HTTP body accepted: %v", err)
	}
}

func TestRelayNotificationHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"status", http.StatusForbidden, ""},
		{"body", http.StatusOK, `{"jsonrpc":"2.0","id":1,"result":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); fmt.Fprint(w, tc.body) }))
			defer srv.Close()
			cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer cl.close()
			if err := cl.notify("notifications/initialized", nil); err == nil {
				t.Fatal("notification error lost")
			}
		})
	}
}

func TestRelayHeadersSchemaAndRedaction(t *testing.T) {
	const credential = "opaque-custom-credential"
	var badHeaders atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom-Auth") != credential || r.Header.Get("Accept") != "application/json, text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
			badHeaders.Store(true)
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			if r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("Mcp-Protocol-Version") != "" {
				badHeaders.Store(true)
			}
			relayTestResult(w, id, `{}`)
			return
		}
		if method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"bad %s"}}`, id, credential)
	}))
	defer srv.Close()
	s := testServer(t)
	a := map[string]any{"action": "add", "name": "auth", "url": srv.URL, "headers": map[string]any{"X-Custom-Auth": credential, "accept": "bad", "Content-Type": "bad", "Mcp-Session-Id": "fake", "Mcp-Protocol-Version": "fake"}}
	if err := validateToolArgs("mcp_config", a); err != nil {
		t.Fatal(err)
	}
	if out, bad := s.callTool(context.Background(), "mcp_config", a); bad {
		t.Fatal(out)
	}
	_, err := s.relay.Tools("auth")
	if err == nil || strings.Contains(err.Error(), credential) || !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("credential in error or RPC error lost: %v", err)
	}
	if badHeaders.Load() {
		t.Fatal("headers missing or protocol headers overridden")
	}
	data, err := os.ReadFile(s.wsDir + "/logs/audit.log")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(credential)) {
		t.Fatal("header credential entered audit")
	}
	a["headers"] = map[string]any{"Authorization": false}
	if err := validateToolArgs("mcp_config", a); err == nil {
		t.Fatal("non-string header passed schema validation")
	}
	if _, err := s.relay.Config("add", map[string]any{"name": "bad", "url": srv.URL, "headers": map[string]any{"Authorization": credential + "\n"}}); err == nil || strings.Contains(err.Error(), credential) {
		t.Fatalf("invalid credential header: %v", err)
	}
}

func TestRelayResultDecodingAndEmptyToolError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		result string
	}{
		{"malformed-tools", "tools/list", `{"tools":"invalid"}`},
		{"missing-tools", "tools/list", `{}`},
		{"empty-tool-error", "tools/call", `{"content":[],"isError":true}`},
		{"missing-content-error", "tools/call", `{"isError":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, id := relayTestRequest(r)
				if method == "initialize" {
					relayTestResult(w, id, `{}`)
					return
				}
				if method == "notifications/initialized" {
					w.WriteHeader(202)
					return
				}
				relayTestResult(w, id, tc.result)
			}))
			defer srv.Close()
			s := testServer(t)
			relayTestConfig(t, s.relay, relayConfig{Name: "decode", URL: srv.URL})
			var err error
			if tc.method == "tools/list" {
				_, err = s.relay.Tools("decode")
			} else {
				_, err = s.relay.Call("decode", "tool", nil)
			}
			if err == nil {
				t.Fatal("invalid/tool error result reported as success")
			}
			if tc.method == "tools/call" {
				s.relay.mu.Lock()
				cl := s.relay.clients["decode"]
				s.relay.mu.Unlock()
				if cl == nil || !cl.available() {
					t.Fatal("tool error evicted client")
				}
			}
		})
	}
}

func TestRelayConcurrentConfigurationAndLegacyFields(t *testing.T) {
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "legacy", Command: "unused", Args: []string{"old"}, Env: []string{"LEGACY=yes"}})
	legacy := `--config "/path with spaces/config.json" "" '$HOME;literal'`
	want := []string{"--config", "/path with spaces/config.json", "", "$HOME;literal"}
	if runtime.GOOS == "windows" {
		legacy = `--config "C:\path with spaces\config.json" "" $HOME;literal`
		want[1] = `C:\path with spaces\config.json`
	}
	if _, err := s.relay.Config("add", map[string]any{"name": "legacy", "command": "unused", "args": legacy}); err != nil {
		t.Fatal(err)
	}
	list, err := s.relay.load()
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := relayFind(list, "legacy")
	if !reflect.DeepEqual(cfg.Args, want) || !reflect.DeepEqual(cfg.Env, []string{"LEGACY=yes"}) {
		t.Fatalf("legacy config changed: %+v", cfg)
	}
	array := []any{"path with spaces", "", `$(not-a-shell)`, "a\"b"}
	a := map[string]any{"action": "add", "name": "array", "command": "unused", "args": array}
	if err := validateToolArgs("mcp_config", a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.relay.Config("add", a); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.relay.Config("add", map[string]any{"name": fmt.Sprint(i), "command": "unused"}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	list, err = s.relay.load()
	if err != nil || len(list) != 18 {
		t.Fatalf("concurrent updates lost: %d %v", len(list), err)
	}
	info, err := os.Stat(s.relay.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("config mode %o", info.Mode().Perm())
	}
	data, err := os.ReadFile(s.relay.configPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`null`, `{}`, `[{"name":"legacy","headers":{"Authorization":123}}]`} {
		if err := os.WriteFile(s.relay.configPath(), []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.relay.Config("remove", map[string]any{"name": "legacy"}); err == nil {
			t.Errorf("damaged config accepted: %s", bad)
		}
		after, _ := os.ReadFile(s.relay.configPath())
		if string(after) != bad {
			t.Fatal("damaged config overwritten")
		}
	}
	if err := os.WriteFile(s.relay.configPath(), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRelayInitializationIsolationAndCoalescing(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	var inits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, id := relayTestRequest(r)
		if method == "initialize" {
			if r.URL.Path == "/slow" {
				inits.Add(1)
				once.Do(func() { close(started) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			relayTestResult(w, id, `{}`)
			return
		}
		if method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		relayTestResult(w, id, `{"tools":[]}`)
	}))
	defer srv.Close()
	defer func() { releaseOnce.Do(func() { close(release) }) }()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "slow", URL: srv.URL + "/slow"}, relayConfig{Name: "fast", URL: srv.URL + "/fast"})
	done := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { _, err := s.relay.Tools("slow"); done <- err }()
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow init did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := s.relay.ToolsContext(ctx, "fast"); err != nil {
		t.Fatalf("slow init blocked another service: %v", err)
	}
	if _, err := s.relay.Config("add", map[string]any{"name": "independent", "command": "unused"}); err != nil {
		t.Fatal(err)
	}
	releaseOnce.Do(func() { close(release) })
	for i := 0; i < 8; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced init stuck")
		}
	}
	if inits.Load() != 1 {
		t.Fatalf("concurrent callers initialized %d times", inits.Load())
	}
}

func TestRelayInitializationCancelledAndConfigurationChanged(t *testing.T) {
	for _, mode := range []string{"cancel", "config-update", "external-update", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, id := relayTestRequest(r)
				if method == "initialize" {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					relayTestResult(w, id, `{}`)
					return
				}
				if method == "notifications/initialized" {
					w.WriteHeader(202)
					return
				}
				relayTestResult(w, id, `{"tools":[]}`)
			}))
			defer srv.Close()
			defer func() { releaseOnce.Do(func() { close(release) }) }()
			s := testServer(t)
			relayTestConfig(t, s.relay, relayConfig{Name: "changing", URL: srv.URL})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := s.relay.ToolsContext(ctx, "changing"); done <- err }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("init did not start")
			}
			switch mode {
			case "cancel":
				cancel()
			case "shutdown":
				s.relay.Close()
			case "config-update":
				if _, err := s.relay.Config("add", map[string]any{"name": "changing", "url": srv.URL + "/new"}); err != nil {
					t.Fatal(err)
				}
			case "external-update":
				relayTestConfig(t, s.relay, relayConfig{Name: "changing", URL: srv.URL + "/new"})
				releaseOnce.Do(func() { close(release) })
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("cancelled/stale initialization succeeded")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("initialization did not finish")
			}
			s.relay.initWG.Wait()
			s.relay.mu.Lock()
			cl, pending := s.relay.clients["changing"], s.relay.inits["changing"]
			s.relay.mu.Unlock()
			if cl != nil || pending != nil {
				t.Fatal("stale initialization published or retained")
			}
		})
	}
}

func TestRelaySharedInitializationOneCallerCancels(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var inits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, id := relayTestRequest(r)
		if method == "initialize" {
			if inits.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			relayTestResult(w, id, `{}`)
			return
		}
		if method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		relayTestResult(w, id, `{"tools":[]}`)
	}))
	defer srv.Close()
	defer func() { releaseOnce.Do(func() { close(release) }) }()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "shared", URL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.relay.ToolsContext(ctx, "shared"); first <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("init did not start")
	}
	go func() { _, err := s.relay.Tools("shared"); second <- err }()
	deadline := time.After(2 * time.Second)
	for {
		s.relay.mu.Lock()
		pending := s.relay.inits["shared"]
		joined := pending != nil && pending.waiters == 2
		s.relay.mu.Unlock()
		if joined {
			break
		}
		select {
		case <-deadline:
			t.Fatal("second caller never joined init")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not cancel")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared init was aborted by first caller")
	}
	if inits.Load() != 1 {
		t.Fatalf("reinitialized %d times", inits.Load())
	}
}

func TestRelaySessionRecoveryFailureEvicts(t *testing.T) {
	var inits, deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			w.WriteHeader(204)
			return
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			n := inits.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", n))
			relayTestResult(w, id, `{}`)
			return
		}
		if method == "notifications/initialized" {
			if inits.Load() == 1 {
				w.WriteHeader(202)
			} else {
				w.WriteHeader(503)
			}
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "recovery", URL: srv.URL})
	_, err := s.relay.Tools("recovery")
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("recovery error lost: %v", err)
	}
	s.relay.mu.Lock()
	cl := s.relay.clients["recovery"]
	s.relay.mu.Unlock()
	if cl != nil {
		t.Fatal("partly recovered session is still cached")
	}
	if deletes.Load() != 1 {
		t.Fatal("partly recovered session leaked")
	}
}

func TestRelaySSELineEndings(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		t.Run(fmt.Sprintf("%q", newline), func(t *testing.T) {
			body := "\xef\xbb\xbfevent: message" + newline + "data: {\"jsonrpc\":\"2.0\",\"id\":1," + newline + "data: \"result\":null}" + newline + newline
			res, err := readRelaySSE(strings.NewReader(body), 1)
			if err != nil || string(res) != "null" {
				t.Fatalf("line endings: %s %v", res, err)
			}
		})
	}
	_, err := readRelaySSE(strings.NewReader("data: "+strings.Repeat("x", relayMaxFrame)), 1)
	if !errors.Is(err, errRelayFrameTooLarge) {
		t.Fatalf("SSE frame overflow: %v", err)
	}
}

func TestRelayRedactionPreservesRPCErrorType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, id := relayTestRequest(r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"invalid params"}}`, id)
	}))
	defer srv.Close()
	cl, err := dialRelay(context.Background(), relayConfig{URL: srv.URL, Headers: map[string]string{"Authorization": "32602"}})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.close()
	_, err = cl.call("tools/list", nil)
	var rpc *relayRPCError
	if !errors.As(err, &rpc) || relayFatal(err) || !cl.available() {
		t.Fatalf("redacting a business error invalidated connection: %v", err)
	}
	if strings.Contains(err.Error(), "32602") {
		t.Fatal("configured credential still present in error")
	}
}

func TestRelayToolDispatchContextAndCloseIsolation(t *testing.T) {
	deleteStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var deleteOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if r.URL.Path == "/slow" {
				deleteOnce.Do(func() { close(deleteStarted) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(204)
			return
		}
		method, id := relayTestRequest(r)
		if method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "session")
			relayTestResult(w, id, `{}`)
			return
		}
		if method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		if method == "tools/call" {
			<-r.Context().Done()
			return
		}
		relayTestResult(w, id, `{"tools":[]}`)
	}))
	defer srv.Close()
	defer func() { releaseOnce.Do(func() { close(release) }) }()
	s := testServer(t)
	relayTestConfig(t, s.relay, relayConfig{Name: "slow", URL: srv.URL + "/slow"}, relayConfig{Name: "fast", URL: srv.URL + "/fast"})
	for _, name := range []string{"slow", "fast"} {
		if _, err := s.relay.Tools(name); err != nil {
			t.Fatal(err)
		}
	}
	configured := make(chan bool, 1)
	go func() {
		_, bad := s.callTool(context.Background(), "mcp_config", map[string]any{"action": "add", "name": "slow", "url": srv.URL + "/new"})
		configured <- bad
	}()
	select {
	case <-deleteStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("old session close did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	fast := make(chan bool, 1)
	go func() { _, bad := s.callTool(ctx, "mcp_tools", map[string]any{"server": "fast"}); fast <- bad }()
	select {
	case bad := <-fast:
		if bad {
			t.Fatal("unrelated tool failed during session close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session close held tool/server lock")
	}
	releaseOnce.Do(func() { close(release) })
	if bad := <-configured; bad {
		t.Fatal("configuration update failed")
	}
	callCtx, callCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer callCancel()
	out, bad := s.callTool(callCtx, "mcp_call", map[string]any{"server": "fast", "tool": "blocked"})
	if !bad || !strings.Contains(out, "deadline exceeded") {
		t.Fatalf("tool dispatch dropped caller context: %q, %v", out, bad)
	}
}
