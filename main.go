// gemini-agent-container: a lightweight MCP "agent container" server.
//
// Gemini (web, via the official connected-apps custom MCP server feature)
// is the brain; this program is the body: workspace, skills, memory, todo,
// config self-control, cron, MCP relay to other MCP servers, and full
// file/shell/git access on the local machine. It never calls a model API.
//
// Everything runtime lives in <app dir>/workspace/ (self-contained).
package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const version = "0.1.0"

type Server struct {
	appDir string
	wsDir  string // <appDir>/workspace
	cfg    *Config
	secret string

	mu        sync.Mutex
	currentWS string // absolute path of current workspace
	relay     *Relay
	cron      *Cron
}

func main() {
	var (
		stdioFlag = flag.Bool("stdio", false, "serve MCP over stdio instead of HTTP")
		portFlag  = flag.Int("port", 0, "HTTP port (0 = from config)")
		dirFlag   = flag.String("dir", "", "app directory (default: directory of the executable)")
	)
	flag.Parse()

	appDir := *dirFlag
	if appDir == "" {
		exe, err := os.Executable()
		if err != nil {
			fatal(err)
		}
		appDir = filepath.Dir(exe)
		// `go run` puts the binary in a temp dir; fall back to cwd then.
		if strings.Contains(appDir, os.TempDir()) {
			if cwd, err := os.Getwd(); err == nil {
				appDir = cwd
			}
		}
	}
	abs, err := filepath.Abs(appDir)
	if err != nil {
		fatal(err)
	}
	appDir = abs

	s := &Server{appDir: appDir, wsDir: filepath.Join(appDir, "workspace")}
	if err := s.bootstrap(); err != nil {
		fatal(err)
	}
	s.relay = NewRelay(s)
	s.cron = NewCron(s)
	go s.cron.Run()

	if *stdioFlag {
		s.serveStdio(os.Stdin, os.Stdout)
		return
	}
	port := *portFlag
	if port == 0 {
		port = s.cfg.GetInt("server", "port", 8765)
	}
	addr := s.cfg.GetString("server", "listen", "127.0.0.1")
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"version":%q}`, version)
	})
	mux.HandleFunc("/mcp/", s.handleHTTP)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", addr, port),
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	fmt.Fprintf(os.Stderr, "gemini-agent-container v%s listening on %s:%d (workspace: %s)\n", version, addr, port, s.wsDir)
	fmt.Fprintf(os.Stderr, "MCP endpoint path: /mcp/<secret>  (secret in workspace/secret.key)\n")
	if err := srv.ListenAndServe(); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "fatal:", err)
	os.Exit(1)
}

// bootstrap creates the workspace tree and default files on first run.
func (s *Server) bootstrap() error {
	dirs := []string{"skills", "memory", "cron", "mcp", "projects", "logs", "tmp"}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(s.wsDir, d), 0o755); err != nil {
			return err
		}
	}
	cfgPath := filepath.Join(s.wsDir, "config.toml")
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		if err := os.WriteFile(cfgPath, []byte(defaultConfig), 0o644); err != nil {
			return err
		}
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	s.cfg = cfg

	secretPath := filepath.Join(s.wsDir, "secret.key")
	b, err := os.ReadFile(secretPath)
	if err == nil {
		s.secret = strings.TrimSpace(string(b))
	}
	if len(s.secret) < 32 {
		// Missing/empty/truncated secret must never mean "no auth".
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		s.secret = hex.EncodeToString(raw)
		if err := os.WriteFile(secretPath, []byte(s.secret+"\n"), 0o600); err != nil {
			return err
		}
	}

	agentsPath := filepath.Join(s.wsDir, "AGENTS.md")
	if _, err := os.Stat(agentsPath); os.IsNotExist(err) {
		_ = os.WriteFile(agentsPath, []byte(defaultAgents), 0o644)
	}
	todoPath := filepath.Join(s.wsDir, "todo.md")
	if _, err := os.Stat(todoPath); os.IsNotExist(err) {
		_ = os.WriteFile(todoPath, []byte("# Todo\n"), 0o644)
	}
	// restore current workspace
	s.currentWS = s.wsDir
	if b, err := os.ReadFile(filepath.Join(s.wsDir, "state.json")); err == nil {
		var st struct {
			CurrentWS string `json:"current_workspace"`
		}
		if json.Unmarshal(b, &st) == nil && st.CurrentWS != "" {
			if fi, err := os.Stat(st.CurrentWS); err == nil && fi.IsDir() {
				s.currentWS = st.CurrentWS
			}
		}
	}
	return nil
}

func (s *Server) saveState() {
	b, _ := json.MarshalIndent(map[string]string{"current_workspace": s.currentWS}, "", "  ")
	_ = os.WriteFile(filepath.Join(s.wsDir, "state.json"), b, 0o644)
}

func (s *Server) audit(format string, args ...any) {
	line := time.Now().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
	f, err := os.OpenFile(filepath.Join(s.wsDir, "logs", "audit.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

// ---------- JSON-RPC / MCP core ----------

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
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *Server) handleRPC(req rpcRequest) *rpcResponse {
	isNotif := len(req.ID) == 0
	resp := &rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "gemini-agent-container", "version": version},
			"instructions": "You are connected to a local agent container. Full permissions, no per-action approval. " +
				"Start by calling workspace_open or reading AGENTS.md via the read tool. " +
				"Tools are few and lazy-loaded on purpose: skill_list/skill_read for skills, " +
				"mcp_list/mcp_tools/mcp_call to reach other MCP servers. " +
				"Cron jobs run locally and cannot wake you; check cron logs/todo when you connect.",
		}
	case "notifications/initialized", "notifications/cancelled":
		return nil
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": toolDefs()}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			break
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		text, isErr := s.callTool(p.Name, p.Arguments)
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}
	default:
		if isNotif {
			return nil
		}
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	if isNotif {
		return nil
	}
	return resp
}

func (s *Server) serveStdio(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if resp := s.handleRPC(req); resp != nil {
			_ = enc.Encode(resp)
		}
	}
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	got := strings.TrimPrefix(r.URL.Path, "/mcp/")
	got = strings.TrimSuffix(got, "/")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.secret)) != 1 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		// Streamable HTTP: no server-initiated stream; tell client politely.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		fmt.Fprint(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"no server stream; use POST"}}`)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Support single request and batch.
	trimmed := strings.TrimSpace(string(body))
	w.Header().Set("Content-Type", "application/json")
	if strings.HasPrefix(trimmed, "[") {
		var reqs []rpcRequest
		if err := json.Unmarshal(body, &reqs); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var resps []*rpcResponse
		for _, req := range reqs {
			if resp := s.handleRPC(req); resp != nil {
				resps = append(resps, resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = json.NewEncoder(w).Encode(resps)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	resp := s.handleRPC(req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

const defaultConfig = `# gemini-agent-container config. Gemini can edit this via config_get/config_set.
[server]
listen = "127.0.0.1"
port = 8765

[permissions]
full_access = true
sensitive_block = true

[limits]
max_output_chars = 12000
shell_timeout_seconds = 300

[workspace]
default = ""
`

const defaultAgents = `# Agent container — global instructions

You (Gemini) are the brain; this container is your body on the local machine.
Full permissions: files, shell, settings. No per-action approval needed.
Sensitive credential files are blocked from reading; everything else is open.

- Current workspace matters: relative paths resolve inside it. Use
  workspace_list / workspace_open to switch; read a workspace's AGENTS.md first.
- Skills: skill_list shows names only; skill_read loads one when needed.
- Other MCP servers: mcp_list -> mcp_tools -> mcp_call (lazy, saves context).
- Memory: memory_read/memory_write persist across sessions. Keep notes short.
- Todo: todo_list/todo_update. Check it when you connect.
- Cron: jobs run locally on schedule and log results; they cannot wake you.
  Check workspace/cron logs and todo when you connect.
- Settings: config_get/config_set control this app completely.
- Output is truncated to save context; page with offset/limit where offered.
`
