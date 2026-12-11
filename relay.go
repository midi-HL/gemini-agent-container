package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Relay: lazy MCP client federation. Configured servers are only listed
// (name + one line) until mcp_tools/mcp_call actually connects.

type relayConfig struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	URL         string   `json:"url,omitempty"`
	Env         []string `json:"env,omitempty"`
}

type Relay struct {
	s       *Server
	mu      sync.Mutex
	clients map[string]*relayClient
}

func NewRelay(s *Server) *Relay {
	return &Relay{s: s, clients: map[string]*relayClient{}}
}

func (r *Relay) configPath() string {
	return filepath.Join(r.s.wsDir, "mcp", "servers.json")
}

func (r *Relay) load() []relayConfig {
	var list []relayConfig
	if b, err := os.ReadFile(r.configPath()); err == nil {
		_ = json.Unmarshal(b, &list)
	}
	return list
}

func (r *Relay) save(list []relayConfig) error {
	b, _ := json.MarshalIndent(list, "", "  ")
	return os.WriteFile(r.configPath(), b, 0o600)
}

func (r *Relay) find(name string) (relayConfig, bool) {
	for _, c := range r.load() {
		if c.Name == name {
			return c, true
		}
	}
	return relayConfig{}, false
}

func (r *Relay) List() (string, error) {
	list := r.load()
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

func (r *Relay) Config(action string, a map[string]any) (string, error) {
	switch action {
	case "list":
		return r.List()
	case "add":
		name := argStr(a, "name")
		if name == "" {
			return "", fmt.Errorf("name required")
		}
		cfg := relayConfig{
			Name:        name,
			Description: argStr(a, "description"),
			Command:     argStr(a, "command"),
			URL:         argStr(a, "url"),
		}
		if args := argStr(a, "args"); args != "" {
			cfg.Args = strings.Fields(args)
		}
		if cfg.Command == "" && cfg.URL == "" {
			return "", fmt.Errorf("command or url required")
		}
		list := r.load()
		replaced := false
		for i, c := range list {
			if c.Name == name {
				list[i] = cfg
				replaced = true
			}
		}
		if !replaced {
			list = append(list, cfg)
		}
		if err := r.save(list); err != nil {
			return "", err
		}
		r.mu.Lock()
		if cl, ok := r.clients[name]; ok {
			cl.close()
			delete(r.clients, name)
		}
		r.mu.Unlock()
		return "saved MCP server " + name, nil
	case "remove":
		name := argStr(a, "name")
		list := r.load()
		out := list[:0]
		for _, c := range list {
			if c.Name != name {
				out = append(out, c)
			}
		}
		if err := r.save(out); err != nil {
			return "", err
		}
		r.mu.Lock()
		if cl, ok := r.clients[name]; ok {
			cl.close()
			delete(r.clients, name)
		}
		r.mu.Unlock()
		return "removed " + name, nil
	}
	return "", fmt.Errorf("action must be add|remove|list")
}

func (r *Relay) client(name string) (*relayClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cl, ok := r.clients[name]; ok {
		return cl, nil
	}
	cfg, ok := r.find(name)
	if !ok {
		return nil, fmt.Errorf("unknown MCP server: %s (see mcp_list)", name)
	}
	cl, err := dialRelay(cfg)
	if err != nil {
		return nil, err
	}
	if _, err := cl.call("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gemini-agent-container", "version": version},
	}); err != nil {
		cl.close()
		return nil, fmt.Errorf("initialize %s: %w", name, err)
	}
	cl.notify("notifications/initialized", map[string]any{})
	r.clients[name] = cl
	return cl, nil
}

func (r *Relay) Tools(server string) (string, error) {
	cl, err := r.client(server)
	if err != nil {
		return "", err
	}
	res, err := cl.call("tools/list", map[string]any{})
	if err != nil {
		r.evict(server, cl)
		return "", err
	}
	var parsed struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(res, &parsed); err != nil {
		return string(res), nil
	}
	var lines []string
	for _, t := range parsed.Tools {
		desc := t.Description
		if len(desc) > 160 {
			desc = desc[:160] + "..."
		}
		lines = append(lines, "- "+t.Name+": "+desc)
	}
	return fmt.Sprintf("%s tools (%d):\n%s", server, len(lines), strings.Join(lines, "\n")), nil
}

func (r *Relay) Call(server, tool string, args map[string]any) (string, error) {
	cl, err := r.client(server)
	if err != nil {
		return "", err
	}
	if args == nil {
		args = map[string]any{}
	}
	res, err := cl.call("tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		r.evict(server, cl)
		return "", err
	}
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &parsed); err == nil && len(parsed.Content) > 0 {
		var parts []string
		for _, c := range parsed.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			} else {
				parts = append(parts, "["+c.Type+" content]")
			}
		}
		out := strings.Join(parts, "\n")
		if parsed.IsError {
			return "", fmt.Errorf("%s", out)
		}
		return out, nil
	}
	return string(res), nil
}

// ---------- relay client (stdio or HTTP) ----------

type relayClient struct {
	cfg    relayConfig
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	mu     sync.Mutex
	nextID int
	http   *http.Client
}

func dialRelay(cfg relayConfig) (*relayClient, error) {
	cl := &relayClient{cfg: cfg, nextID: 1}
	if cfg.URL != "" {
		cl.http = &http.Client{Timeout: 120 * time.Second}
		return cl, nil
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = append(os.Environ(), cfg.Env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	cl.cmd = cmd
	cl.stdin = stdin
	cl.reader = bufio.NewReaderSize(stdout, 1024*1024)
	return cl, nil
}

func (c *relayClient) close() {
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
}

func (c *relayClient) notify(method string, params any) {
	_, _ = c.send(method, params, false)
}

func (c *relayClient) call(method string, params any) (json.RawMessage, error) {
	return c.send(method, params, true)
}

func (c *relayClient) send(method string, params any, wantResp bool) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	req := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if wantResp {
		req["id"] = id
	}
	body, _ := json.Marshal(req)

	if c.cfg.URL != "" {
		resp, err := c.http.Post(c.cfg.URL, "application/json", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		if !wantResp {
			return nil, nil
		}
		return parseRPCResult(data)
	}

	if _, err := c.stdin.Write(append(body, '\n')); err != nil {
		return nil, err
	}
	if !wantResp {
		return nil, nil
	}
	// Read lines until the response with our id arrives. Reply to
	// server-initiated requests with method-not-found instead of
	// deadlocking; overall timeout so a hung server cannot freeze us.
	type lineRes struct {
		line []byte
		err  error
	}
	deadline := time.After(120 * time.Second)
	for {
		ch := make(chan lineRes, 1)
		go func() {
			line, err := c.reader.ReadBytes('\n')
			ch <- lineRes{line, err}
		}()
		var line []byte
		select {
		case lr := <-ch:
			if lr.err != nil {
				return nil, lr.err
			}
			line = lr.line
		case <-deadline:
			return nil, fmt.Errorf("relay timeout waiting for %s", method)
		}
		if len(line) > 16*1024*1024 {
			return nil, fmt.Errorf("relay response too large")
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.Method != "" && len(msg.ID) > 0 {
			errResp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": msg.ID,
				"error": map[string]any{"code": -32601, "message": "not supported by relay"},
			})
			_, _ = c.stdin.Write(append(errResp, '\n'))
			continue
		}
		var gotID int
		if err := json.Unmarshal(msg.ID, &gotID); err != nil || gotID != id {
			continue
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("rpc error %d: %s", msg.Error.Code, msg.Error.Message)
		}
		return msg.Result, nil
	}
}

func parseRPCResult(data []byte) (json.RawMessage, error) {
	// Accept plain JSON or SSE-framed (data: ...) responses.
	text := strings.TrimSpace(string(data))
	if strings.HasPrefix(text, "event:") || strings.HasPrefix(text, "data:") {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "data:") {
				text = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}
	var msg struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &msg); err != nil {
		return nil, fmt.Errorf("bad MCP HTTP response: %s", text[:min(len(text), 200)])
	}
	if msg.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", msg.Error.Code, msg.Error.Message)
	}
	return msg.Result, nil
}

func (r *Relay) evict(name string, cl *relayClient) {
	r.mu.Lock()
	if r.clients[name] == cl {
		delete(r.clients, name)
	}
	r.mu.Unlock()
	cl.close()
}
