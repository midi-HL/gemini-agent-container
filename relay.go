package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	relayTimeout      = 120 * time.Second
	relayMaxFrame     = 16 * 1024 * 1024
	relayMaxToolPages = 100
	relayProtocol     = "2025-03-26"
)

var (
	errRelayClosed         = errors.New("relay connection is closed")
	errRelayConfigChanged  = errors.New("MCP server configuration changed during initialization; retry")
	errRelaySessionExpired = errors.New("MCP HTTP session expired")
	errRelayFrameTooLarge  = errors.New("relay response too large")
)

// Relay: lazy MCP client federation. Existing config fields retain their format.
type relayConfig struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	URL         string            `json:"url,omitempty"`
	Env         []string          `json:"env,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

type relayInit struct {
	cfg     relayConfig
	done    chan struct{}
	cancel  context.CancelFunc
	client  *relayClient
	err     error
	waiters int // guarded by Relay.mu; last cancelled caller aborts a shared init
}

type Relay struct {
	s        *Server
	configMu sync.Mutex // complete config read-modify-write transactions
	mu       sync.Mutex // only client/init maps and closed; never held across I/O
	clients  map[string]*relayClient
	inits    map[string]*relayInit
	closed   bool
	initWG   sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

func NewRelay(s *Server) *Relay {
	ctx, cancel := context.WithCancel(s.baseContext())
	return &Relay{s: s, clients: map[string]*relayClient{}, inits: map[string]*relayInit{}, ctx: ctx, cancel: cancel}
}

func (r *Relay) configPath() string {
	return filepath.Join(r.s.wsDir, "mcp", "servers.json")
}

func (r *Relay) load() ([]relayConfig, error) {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	return r.loadLocked()
}

func (r *Relay) loadLocked() ([]relayConfig, error) {
	b, _, err := readRegularFile(r.configPath(), maxFileBytes)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read MCP configuration: %w", err)
	}
	var list []relayConfig
	if err := json.Unmarshal(b, &list); err != nil || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		// Do not echo malformed config: it can contain authentication values.
		return nil, errors.New("invalid MCP configuration: expected a JSON server array")
	}
	return list, nil
}

func (r *Relay) saveLocked(list []relayConfig) error {
	if list == nil {
		list = []relayConfig{}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return errors.New("encode MCP configuration failed")
	}
	return atomicWriteFile(r.configPath(), b, 0o600, nil)
}

func relayFind(list []relayConfig, name string) (relayConfig, bool) {
	for _, cfg := range list {
		if cfg.Name == name {
			return cfg, true
		}
	}
	return relayConfig{}, false
}

func (r *Relay) List() (string, error) {
	list, err := r.load()
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "no external MCP servers configured (add with mcp_config)", nil
	}
	var lines []string
	for _, c := range list {
		kind := "stdio: " + c.Command
		if c.URL != "" {
			kind = "http"
		}
		lines = append(lines, fmt.Sprintf("- %s (%s): %s", c.Name, kind, c.Description))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

func relayHeaders(value any) (map[string]string, error) {
	var headers map[string]string
	switch v := value.(type) {
	case nil:
		return nil, nil
	case map[string]string:
		headers = v
	case map[string]any:
		headers = make(map[string]string, len(v))
		for k, value := range v {
			text, ok := value.(string)
			if !ok {
				return nil, errors.New("headers must be an object of string values")
			}
			headers[k] = text
		}
	default:
		return nil, errors.New("headers must be an object of string values")
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if !validRelayHeader(k, v) {
			return nil, errors.New("invalid MCP HTTP header name or value")
		}
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out, nil
}

func validRelayHeader(key, value string) bool {
	if key == "" {
		return false
	}
	for _, ch := range key {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", ch)) {
			return false
		}
	}
	for _, ch := range value {
		if ch < 32 && ch != '\t' || ch == 127 {
			return false
		}
	}
	return true
}

func (r *Relay) Config(action string, a map[string]any) (string, error) {
	if action == "list" {
		return r.List()
	}
	if action != "add" && action != "remove" {
		return "", errors.New("action must be add|remove|list")
	}
	name := argStr(a, "name")
	if name == "" {
		return "", errors.New("name required")
	}
	cfg := relayConfig{Name: name, Description: argStr(a, "description"), Command: argStr(a, "command"), URL: argStr(a, "url")}
	if action == "add" {
		var err error
		cfg.Args, err = skillArguments(a["args"], runtime.GOOS == "windows")
		if err != nil {
			return "", err
		}
		cfg.Headers, err = relayHeaders(a["headers"])
		if err != nil {
			return "", err
		}
		if cfg.Command == "" && cfg.URL == "" {
			return "", errors.New("command or url required")
		}
	}
	r.configMu.Lock()
	list, err := r.loadLocked()
	if err != nil {
		r.configMu.Unlock()
		return "", err
	}
	out := make([]relayConfig, 0, len(list)+1)
	replaced := false
	for _, old := range list {
		if old.Name != name {
			out = append(out, old)
			continue
		}
		if action == "add" && !replaced {
			cfg.Env = old.Env // legacy on-disk env remains effective on replacement
			out = append(out, cfg)
			replaced = true
		}
	}
	if action == "add" && !replaced {
		out = append(out, cfg)
	}
	if err := r.saveLocked(out); err != nil {
		r.configMu.Unlock()
		return "", err
	}
	r.mu.Lock()
	cl, pending := r.clients[name], r.inits[name]
	delete(r.clients, name)
	delete(r.inits, name)
	r.mu.Unlock()
	r.configMu.Unlock()
	if pending != nil {
		pending.cancel()
	}
	if cl != nil {
		cl.close()
	}
	if action == "add" {
		return "saved MCP server " + name, nil
	}
	return "removed " + name, nil
}

func (r *Relay) client(name string) (*relayClient, error) {
	return r.clientContext(r.ctx, name)
}

func (r *Relay) clientContext(ctx context.Context, name string) (*relayClient, error) {
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Serialize the config snapshot and init registration with Config's commit.
	r.configMu.Lock()
	list, err := r.loadLocked()
	if err != nil {
		r.configMu.Unlock()
		return nil, err
	}
	cfg, ok := relayFind(list, name)
	if !ok {
		r.configMu.Unlock()
		return nil, fmt.Errorf("unknown MCP server: %s (see mcp_list)", name)
	}
	r.mu.Lock()
	if r.closed || r.ctx.Err() != nil {
		r.mu.Unlock()
		r.configMu.Unlock()
		return nil, errors.New("relay is shutting down")
	}
	var stale *relayClient
	if cl := r.clients[name]; cl != nil {
		if reflect.DeepEqual(cl.cfg, cfg) && cl.available() {
			r.mu.Unlock()
			r.configMu.Unlock()
			return cl, nil
		}
		stale = cl
		delete(r.clients, name)
	}
	pending := r.inits[name]
	var previous *relayInit
	start := pending == nil || !reflect.DeepEqual(pending.cfg, cfg)
	var initCtx context.Context
	if start {
		previous = pending
		var initCancel context.CancelFunc
		initCtx, initCancel = context.WithTimeout(r.ctx, relayTimeout)
		pending = &relayInit{cfg: cfg, done: make(chan struct{}), cancel: initCancel}
		r.inits[name] = pending
		r.initWG.Add(1)
	}
	pending.waiters++
	r.mu.Unlock()
	r.configMu.Unlock()
	if previous != nil {
		previous.cancel()
	}
	if start {
		go r.initialize(initCtx, name, pending)
	}
	if stale != nil {
		stale.close()
	}
	defer func() {
		r.mu.Lock()
		pending.waiters--
		abort := pending.waiters == 0 && r.inits[name] == pending
		if abort {
			delete(r.inits, name)
		}
		r.mu.Unlock()
		if abort {
			pending.cancel()
			<-pending.done // cancellation has closed pipes and reaped any new process
		}
	}()
	select {
	case <-pending.done:
		return pending.client, pending.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

func (r *Relay) initialize(ctx context.Context, name string, pending *relayInit) {
	defer r.initWG.Done()
	defer pending.cancel()
	cl, err := dialRelay(r.ctx, pending.cfg) // process lifetime is not the init deadline
	if err == nil {
		cl.setOnDead(func() {
			r.mu.Lock()
			if r.clients[name] == cl {
				delete(r.clients, name)
			}
			r.mu.Unlock()
		})
		err = cl.initializeContext(ctx)
	}
	if err != nil {
		err = fmt.Errorf("initialize %s: %w", name, err)
	}
	// Re-read under the config lock: even an external file edit must prevent a
	// stale init from being published. A replaced init can never overwrite its successor.
	r.configMu.Lock()
	if err == nil {
		list, loadErr := r.loadLocked()
		cfg, found := relayFind(list, name)
		if loadErr != nil {
			err = loadErr
		} else if !found || !reflect.DeepEqual(cfg, pending.cfg) {
			err = errRelayConfigChanged
		}
	}
	r.mu.Lock()
	if err == nil && (r.closed || ctx.Err() != nil || r.inits[name] != pending || !cl.available()) {
		err = errRelayClosed
	}
	if r.inits[name] == pending {
		delete(r.inits, name)
	}
	if err == nil {
		r.clients[name] = cl
	}
	r.mu.Unlock()
	r.configMu.Unlock()
	if err != nil && cl != nil {
		cl.close()
	}
	pending.client, pending.err = cl, err
	close(pending.done)
}

func (r *Relay) Tools(server string) (string, error) { return r.ToolsContext(r.ctx, server) }

func (r *Relay) ToolsContext(ctx context.Context, server string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	cl, err := r.clientContext(ctx, server)
	if err != nil {
		return "", err
	}
	invalid := func(reason string) (string, error) {
		r.evict(server, cl)
		return "", errors.New("invalid MCP tools/list result: " + reason)
	}
	params := map[string]string{}
	// Retain only the output prefix and fixed-size fingerprints of opaque
	// cursors, even if each page is close to the frame limit.
	seen := make(map[[sha256.Size]byte]bool)
	budget := r.s.outputByteLimit()
	var lines strings.Builder
	var totalBytes int64
	count := 0
	for page := 1; page <= relayMaxToolPages; page++ {
		res, err := cl.callContext(ctx, "tools/list", params)
		if err != nil {
			if relayFatal(err) {
				r.evict(server, cl)
			}
			return "", err
		}
		var parsed struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
			NextCursor json.RawMessage `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &parsed); err != nil || parsed.Tools == nil {
			return invalid("expected a tools array")
		}
		var cursor string
		// An absent cursor ends pagination. Explicit null is not a string.
		if raw := parsed.NextCursor; raw != nil && (raw[0] != '"' || json.Unmarshal(raw, &cursor) != nil) {
			return invalid("expected a string nextCursor")
		}
		key := sha256.Sum256([]byte(cursor))
		if seen[key] {
			return invalid("repeated nextCursor")
		}
		var pageText strings.Builder
		for _, tool := range parsed.Tools {
			if count > 0 {
				pageText.WriteByte('\n')
			}
			desc := tool.Description
			if len(desc) > 160 {
				desc = validUTF8Prefix(desc, 160) + "..."
			}
			fmt.Fprintf(&pageText, "- %s: %s", tool.Name, desc)
			count++
		}
		text := r.s.redact(pageText.String())
		if totalBytes == int64(lines.Len()) {
			appendBounded(&lines, text, budget)
		}
		totalBytes += int64(len(text))
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if cursor == "" {
			header := r.s.redact(fmt.Sprintf("%s tools (%d):\n", server, count))
			return truncateOutput(header+lines.String(), budget, totalBytes-int64(lines.Len())), nil
		}
		seen[key] = true
		params["cursor"] = cursor
	}
	return invalid("page limit exceeded")
}

func (r *Relay) Call(server, tool string, args map[string]any) (string, error) {
	return r.CallContext(r.ctx, server, tool, args)
}

func (r *Relay) CallContext(ctx context.Context, server, tool string, args map[string]any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	cl, err := r.clientContext(ctx, server)
	if err != nil {
		return "", err
	}
	if args == nil {
		args = map[string]any{}
	}
	res, err := cl.callContext(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		if relayFatal(err) {
			r.evict(server, cl)
		}
		return "", err
	}
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &parsed); err != nil {
		r.evict(server, cl)
		return "", errors.New("invalid MCP tools/call result")
	}
	var parts []string
	for _, content := range parsed.Content {
		if content.Text != "" {
			parts = append(parts, content.Text)
		} else {
			parts = append(parts, "["+content.Type+" content]")
		}
	}
	out := strings.Join(parts, "\n")
	if parsed.IsError {
		if out == "" {
			out = "MCP tool reported isError with empty content"
		}
		return "", errors.New(cl.redact(out))
	}
	if len(parsed.Content) != 0 {
		return out, nil
	}
	return string(res), nil
}

func (r *Relay) evict(name string, cl *relayClient) {
	r.mu.Lock()
	if r.clients[name] == cl {
		delete(r.clients, name)
	}
	r.mu.Unlock()
	cl.close()
}

func (r *Relay) Close() {
	r.mu.Lock()
	r.closed = true
	clients, inits := r.clients, r.inits
	r.clients, r.inits = map[string]*relayClient{}, map[string]*relayInit{}
	r.mu.Unlock()
	r.cancel()
	for _, pending := range inits {
		pending.cancel()
	}
	var wg sync.WaitGroup
	for _, cl := range clients {
		wg.Add(1)
		go func(cl *relayClient) { defer wg.Done(); cl.close() }(cl)
	}
	r.initWG.Wait()
	wg.Wait()
}

// ---------- relay client (stdio or HTTP) ----------

type relayRPCError struct {
	Code    int
	Message string
}

func (e *relayRPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

type relayHTTPError struct{ StatusCode int }

func (e *relayHTTPError) Error() string {
	return fmt.Sprintf("MCP HTTP status %d (%s)", e.StatusCode, http.StatusText(e.StatusCode))
}

type relaySessionRecoveryError struct{ err error }

func (e *relaySessionRecoveryError) Error() string {
	return "reinitialize MCP session: " + e.err.Error()
}
func (e *relaySessionRecoveryError) Unwrap() error { return e.err }

type relayRedactedError struct {
	err  error
	text string
}

func (e *relayRedactedError) Error() string { return e.text }
func (e *relayRedactedError) Unwrap() error { return e.err }

func relayFatal(err error) bool {
	var rpc *relayRPCError
	var status *relayHTTPError
	var recovery *relaySessionRecoveryError
	if errors.As(err, &recovery) {
		return true
	}
	return err != nil && !errors.As(err, &rpc) && !errors.As(err, &status)
}

type relayClient struct {
	cfg         relayConfig
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	reader      *bufio.Reader
	gate        chan struct{} // cancellable queue; one exchange owns all stdio reads/writes
	nextID      int
	http        *http.Client
	ctx         context.Context
	cancel      context.CancelFunc
	stateMu     sync.Mutex
	dead        bool
	onDead      func()
	session     string
	protocol    string
	stopOnce    sync.Once
	closeOnce   sync.Once
	processDone chan struct{}
}

func dialRelay(ctx context.Context, cfg relayConfig) (*relayClient, error) {
	_, err := relayHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(cfg.Headers))
	for key, value := range cfg.Headers {
		headers[key] = value
	}
	if cfg.Headers != nil {
		cfg.Headers = headers
	}
	ctx, cancel := context.WithCancel(ctx)
	cl := &relayClient{cfg: cfg, nextID: 1, gate: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
	cl.gate <- struct{}{}
	if cfg.URL != "" {
		cl.http = &http.Client{Timeout: relayTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		return cl, nil
	}
	cmd := exec.CommandContext(ctx, cfg.Command, cfg.Args...)
	configureCommand(cmd)
	afterStart, cleanup, err := prepareCommandTree(cmd)
	if err != nil {
		cancel()
		return nil, err
	}
	// Own both pipes. Unlike Cmd.StdoutPipe, Wait will not close our reader
	// before an active exchange has consumed the process's final response.
	childIn, parentIn, err := os.Pipe()
	if err != nil {
		cancel()
		cleanup()
		return nil, err
	}
	parentOut, childOut, err := os.Pipe()
	if err != nil {
		cancel()
		cleanup()
		_ = childIn.Close()
		_ = parentIn.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = childIn, childOut, os.Stderr
	cmd.Env = append(os.Environ(), cfg.Env...)
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		cleanup()
		_ = childIn.Close()
		_ = parentIn.Close()
		_ = childOut.Close()
		_ = parentOut.Close()
		return nil, err
	}
	_ = childIn.Close()
	_ = childOut.Close()
	cl.cmd, cl.stdin, cl.stdout = cmd, parentIn, parentOut
	cl.reader = bufio.NewReaderSize(parentOut, 32*1024)
	cl.processDone = make(chan struct{})
	startErr := afterStart()
	go func() {
		_ = cmd.Wait() // the only Wait, including startup failure and cancellation
		cl.markDead()
		// An exchange already in flight may still consume the last stdout frame.
		<-cl.gate
		cl.stop()
		cleanup()
		cl.gate <- struct{}{}
		close(cl.processDone)
	}()
	if startErr != nil {
		cl.close()
		return nil, startErr
	}
	return cl, nil
}

func (c *relayClient) available() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return !c.dead && c.ctx.Err() == nil
}

func (c *relayClient) setOnDead(fn func()) {
	c.stateMu.Lock()
	c.onDead = fn
	dead := c.dead
	c.stateMu.Unlock()
	if dead {
		fn()
	}
}

func (c *relayClient) markDead() {
	c.stateMu.Lock()
	if c.dead {
		c.stateMu.Unlock()
		return
	}
	c.dead = true
	fn := c.onDead
	c.stateMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *relayClient) stop() {
	c.stopOnce.Do(func() {
		c.markDead()
		c.cancel()
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		if c.stdout != nil {
			_ = c.stdout.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			if c.cmd.Cancel != nil {
				_ = c.cmd.Cancel()
			}
			// A suspended Windows child may not have joined its Job yet.
			// Tree cancellation alone must not defer its death to WaitDelay.
			_ = c.cmd.Process.Kill()
		}
	})
}

func (c *relayClient) close() {
	c.closeOnce.Do(func() {
		c.stop() // unblock any exchange before waiting for its gate/process
		if c.http != nil {
			<-c.gate
			c.stateMu.Lock()
			session, protocol := c.session, c.protocol
			c.session = ""
			c.stateMu.Unlock()
			if session != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				req, err := c.httpRequest(ctx, http.MethodDelete, nil, session, protocol)
				if err == nil {
					if resp, err := c.http.Do(req); err == nil {
						_ = resp.Body.Close()
					}
				}
				cancel()
			}
			c.http.CloseIdleConnections()
			c.gate <- struct{}{}
		}
		if c.processDone != nil {
			<-c.processDone
		}
	})
}

func (c *relayClient) notify(method string, params any) error {
	return c.notifyContext(c.ctx, method, params)
}
func (c *relayClient) notifyContext(ctx context.Context, method string, params any) error {
	_, err := c.sendContext(ctx, method, params, false)
	return err
}
func (c *relayClient) call(method string, params any) (json.RawMessage, error) {
	return c.callContext(c.ctx, method, params)
}
func (c *relayClient) callContext(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.sendContext(ctx, method, params, true)
}
func (c *relayClient) send(method string, params any, wantResp bool) (json.RawMessage, error) {
	return c.sendContext(c.ctx, method, params, wantResp)
}

func (c *relayClient) initializeContext(ctx context.Context) error {
	_, err := c.sendContext(ctx, "initialize", relayInitParams(), true)
	if err != nil {
		return err
	}
	return c.notifyContext(ctx, "notifications/initialized", map[string]any{})
}

func relayInitParams() map[string]any {
	return map[string]any{"protocolVersion": relayProtocol, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "gemini-agent-container", "version": version}}
}

func (c *relayClient) sendContext(parent context.Context, method string, params any, wantResp bool) (json.RawMessage, error) {
	// Start the deadline BEFORE acquiring the per-client gate or writing a byte.
	ctx, cancel := context.WithTimeout(parent, relayTimeout)
	defer cancel()
	stopCancel := context.AfterFunc(c.ctx, cancel)
	defer stopCancel()
	select {
	case <-ctx.Done():
		c.close()
		return nil, ctx.Err()
	case <-c.gate:
	}
	if !c.available() || ctx.Err() != nil {
		c.gate <- struct{}{}
		if ctx.Err() != nil {
			c.close()
			return nil, ctx.Err()
		}
		return nil, errRelayClosed
	}
	type result struct {
		data json.RawMessage
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := c.exchange(ctx, method, params, wantResp)
		if errors.Is(err, errRelaySessionExpired) && method != "initialize" {
			c.stateMu.Lock()
			c.session, c.protocol = "", ""
			c.stateMu.Unlock()
			_, err = c.exchange(ctx, "initialize", relayInitParams(), true)
			if err == nil {
				_, err = c.exchange(ctx, "notifications/initialized", map[string]any{}, false)
			}
			if err != nil {
				err = &relaySessionRecoveryError{err: err}
			} else if method != "notifications/initialized" {
				data, err = c.exchange(ctx, method, params, wantResp)
			}
		}
		done <- result{data, err}
	}()
	var got result
	select {
	case got = <-done:
		if ctx.Err() != nil {
			got.err = ctx.Err()
		}
	case <-ctx.Done():
		c.stop() // closes blocked writes AND reads; the worker must exit before returning
		<-done
		got.err = ctx.Err()
	}
	c.gate <- struct{}{}
	if relayFatal(got.err) {
		c.close()
	}
	return got.data, got.err
}

func (c *relayClient) exchange(ctx context.Context, method string, params any, wantResp bool) (json.RawMessage, error) {
	id := c.nextID
	c.nextID++
	req := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if wantResp {
		req["id"] = id
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, errors.New("cannot encode MCP request")
	}
	var res json.RawMessage
	if c.http != nil {
		res, err = c.exchangeHTTP(ctx, method, body, id, wantResp)
	} else {
		res, err = c.exchangeStdio(body, id, wantResp)
	}
	var rpcErr *relayRPCError
	if errors.As(err, &rpcErr) {
		err = &relayRPCError{Code: rpcErr.Code, Message: c.redact(rpcErr.Message)}
	}
	if err != nil && c.redact(err.Error()) != err.Error() {
		err = &relayRedactedError{err: err, text: c.redact(err.Error())}
	}
	if err == nil && method == "initialize" {
		var initialized struct {
			Protocol string `json:"protocolVersion"`
		}
		if json.Unmarshal(res, &initialized) != nil {
			return nil, errors.New("invalid MCP initialize result")
		}
		protocol := initialized.Protocol
		if protocol == "" {
			protocol = relayProtocol
		}
		if !validRelayHeader("Mcp-Protocol-Version", protocol) {
			return nil, errors.New("invalid MCP protocol version")
		}
		c.stateMu.Lock()
		c.protocol = protocol
		c.stateMu.Unlock()
	}
	return res, err
}

func writeRelayFrame(w io.Writer, body []byte) error {
	frame := append(body, '\n')
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// ReadSlice never allocates a complete unbounded line. Check each fragment
// before appending, including newline and partial frames with no newline.
func readRelayFrame(reader *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		// The final partial buffer must not wait for a full ReadSlice fragment
		// after byte limit+1 has already arrived without a newline.
		if limit-len(line) < reader.Size() {
			for {
				ch, err := reader.ReadByte()
				if err != nil {
					return nil, err
				}
				if len(line) == limit {
					return nil, errRelayFrameTooLarge
				}
				line = append(line, ch)
				if ch == '\n' {
					return line, nil
				}
			}
		}
		part, err := reader.ReadSlice('\n')
		if len(part) > limit-len(line) {
			return nil, errRelayFrameTooLarge
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		return line, nil
	}
}

func (c *relayClient) exchangeStdio(body []byte, id int, wantResp bool) (json.RawMessage, error) {
	if err := writeRelayFrame(c.stdin, body); err != nil {
		return nil, err
	}
	if !wantResp {
		return nil, nil
	}
	for {
		line, err := readRelayFrame(c.reader, relayMaxFrame)
		if err != nil {
			return nil, err
		}
		msg, err := decodeRelayMessage(line)
		if err != nil {
			return nil, err
		}
		if msg.method != "" {
			if len(msg.id) != 0 {
				response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.id, "error": map[string]any{"code": -32601, "message": "not supported by relay"}})
				if err != nil {
					return nil, err
				}
				if err := writeRelayFrame(c.stdin, response); err != nil {
					return nil, fmt.Errorf("reply to MCP server request: %w", err)
				}
			}
			continue // notifications are never results
		}
		if !relayIDMatches(msg.id, id) {
			return nil, errors.New("MCP response id does not match request")
		}
		return msg.result, msg.rpcErr()
	}
}

type relayMessage struct {
	id     json.RawMessage
	method string
	result json.RawMessage
	error  *relayRPCError
}

func (msg relayMessage) rpcErr() error {
	if msg.error != nil {
		return msg.error
	}
	return nil
}

func decodeRelayMessage(data []byte) (relayMessage, error) {
	var fields map[string]json.RawMessage
	var msg relayMessage
	bad := errors.New("invalid MCP JSON-RPC message")
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return msg, bad
	}
	var version string
	if json.Unmarshal(fields["jsonrpc"], &version) != nil || version != "2.0" {
		return msg, bad
	}
	msg.id = fields["id"]
	result, hasResult := fields["result"]
	rawError, hasError := fields["error"]
	if raw, hasMethod := fields["method"]; hasMethod {
		if json.Unmarshal(raw, &msg.method) != nil || msg.method == "" || hasResult || hasError {
			return msg, bad
		}
		if len(msg.id) != 0 {
			if key, ok := idKey(msg.id); !ok || key == "null" {
				return msg, bad
			}
		}
		return msg, nil
	}
	if key, ok := idKey(msg.id); !ok || key == "null" || hasResult == hasError {
		return msg, bad
	}
	msg.result = result
	if hasError {
		var e struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(rawError, &e) != nil || e.Code == nil || e.Message == nil {
			return msg, bad
		}
		msg.error = &relayRPCError{Code: *e.Code, Message: *e.Message}
	}
	return msg, nil
}

func relayIDMatches(raw json.RawMessage, id int) bool {
	var got int
	return json.Unmarshal(raw, &got) == nil && got == id
}

func parseRPCResult(data []byte, id int) (json.RawMessage, error) {
	msg, err := decodeRelayMessage(data)
	if err != nil {
		return nil, err
	}
	if msg.method != "" {
		return nil, errors.New("MCP notification or request is not a response")
	}
	if !relayIDMatches(msg.id, id) {
		return nil, errors.New("MCP response id does not match request")
	}
	return msg.result, msg.rpcErr()
}

func (c *relayClient) httpRequest(ctx context.Context, method string, body []byte, session, protocol string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid MCP HTTP URL")
	}
	for key, value := range c.cfg.Headers {
		switch http.CanonicalHeaderKey(key) {
		case "Accept", "Content-Type", "Mcp-Session-Id", "Mcp-Protocol-Version", "Host", "Content-Length", "Connection", "Transfer-Encoding":
			continue
		}
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if protocol != "" {
		req.Header.Set("Mcp-Protocol-Version", protocol)
	}
	return req, nil
}

func readRelayBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, relayMaxFrame+1))
	if err != nil {
		return nil, fmt.Errorf("read MCP HTTP response body: %w", err)
	}
	if len(data) > relayMaxFrame {
		return nil, errRelayFrameTooLarge
	}
	return data, nil
}

func (c *relayClient) exchangeHTTP(ctx context.Context, method string, body []byte, id int, wantResp bool) (json.RawMessage, error) {
	c.stateMu.Lock()
	session, protocol := c.session, c.protocol
	c.stateMu.Unlock()
	req, err := c.httpRequest(ctx, http.MethodPost, body, session, protocol)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e, ok := err.(*url.Error); ok {
			err = e.Err
		}
		return nil, fmt.Errorf("MCP HTTP request failed: %s", c.redact(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound && session != "" {
			return nil, errRelaySessionExpired
		}
		return nil, &relayHTTPError{StatusCode: resp.StatusCode}
	}
	if method == "initialize" {
		session = resp.Header.Get("Mcp-Session-Id")
		if session != "" {
			if len(session) > 1024 {
				return nil, errors.New("invalid MCP session id")
			}
			for _, ch := range session {
				if ch < 0x21 || ch > 0x7e {
					return nil, errors.New("invalid MCP session id")
				}
			}
		}
		c.stateMu.Lock()
		c.session = session
		c.stateMu.Unlock()
	}
	if !wantResp {
		data, err := readRelayBody(resp.Body)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(data)) != 0 {
			return nil, errors.New("unexpected MCP notification response body")
		}
		return nil, nil
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil && resp.Header.Get("Content-Type") != "" {
		return nil, errors.New("invalid MCP HTTP content type")
	}
	if mediaType == "text/event-stream" {
		return readRelaySSE(resp.Body, id)
	}
	if mediaType != "application/json" && mediaType != "" {
		return nil, errors.New("unsupported MCP HTTP content type")
	}
	data, err := readRelayBody(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseRPCResult(data, id)
}

func readRelaySSE(body io.Reader, id int) (json.RawMessage, error) {
	reader := bufio.NewReaderSize(body, 32*1024)
	var event []byte
	total := 0
	ignoreLF := false
	firstLine := true
	for {
		line, consumed, err := readRelaySSELine(reader, relayMaxFrame-total, &ignoreLF)
		if err != nil {
			if err == io.EOF {
				return nil, errors.New("MCP SSE stream ended before a matching response event")
			}
			return nil, err
		}
		total += consumed
		if firstLine {
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
			firstLine = false
		}
		if len(line) == 0 {
			if len(event) == 0 {
				continue
			}
			msg, err := decodeRelayMessage(event[:len(event)-1]) // remove final data newline
			event = nil
			if err != nil {
				return nil, err
			}
			if msg.method != "" || !relayIDMatches(msg.id, id) {
				continue
			}
			return msg.result, msg.rpcErr() // return immediately; do not wait for EOF
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		if bytes.Equal(field, []byte("data")) {
			value = bytes.TrimPrefix(value, []byte(" "))
			event = append(event, value...)
			event = append(event, '\n')
		}
	}
}

// SSE accepts LF, CRLF and bare CR. In particular, a final CR event boundary
// must dispatch immediately without waiting for a future LF or stream EOF.
func readRelaySSELine(reader *bufio.Reader, limit int, ignoreLF *bool) ([]byte, int, error) {
	var line []byte
	consumed := 0
	for {
		ch, err := reader.ReadByte()
		if err != nil {
			return nil, consumed, err
		}
		if consumed == limit {
			return nil, consumed, errRelayFrameTooLarge
		}
		consumed++
		if *ignoreLF {
			*ignoreLF = false
			if ch == '\n' {
				continue
			}
		}
		if ch == '\r' {
			*ignoreLF = true
			return line, consumed, nil
		}
		if ch == '\n' {
			return line, consumed, nil
		}
		line = append(line, ch)
	}
}

// Do not include response bodies or headers in transport/protocol diagnostics.
// Remote business/tool errors may echo credentials, so redact exact configured
// values as well as the token portion of common authorization schemes.
func (c *relayClient) redact(text string) string {
	var values []string
	for _, value := range c.cfg.Headers {
		if value == "" {
			continue
		}
		values = append(values, value)
		if _, token, ok := strings.Cut(value, " "); ok && token != "" {
			values = append(values, token)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		text = strings.ReplaceAll(text, value, "<redacted>")
	}
	return text
}
