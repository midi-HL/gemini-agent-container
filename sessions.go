package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const (
	maxHTTPSessions = 256
	httpSessionIdle = 30 * time.Minute
)

// Workspace state is shared only by requests carrying the same opaque MCP
// session ID. Its fields and the session map are protected by Server.mu.
type httpWorkspace struct {
	id        string
	workspace string
	lastUsed  time.Time
	inFlight  int
	ctx       context.Context
	cancel    context.CancelFunc
}

type httpWorkspaceKey struct{}

func requestWorkspace(ctx context.Context) *httpWorkspace {
	client, _ := ctx.Value(httpWorkspaceKey{}).(*httpWorkspace)
	return client
}

func requestScope(ctx context.Context) string {
	if client := requestWorkspace(ctx); client != nil {
		// Stateless requests deliberately have different scopes, even when
		// their IDs coincide. Cancellation across HTTP calls needs a session.
		return fmt.Sprintf("http:%p:", client)
	}
	return "" // stdio retains its one-stream request namespace
}

func requestIDKey(ctx context.Context, id json.RawMessage) string {
	key, _ := idKey(id)
	return requestScope(ctx) + key
}

func initializingPayload(body []byte) bool {
	req, response, failure := parseRequest(body)
	if failure != nil || response || req.Method != "initialize" || len(req.ID) == 0 {
		return false
	}
	var params struct{ ProtocolVersion string }
	return json.Unmarshal(req.Params, &params) == nil && params.ProtocolVersion != ""
}

func sessionHeader(r *http.Request) (string, error) {
	values := r.Header.Values("Mcp-Session-Id")
	if len(values) == 0 {
		return "", nil
	}
	if len(values) != 1 || len(values[0]) != 48 {
		return "", fmt.Errorf("invalid Mcp-Session-Id")
	}
	if _, err := hex.DecodeString(values[0]); err != nil {
		return "", fmt.Errorf("invalid Mcp-Session-Id")
	}
	return values[0], nil
}

func (s *Server) acquireHTTPWorkspace(r *http.Request, initialize bool) (*httpWorkspace, int, error) {
	id, err := sessionHeader(r)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, client := range s.clients {
		if client.inFlight == 0 && now.Sub(client.lastUsed) >= httpSessionIdle {
			if client.cancel != nil {
				client.cancel()
			}
			delete(s.clients, key)
		}
	}
	if id != "" {
		client := s.clients[id]
		if client == nil {
			return nil, http.StatusNotFound, fmt.Errorf("unknown or expired MCP session; initialize again")
		}
		client.inFlight++
		return client, 0, nil
	}
	client := &httpWorkspace{workspace: s.wsDir, lastUsed: now, inFlight: 1}
	if !initialize {
		// Clients that omit a session still work, but every payload starts at
		// the container root. workspace_open can affect later entries of this
		// payload only, never another client's subsequent request.
		client.ctx, client.cancel = context.WithCancel(s.baseContext())
		return client, 0, nil
	}
	if len(s.clients) >= maxHTTPSessions {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("MCP session limit reached")
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("could not allocate MCP session")
	}
	client.id = hex.EncodeToString(raw[:])
	client.ctx, client.cancel = context.WithCancel(s.baseContext())
	if s.clients == nil {
		s.clients = make(map[string]*httpWorkspace)
	}
	s.clients[client.id] = client
	return client, 0, nil
}

func (s *Server) releaseHTTPWorkspace(client *httpWorkspace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	client.inFlight--
	client.lastUsed = time.Now()
	if client.id == "" {
		client.cancel()
	}
}

func (s *Server) deleteHTTPSession(w http.ResponseWriter, r *http.Request) {
	id, err := sessionHeader(r)
	if err != nil || id == "" {
		http.Error(w, "DELETE requires a valid Mcp-Session-Id", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	client := s.clients[id]
	delete(s.clients, id)
	s.mu.Unlock()
	if client == nil {
		http.Error(w, "unknown MCP session", http.StatusNotFound)
		return
	}
	client.cancel()
	w.WriteHeader(http.StatusNoContent)
}
