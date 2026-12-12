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
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const version = "0.1.1"

const (
	maxBodyBytes     = 16 * 1024 * 1024
	maxBatchRequests = 32
	maxResponseBytes = 1024 * 1024
	maxInFlight      = 32
	maxRPCDuration   = time.Hour + 10*time.Second
	maxAuditBytes    = 5 * 1024 * 1024
)

type Server struct {
	appDir string
	wsDir  string // <appDir>/workspace
	cfg    *Config

	ctx context.Context

	secretMu      sync.RWMutex
	secret        string
	secretInfo    os.FileInfo
	secretErrTime time.Time

	auditMu      sync.Mutex
	auditErrTime time.Time
	auditFailed  bool

	requestSlots chan struct{}
	activeMu     sync.Mutex
	active       map[string]context.CancelFunc

	mu        sync.Mutex
	currentWS string                    // stdio workspace, absolute; protected by mu after bootstrap
	clients   map[string]*httpWorkspace // HTTP workspaces; also protected by mu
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
	if err := run(*stdioFlag, *portFlag, *dirFlag); err != nil {
		fatal(err)
	}
}

func run(stdio bool, port int, appDir string) (runErr error) {
	if appDir == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		appDir = filepath.Dir(exe)
	}
	abs, err := filepath.Abs(appDir)
	if err != nil {
		return err
	}
	appDir = abs

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	s := &Server{appDir: appDir, wsDir: filepath.Join(appDir, "workspace"), ctx: ctx}
	if err := s.bootstrap(); err != nil {
		return err
	}
	s.relay = NewRelay(s)
	s.cron, err = NewCron(s)
	if err != nil {
		return err
	}
	cronDone := make(chan struct{})
	go func() {
		defer close(cronDone)
		s.cron.Run(ctx)
	}()
	s.audit("lifecycle start pid=%d stdio=%t version=%s", os.Getpid(), stdio, version)
	defer func() {
		cancel()
		<-cronDone
		s.cron.Stop()
		s.relay.Close()
		if runErr != nil {
			s.audit("lifecycle exit error=%v", runErr)
		}
		s.audit("lifecycle stopped pid=%d", os.Getpid())
		fmt.Fprintln(os.Stderr, "gemini-agent-container stopped")
	}()

	if stdio {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = os.Stdin.Close() // unblock a pending stdio read on shutdown
			case <-done:
			}
		}()
		err := s.serveStdio(ctx, os.Stdin, os.Stdout)
		if ctx.Err() != nil {
			s.audit("lifecycle shutdown reason=signal")
			return nil
		}
		if err != nil {
			s.audit("lifecycle shutdown reason=stdio_error error=%v", err)
			return err
		}
		s.audit("lifecycle shutdown reason=stdio_eof")
		return nil
	}
	if port == 0 {
		port = s.cfg.GetInt("server", "port", 8765)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("HTTP port must be between 1 and 65535")
	}
	host := s.cfg.GetString("server", "listen", "127.0.0.1")
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.audit("lifecycle listen failed error=%v", err)
		return err
	}
	srv := s.httpServer(addr)
	fmt.Fprintf(os.Stderr, "gemini-agent-container v%s listening on %s (workspace: %s)\n", version, ln.Addr(), s.wsDir)
	fmt.Fprintln(os.Stderr, "MCP endpoint path: /mcp/<secret>  (secret in workspace/secret.key)")
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		s.audit("lifecycle shutdown reason=http_error error=%v", err)
		return err
	case <-ctx.Done():
		s.audit("lifecycle shutdown reason=signal")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
			return fmt.Errorf("HTTP shutdown: %w", err)
		}
		return nil
	}
}

func (s *Server) baseContext() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *Server) httpServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		s.auditMu.Lock()
		degraded := s.auditFailed
		s.auditMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"version":%q,"audit_degraded":%t}`, version, degraded)
	})
	mux.HandleFunc("/mcp/", s.handleHTTP)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	return &http.Server{
		Addr:              addr,
		Handler:           s.limitHTTP(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		// A fixed write timeout also covers tool execution. Instead, set a
		// short write deadline only when the response is ready (see rpc.go).
		WriteTimeout: 0,
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "fatal:", err)
	os.Exit(1)
}

// bootstrap creates the workspace tree and default files on first run.
func (s *Server) bootstrap() error {
	dirs := []string{"skills", "memory", "cron", "mcp", "projects", "logs", "tmp"}
	if err := os.MkdirAll(s.wsDir, 0o700); err != nil {
		return err
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(s.wsDir, d), 0o755); err != nil {
			return err
		}
	}
	cfgPath := filepath.Join(s.wsDir, "config.toml")
	if err := createDefault(cfgPath, defaultConfig); err != nil {
		return err
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	s.cfg = cfg

	secretPath := filepath.Join(s.wsDir, "secret.key")
	// Exclusive creation ensures concurrent bootstraps never overwrite each
	// other's key. An incomplete/invalid existing file fails explicitly.
	f, err := os.OpenFile(secretPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			_ = f.Close()
			return err
		}
		_, writeErr := io.WriteString(f, hex.EncodeToString(raw)+"\n")
		if writeErr == nil {
			writeErr = f.Sync()
		}
		closeErr := f.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	s.secret, s.secretInfo, err = readSecret(secretPath)
	if err != nil {
		return fmt.Errorf("secret.key: %w (expected an existing 48-digit hexadecimal key; repair it explicitly)", err)
	}
	if err := createDefault(filepath.Join(s.wsDir, "AGENTS.md"), defaultAgents); err != nil {
		return err
	}
	if err := createDefault(filepath.Join(s.wsDir, "todo.md"), "# Todo\n"); err != nil {
		return err
	}
	// restore current workspace
	s.currentWS = s.wsDir
	if b, err := os.ReadFile(filepath.Join(s.wsDir, "state.json")); err == nil {
		var st struct {
			CurrentWS string `json:"current_workspace"`
		}
		if err := json.Unmarshal(b, &st); err != nil {
			return fmt.Errorf("read state.json: %w", err)
		}
		if st.CurrentWS != "" {
			if fi, err := os.Stat(st.CurrentWS); err == nil && fi.IsDir() {
				s.currentWS, err = filepath.Abs(st.CurrentWS)
				if err != nil {
					return err
				}
			} else {
				fmt.Fprintln(os.Stderr, "warning: saved workspace unavailable; using container workspace")
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read state.json: %w", err)
	}
	s.requestSlots = make(chan struct{}, maxInFlight)
	s.active = make(map[string]context.CancelFunc)
	return nil
}

func createDefault(path, content string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if os.IsExist(err) {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("bootstrap: %s must be a regular file", filepath.Base(path))
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(f, content)
	return errors.Join(writeErr, f.Close())
}

// secureFile tightens existing files as well as newly created ones. Windows
// permissions are best-effort: chmod there cannot express a POSIX-style ACL.
func secureFile(f *os.File) error {
	err := f.Chmod(0o600)
	if runtime.GOOS == "windows" {
		return nil
	}
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0o600 {
		return fmt.Errorf("could not enforce file mode 0600")
	}
	return nil
}

func readSecret(path string) (string, os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 128 {
		return "", nil, fmt.Errorf("must be a regular file of at most 128 bytes")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	if err := secureFile(f); err != nil {
		return "", nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil {
		return "", nil, err
	}
	key := strings.TrimSpace(string(b))
	if len(b) > 128 || len(key) != 48 {
		return "", nil, fmt.Errorf("must contain exactly 48 hexadecimal digits")
	}
	if _, err := hex.DecodeString(key); err != nil {
		return "", nil, fmt.Errorf("must contain exactly 48 hexadecimal digits")
	}
	fi, err = f.Stat()
	return key, fi, err
}

func (s *Server) currentSecret() string {
	s.secretMu.RLock()
	defer s.secretMu.RUnlock()
	return s.secret
}

func (s *Server) reloadSecret() string {
	s.secretMu.Lock()
	path := filepath.Join(s.wsDir, "secret.key")
	fi, err := os.Lstat(path)
	changed := err != nil || s.secretInfo == nil || !os.SameFile(fi, s.secretInfo) ||
		!fi.ModTime().Equal(s.secretInfo.ModTime()) || fi.Size() != s.secretInfo.Size() || fi.Mode() != s.secretInfo.Mode()
	if changed && err == nil {
		var key string
		key, fi, err = readSecret(path)
		if err == nil {
			s.secret, s.secretInfo = key, fi
		}
	}
	key := s.secret
	logError := err != nil && time.Since(s.secretErrTime) >= time.Minute
	if logError {
		s.secretErrTime = time.Now()
	}
	s.secretMu.Unlock()
	if logError {
		fmt.Fprintln(os.Stderr, "warning: secret reload failed; keeping last valid key:", err)
		s.audit("secret reload failed error=%v", err)
	} else if changed && err == nil {
		s.audit("secret reloaded")
	}
	return key
}

func (s *Server) saveState(workspace string) error {
	b, err := json.MarshalIndent(map[string]string{"current_workspace": workspace}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.wsDir, ".state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	_, writeErr := f.Write(b)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(s.wsDir, "state.json")); err != nil {
		return fmt.Errorf("save state.json: %w", err)
	}
	return nil
}

func (s *Server) audit(format string, args ...any) {
	// Redact BEFORE truncating: a token crossing a truncation boundary must
	// never leave a raw prefix on disk. This applies even if output filtering
	// is disabled in config.toml.
	text := escapeAuditControls(s.redactSensitive(fmt.Sprintf(format, args...)))
	if len(text) > 16*1024 {
		text = validUTF8Prefix(text, 16*1024) + "...[audit entry truncated]"
	}
	line := time.Now().Format(time.RFC3339) + " " + text + "\n"
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	err := s.writeAudit(line)
	s.auditFailed = err != nil
	if err != nil && time.Since(s.auditErrTime) >= time.Minute {
		s.auditErrTime = time.Now()
		fmt.Fprintln(os.Stderr, "audit write failed:", s.redactSensitive(err.Error()))
	}
}

func (s *Server) writeAudit(line string) error {
	path := filepath.Join(s.wsDir, "logs", "audit.log")
	open := func(path string, flags int) (*os.File, error) {
		if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("audit log must be a regular file")
		} else if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		f, err := os.OpenFile(path, flags, 0o600)
		if err != nil {
			return nil, err
		}
		if err := secureFile(f); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
	if _, err := os.Lstat(path + ".1"); err == nil {
		f, err := open(path+".1", os.O_WRONLY)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := open(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if fi.Size()+int64(len(line)) > maxAuditBytes {
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Remove(path + ".1"); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
		f, err = open(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY)
		if err != nil {
			return err
		}
	}
	_, writeErr := f.WriteString(line)
	return errors.Join(writeErr, f.Close())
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
