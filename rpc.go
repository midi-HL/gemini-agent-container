package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func rpcFailure(id json.RawMessage, code int, message string) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}}
}

func idKey(id json.RawMessage) (string, bool) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(id))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	switch v := v.(type) {
	case nil:
		return "null", true
	case string:
		return "s:" + v, true
	case json.Number:
		return "n:" + string(v), true
	default:
		return "", false
	}
}

// parseRequest distinguishes responses from requests, and never interprets an
// invalid object as a notification. A valid response is ignored: this server
// does not issue requests on the incoming transport.
func parseRequest(raw json.RawMessage) (rpcRequest, bool, *rpcResponse) {
	raw = bytes.TrimSpace(raw)
	var fields map[string]json.RawMessage
	var req rpcRequest
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &fields) != nil {
		return req, false, rpcFailure(nil, -32600, "invalid request")
	}
	if json.Unmarshal(fields["jsonrpc"], &req.JSONRPC) != nil || req.JSONRPC != "2.0" {
		return req, false, rpcFailure(nil, -32600, "jsonrpc must be 2.0")
	}
	req.ID = fields["id"]
	if len(req.ID) != 0 {
		if _, ok := idKey(req.ID); !ok {
			return req, false, rpcFailure(nil, -32600, "invalid request id")
		}
	}
	_, hasMethod := fields["method"]
	_, hasResult := fields["result"]
	_, hasError := fields["error"]
	if !hasMethod && len(req.ID) != 0 && hasResult != hasError {
		return req, true, nil
	}
	if !hasMethod || hasResult || hasError || json.Unmarshal(fields["method"], &req.Method) != nil || req.Method == "" {
		return req, false, rpcFailure(nil, -32600, "invalid request method/message")
	}
	req.Params = fields["params"]
	if len(req.Params) != 0 && req.Params[0] != '{' && req.Params[0] != '[' {
		return req, false, rpcFailure(req.ID, -32600, "params must be an object or array")
	}
	return req, false, nil
}

func parseToolCall(raw json.RawMessage) (string, map[string]any, error) {
	var p map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &p) != nil {
		return "", nil, fmt.Errorf("tools/call params must be an object")
	}
	var name string
	if json.Unmarshal(p["name"], &name) != nil || name == "" {
		return "", nil, fmt.Errorf("tool name must be a non-empty string")
	}
	args := map[string]any{}
	if a, present := p["arguments"]; present {
		if len(a) == 0 || a[0] != '{' || json.Unmarshal(a, &args) != nil || args == nil {
			return "", nil, fmt.Errorf("arguments must be an object, not null")
		}
	}
	if err := validateToolArgs(name, args); err != nil {
		return "", nil, err
	}
	return name, args, nil
}

func (s *Server) handleRPC(parent context.Context, req rpcRequest) *rpcResponse {
	isNotif := len(req.ID) == 0
	resp := &rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if req.Method == "notifications/cancelled" {
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if !isNotif {
			return rpcFailure(req.ID, -32600, "cancellation must be a notification")
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return nil
		}
		if _, ok := idKey(p.RequestID); ok {
			key := requestIDKey(parent, p.RequestID)
			s.activeMu.Lock()
			if cancel := s.active[key]; cancel != nil {
				cancel()
			}
			s.activeMu.Unlock()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, maxRPCDuration)
	defer cancel()
	if !isNotif {
		key := requestIDKey(parent, req.ID)
		s.activeMu.Lock()
		if _, exists := s.active[key]; exists {
			s.activeMu.Unlock()
			return rpcFailure(req.ID, -32600, "request id is already in flight")
		}
		s.active[key] = cancel
		s.activeMu.Unlock()
		defer func() {
			s.activeMu.Lock()
			delete(s.active, key)
			s.activeMu.Unlock()
		}()
	}
	if ctx.Err() != nil {
		if isNotif {
			return nil
		}
		return rpcFailure(req.ID, -32800, "request cancelled or execution budget exceeded")
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &p) != nil || p.ProtocolVersion == "" {
			resp.Error = &rpcError{Code: -32602, Message: "initialize requires string protocolVersion"}
			break
		}
		resp.Result = map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "gemini-agent-container", "version": version},
			"instructions": "You are connected to a local agent container. Full permissions, no per-action approval. " +
				"Start by calling workspace_open or reading AGENTS.md via the read tool. " +
				"HTTP clients must echo Mcp-Session-Id to retain an isolated workspace and cancellation scope. " +
				"Without a session each HTTP payload starts in the container workspace; stdio retains its current workspace. " +
				"Tools are lazy-loaded: skill_list/skill_read for skills, mcp_list/mcp_tools/mcp_call for other servers. " +
				"Cron jobs run locally and cannot wake you; check cron logs/todo when you connect.",
		}
	case "notifications/initialized":
		return nil
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": toolDefs()}
	case "tools/call":
		name, args, err := parseToolCall(req.Params)
		if err != nil {
			resp.Error = &rpcError{Code: -32602, Message: s.truncate(s.redact(err.Error()))}
			break
		}
		text, isErr := s.callTool(ctx, name, args)
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found"}
	}
	if isNotif {
		return nil
	}
	if ctx.Err() != nil {
		return rpcFailure(req.ID, -32800, "request cancelled or execution budget exceeded")
	}
	return resp
}

// processPayload is shared by HTTP and stdio. Validate the entire JSON body,
// and the batch count, before dispatching anything. Keep only encoded responses
// under a fixed aggregate budget rather than retaining arbitrary result trees.
func (s *Server) processPayload(ctx context.Context, body []byte) []byte {
	encode := func(resp *rpcResponse) []byte { b, _ := json.Marshal(resp); return b }
	if !json.Valid(body) {
		return encode(rpcFailure(nil, -32700, "parse error"))
	}
	body = bytes.TrimSpace(body)
	batch := body[0] == '['
	reqs := []json.RawMessage{body}
	if batch {
		reqs = nil
		dec := json.NewDecoder(bytes.NewReader(body))
		_, _ = dec.Token()
		for dec.More() {
			if len(reqs) == maxBatchRequests {
				return encode(rpcFailure(nil, -32600, "batch exceeds 32 requests; none executed"))
			}
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return encode(rpcFailure(nil, -32700, "parse error"))
			}
			reqs = append(reqs, raw)
		}
		if len(reqs) == 0 {
			return encode(rpcFailure(nil, -32600, "empty batch"))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, maxRPCDuration)
	defer cancel()
	var out bytes.Buffer
	if batch {
		out.WriteByte('[')
	}
	count := 0
	for _, raw := range reqs {
		req, responseMessage, resp := parseRequest(raw)
		if responseMessage {
			continue
		}
		if resp == nil {
			if ctx.Err() != nil {
				resp = rpcFailure(req.ID, -32800, "batch execution budget exceeded; remaining entries not executed")
			} else {
				resp = s.handleRPC(ctx, req)
			}
		}
		if resp == nil {
			continue
		}
		b := encode(resp)
		exceeded := out.Len()+len(b)+512 > maxResponseBytes
		if exceeded {
			// The ID itself may be huge; do not echo it past the output budget.
			b = encode(rpcFailure(nil, -32000, "response budget exceeded; remaining batch entries not executed"))
		}
		if count > 0 {
			out.WriteByte(',')
		}
		out.Write(b)
		count++
		if exceeded || ctx.Err() != nil || (resp.Error != nil && resp.Error.Code == -32800) {
			break
		}
	}
	if count == 0 {
		return nil
	}
	if batch {
		out.WriteByte(']')
	}
	return out.Bytes()
}

func (s *Server) serveStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), maxBodyBytes+1)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if b := s.processPayload(ctx, line); len(b) != 0 {
			b = append(b, '\n')
			n, err := out.Write(b)
			if err != nil {
				return fmt.Errorf("stdio write: %w", err)
			}
			if n != len(b) {
				return fmt.Errorf("stdio write: %w", io.ErrShortWrite)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("stdio read (maximum line size 16 MiB): %w", err)
	}
	return nil
}

func (s *Server) limitHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set before dispatch for early-error/health responses; long RPCs clear
		// it during execution and set a new deadline once results are ready.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Second))
		select {
		case s.requestSlots <- struct{}{}:
			defer func() { <-s.requestSlots }()
		default:
			http.Error(w, "too many in-flight requests", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	got := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/mcp/"), "/")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.reloadSecret())) != 1 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !s.allowedRequest(r) {
		http.Error(w, "untrusted host or origin", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodDelete {
		s.deleteHTTPSession(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "no server stream; use POST", http.StatusMethodNotAllowed)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	if !acceptsJSON(r.Header.Get("Accept")) {
		http.Error(w, "Accept must allow application/json", http.StatusNotAcceptable)
		return
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(30 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
		var tooLarge *http.MaxBytesError
		var timeout net.Error
		switch {
		case errors.As(err, &tooLarge):
			http.Error(w, "request body exceeds 16 MiB", http.StatusRequestEntityTooLarge)
		case errors.As(err, &timeout) && timeout.Timeout():
			http.Error(w, "request body timeout", http.StatusRequestTimeout)
		default:
			http.Error(w, "bad request body", http.StatusBadRequest)
		}
		return
	}
	_ = controller.SetReadDeadline(time.Time{})
	// MCP HTTP disconnect is not an explicit cancellation. Executions use
	// the service context, their own deadline and notifications/cancelled.
	client, status, err := s.acquireHTTPWorkspace(r, initializingPayload(body))
	if err != nil {
		_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
		http.Error(w, err.Error(), status)
		return
	}
	defer s.releaseHTTPWorkspace(client)
	if client.id != "" {
		w.Header().Set("Mcp-Session-Id", client.id)
	}
	_ = controller.SetWriteDeadline(time.Time{})
	ctx := context.WithValue(client.ctx, httpWorkspaceKey{}, client)
	b := s.processPayload(ctx, body)
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if len(b) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(b); err != nil {
		s.audit("HTTP response write failed error=%v", err)
	}
}

func acceptsJSON(accept string) bool {
	if accept == "" {
		return true
	}
	for _, part := range strings.Split(accept, ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if q, present := params["q"]; present {
			quality, err := strconv.ParseFloat(q, 64)
			if err != nil || quality <= 0 || quality > 1 {
				continue
			}
		}
		if media == "application/json" || media == "application/*" || media == "*/*" {
			return true
		}
	}
	return false
}

func authorityHost(authority string) string {
	u, err := url.Parse("//" + authority)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func localHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func funnelHost(host string) bool {
	return strings.HasSuffix(host, ".ts.net") && !strings.ContainsAny(host, " /\\@")
}

func (s *Server) allowedHost(host string) bool {
	if host == "" {
		return false
	}
	if localHost(host) || funnelHost(host) {
		return true
	}
	listen := strings.ToLower(s.cfg.GetString("server", "listen", "127.0.0.1"))
	if host == listen && host != "0.0.0.0" && host != "::" {
		return true
	}
	for _, allowed := range strings.Split(s.cfg.GetString("server", "allowed_hosts", ""), ",") {
		if host == strings.ToLower(strings.TrimSpace(allowed)) {
			return true
		}
	}
	return false
}

func (s *Server) allowedRequest(r *http.Request) bool {
	host := authorityHost(r.Host)
	if !s.allowedHost(host) {
		return false
	}
	origin := r.Header.Get("Origin")
	if len(r.Header.Values("Origin")) > 1 {
		return false
	}
	if origin == "" {
		return true // ordinary server-to-server MCP clients have no Origin
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	originHost := authorityHost(u.Host)
	if localHost(originHost) {
		return true
	}
	// Do not trust Forwarded/X-Forwarded-Host. Funnel must preserve Host;
	// external browser origins must match an explicitly accepted authority.
	return u.Scheme == "https" && originHost == host && s.allowedHost(originHost)
}
