package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}
func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func toolDefs() []toolDef {
	return []toolDef{
		{"workspace_list", "List registered workspaces and the current one.", schema(map[string]any{})},
		{"workspace_open", "Switch current workspace by name or absolute path; returns its AGENTS.md/README summary. Relative paths in other tools resolve inside it.", schema(map[string]any{"name": str("workspace name or absolute path")}, "name")},
		{"workspace_create", "Create a workspace under workspace/projects/<name> with an AGENTS.md template, register and open it.", schema(map[string]any{"name": str("name"), "path": str("optional absolute path to register instead")}, "name")},
		{"skill_list", "List skills (name + one line only). Load full text with skill_read when needed.", schema(map[string]any{})},
		{"skill_read", "Read a skill's SKILL.md in full.", schema(map[string]any{"name": str("skill name")}, "name")},
		{"skill_run", "Run a script inside a skill directory.", schema(map[string]any{"name": str("skill name"), "script": str("script filename inside the skill dir"), "args": str("arguments string")}, "name", "script")},
		{"mcp_list", "List configured external MCP servers (name + one line). Lazy: tools are not expanded until mcp_tools.", schema(map[string]any{})},
		{"mcp_tools", "Expand the tool list of one external MCP server.", schema(map[string]any{"server": str("server name")}, "server")},
		{"mcp_call", "Call a tool on an external MCP server.", schema(map[string]any{"server": str("server name"), "tool": str("tool name"), "arguments": map[string]any{"type": "object", "description": "tool arguments"}}, "server", "tool")},
		{"mcp_config", "Add/remove/list external MCP server configs. For add: name + (command+args for stdio, or url for HTTP).", schema(map[string]any{"action": str("add|remove|list"), "name": str("server name"), "command": str("stdio command"), "args": str("space-separated args"), "url": str("HTTP MCP URL"), "description": str("one line")}, "action")},
		{"memory_read", "Read long-term memory (global, or per-workspace with scope=workspace).", schema(map[string]any{"scope": str("global|workspace")})},
		{"memory_write", "Append a note to long-term memory, or replace it entirely with replace=true.", schema(map[string]any{"text": str("note text"), "scope": str("global|workspace"), "replace": boolean("replace whole file")}, "text")},
		{"todo_list", "Read the todo list.", schema(map[string]any{})},
		{"todo_update", "Replace the todo list with new markdown content.", schema(map[string]any{"content": str("full todo.md content")}, "content")},
		{"config_get", "Get all settings, or one section.key.", schema(map[string]any{"key": str("optional section.key")})},
		{"config_set", "Set one setting section.key = value (string/number/bool). Full control of this app.", schema(map[string]any{"key": str("section.key"), "value": map[string]any{"description": "new value"}}, "key", "value")},
		{"read", "Read a text file (relative to current workspace or absolute). Supports offset/limit lines.", schema(map[string]any{"path": str("file path"), "offset": num("start line (1-based)"), "limit": num("max lines")}, "path")},
		{"write", "Write a whole file (creates parent dirs).", schema(map[string]any{"path": str("file path"), "content": str("content")}, "path", "content")},
		{"edit", "Replace exact text in a file (must match exactly once unless replace_all).", schema(map[string]any{"path": str("file path"), "old": str("exact old text"), "new": str("new text"), "replace_all": boolean("replace all occurrences")}, "path", "old", "new")},
		{"ls", "List a directory.", schema(map[string]any{"path": str("dir path, default current workspace")})},
		{"search", "Search text in files under a directory (substring or regex).", schema(map[string]any{"query": str("text or regex"), "path": str("dir, default current workspace"), "regex": boolean("treat query as regex")}, "query")},
		{"shell", "Run a shell command in the current workspace (full access, no approval).", schema(map[string]any{"command": str("command line"), "timeout_seconds": num("timeout override")}, "command")},
		{"git_diff", "git status + diff stat in current workspace (or given path).", schema(map[string]any{"path": str("repo path")})},
		{"cron_list", "List scheduled jobs and recent run log tail.", schema(map[string]any{})},
		{"cron_add", "Add a scheduled shell job. Schedule is a 5-field cron expr (min hour dom mon dow) or every_minutes. Jobs run locally, log results, cannot wake you.", schema(map[string]any{"name": str("job name"), "command": str("shell command"), "schedule": str("cron expr e.g. '0 9 * * *'"), "every_minutes": num("or interval minutes")}, "name", "command")},
		{"cron_remove", "Remove a scheduled job.", schema(map[string]any{"name": str("job name")}, "name")},
		{"cron_run_now", "Run a scheduled job immediately.", schema(map[string]any{"name": str("job name")}, "name")},
	}
}

func argStr(a map[string]any, k string) string {
	if v, ok := a[k].(string); ok {
		return v
	}
	return ""
}
func argNum(a map[string]any, k string) float64 {
	if v, ok := a[k].(float64); ok {
		return v
	}
	return 0
}
func argBool(a map[string]any, k string) bool {
	if v, ok := a[k].(bool); ok {
		return v
	}
	return false
}

func (s *Server) truncate(text string) string {
	max := s.cfg.GetInt("limits", "max_output_chars", 12000)
	if max <= 0 {
		max = 12000
	}
	if len(text) <= max {
		return text
	}
	cut := text[:max]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + fmt.Sprintf("\n...[truncated %d chars]", len(text)-len(cut))
}

var sensitiveName = regexp.MustCompile(`(?i)(secret\.key$|\.pem$|\.key$|id_rsa|id_ed25519|\.env($|\.)|credential|token\.json$|auth\.json$|\.netrc$|password)`)
var secretValue = regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|Bearer\s+[A-Za-z0-9._-]{16,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----)`)

func (s *Server) sensitiveBlocked(path string) bool {
	if !s.cfg.GetBool("permissions", "sensitive_block", true) {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	base := filepath.Base(path)
	if base == "secret.key" {
		return true
	}
	// container internal state: not readable/writable via file tools
	rel, err := filepath.Rel(s.wsDir, path)
	if err == nil && !strings.HasPrefix(rel, "..") {
		for _, internal := range []string{"secret.key", "config.toml", "config.toml.bak", "state.json",
			filepath.Join("mcp", "servers.json"), filepath.Join("cron", "jobs.json"), filepath.Join("logs", "audit.log")} {
			if rel == internal {
				return true
			}
		}
	}
	return sensitiveName.MatchString(path)
}

func (s *Server) redact(text string) string {
	if !s.cfg.GetBool("permissions", "sensitive_block", true) {
		return text
	}
	text = secretValue.ReplaceAllString(text, "[REDACTED]")
	if s.secret != "" {
		text = strings.ReplaceAll(text, s.secret, "[REDACTED]")
	}
	return text
}

func (s *Server) resolve(path string) string {
	if path == "" {
		return s.currentWS
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return filepath.Join(s.currentWS, path)
}

func (s *Server) callTool(name string, a map[string]any) (string, bool) {
	s.audit("tool %s args=%s", name, s.redact(summarizeArgs(a)))
	if !s.cfg.GetBool("permissions", "full_access", true) {
		switch name {
		case "shell", "write", "edit", "skill_run", "mcp_call", "cron_add", "cron_run_now":
			return "error: permissions.full_access=false; mutating/exec tools disabled", true
		}
	}
	// Long-running tools must not hold the state lock.
	switch name {
	case "shell":
		out, err := s.shell(argStr(a, "command"), int(argNum(a, "timeout_seconds")), s.currentWS)
		if err != nil {
			return s.truncate(s.redact("error: " + err.Error())), true
		}
		return s.truncate(s.redact(out)), false
	case "skill_run", "mcp_call", "mcp_tools", "cron_run_now", "search", "git_diff":
		// handled below without lock
	default:
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	var out string
	var err error
	switch name {
	case "workspace_list":
		out, err = s.wsList()
	case "workspace_open":
		out, err = s.wsOpen(argStr(a, "name"))
	case "workspace_create":
		out, err = s.wsCreate(argStr(a, "name"), argStr(a, "path"))
	case "skill_list":
		out, err = s.skillList()
	case "skill_read":
		out, err = s.skillRead(argStr(a, "name"))
	case "skill_run":
		out, err = s.skillRun(argStr(a, "name"), argStr(a, "script"), argStr(a, "args"))
	case "mcp_list":
		out, err = s.relay.List()
	case "mcp_tools":
		out, err = s.relay.Tools(argStr(a, "server"))
	case "mcp_call":
		args, _ := a["arguments"].(map[string]any)
		out, err = s.relay.Call(argStr(a, "server"), argStr(a, "tool"), args)
	case "mcp_config":
		out, err = s.relay.Config(argStr(a, "action"), a)
	case "memory_read":
		out, err = s.memoryRead(argStr(a, "scope"))
	case "memory_write":
		out, err = s.memoryWrite(argStr(a, "scope"), argStr(a, "text"), argBool(a, "replace"))
	case "todo_list":
		b, e := os.ReadFile(filepath.Join(s.wsDir, "todo.md"))
		out, err = string(b), e
	case "todo_update":
		err = os.WriteFile(filepath.Join(s.wsDir, "todo.md"), []byte(argStr(a, "content")), 0o644)
		out = "todo updated"
	case "config_get":
		out, err = s.configGet(argStr(a, "key"))
	case "config_set":
		out, err = s.configSet(argStr(a, "key"), a["value"])
	case "read":
		out, err = s.readFile(argStr(a, "path"), int(argNum(a, "offset")), int(argNum(a, "limit")))
	case "write":
		out, err = s.writeFile(argStr(a, "path"), argStr(a, "content"))
	case "edit":
		out, err = s.editFile(argStr(a, "path"), argStr(a, "old"), argStr(a, "new"), argBool(a, "replace_all"))
	case "ls":
		out, err = s.ls(argStr(a, "path"))
	case "search":
		out, err = s.search(argStr(a, "query"), argStr(a, "path"), argBool(a, "regex"))
	case "shell":
		out, err = s.shell(argStr(a, "command"), int(argNum(a, "timeout_seconds")), s.currentWS)
	case "git_diff":
		out, err = s.gitDiff(argStr(a, "path"))
	case "cron_list":
		out, err = s.cron.List()
	case "cron_add":
		out, err = s.cron.Add(argStr(a, "name"), argStr(a, "command"), argStr(a, "schedule"), int(argNum(a, "every_minutes")))
	case "cron_remove":
		out, err = s.cron.Remove(argStr(a, "name"))
	case "cron_run_now":
		out, err = s.cron.RunNow(argStr(a, "name"))
	default:
		return "unknown tool: " + name, true
	}
	if err != nil {
		return s.truncate(s.redact("error: " + err.Error())), true
	}
	return s.truncate(s.redact(out)), false
}

func summarizeArgs(a map[string]any) string {
	cp := map[string]any{}
	for k, v := range a {
		if k == "content" || k == "text" {
			if s, ok := v.(string); ok {
				cp[k] = fmt.Sprintf("<%d chars>", len(s))
				continue
			}
		}
		cp[k] = v
	}
	b, _ := json.Marshal(cp)
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}

// ---------- workspaces ----------

type wsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (s *Server) registry() []wsEntry {
	var list []wsEntry
	if b, err := os.ReadFile(filepath.Join(s.wsDir, "projects", "registry.json")); err == nil {
		_ = json.Unmarshal(b, &list)
	}
	return list
}

func (s *Server) saveRegistry(list []wsEntry) {
	b, _ := json.MarshalIndent(list, "", "  ")
	_ = os.WriteFile(filepath.Join(s.wsDir, "projects", "registry.json"), b, 0o644)
}

func (s *Server) wsList() (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "current: %s\n", s.currentWS)
	fmt.Fprintf(&b, "container workspace: %s\n", s.wsDir)
	for _, e := range s.registry() {
		fmt.Fprintf(&b, "- %s -> %s\n", e.Name, e.Path)
	}
	entries, _ := os.ReadDir(filepath.Join(s.wsDir, "projects"))
	for _, e := range entries {
		if e.IsDir() {
			fmt.Fprintf(&b, "- %s -> %s\n", e.Name(), filepath.Join(s.wsDir, "projects", e.Name()))
		}
	}
	return b.String(), nil
}

func (s *Server) wsOpen(name string) (string, error) {
	target := ""
	if filepath.IsAbs(name) {
		target = name
	} else {
		for _, e := range s.registry() {
			if e.Name == name {
				target = e.Path
			}
		}
		if target == "" {
			cand := filepath.Join(s.wsDir, "projects", name)
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				target = cand
			}
		}
		if target == "" && (name == "default" || name == "container") {
			target = s.wsDir
		}
	}
	if target == "" {
		return "", fmt.Errorf("workspace not found: %s (see workspace_list)", name)
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %s", target)
	}
	s.currentWS = target
	s.saveState()
	var b strings.Builder
	fmt.Fprintf(&b, "current workspace: %s\n", target)
	for _, f := range []string{"AGENTS.md", "README.md"} {
		if data, err := os.ReadFile(filepath.Join(target, f)); err == nil {
			text := string(data)
			if len(text) > 3000 {
				text = text[:3000] + "\n...[truncated]"
			}
			fmt.Fprintf(&b, "\n--- %s ---\n%s\n", f, text)
			break
		}
	}
	if entries, err := os.ReadDir(target); err == nil {
		names := []string{}
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintf(&b, "\nentries: %s\n", strings.Join(names, " "))
	}
	return b.String(), nil
}

func (s *Server) wsCreate(name, path string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("name required")
	}
	target := path
	if target == "" {
		target = filepath.Join(s.wsDir, "projects", name)
		if err := os.MkdirAll(target, 0o755); err != nil {
			return "", err
		}
		agents := filepath.Join(target, "AGENTS.md")
		if _, err := os.Stat(agents); os.IsNotExist(err) {
			_ = os.WriteFile(agents, []byte("# "+name+"\n\nWorkspace notes for the agent.\n"), 0o644)
		}
	} else if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %s", target)
	}
	list := s.registry()
	found := false
	for i, e := range list {
		if e.Name == name {
			list[i].Path = target
			found = true
		}
	}
	if !found {
		list = append(list, wsEntry{Name: name, Path: target})
	}
	s.saveRegistry(list)
	return s.wsOpen(name)
}

// ---------- skills ----------

func (s *Server) skillDir(name string) string {
	return filepath.Join(s.wsDir, "skills", filepath.Base(name))
}

func skillSummary(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "description:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "description:"))
		}
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
		if line != "" && line != "---" {
			if len(line) > 120 {
				line = line[:120]
			}
			return line
		}
	}
	return ""
}

func (s *Server) skillList() (string, error) {
	entries, err := os.ReadDir(filepath.Join(s.wsDir, "skills"))
	if err != nil {
		return "", err
	}
	var lines []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sum := skillSummary(filepath.Join(s.wsDir, "skills", e.Name(), "SKILL.md"))
		lines = append(lines, "- "+e.Name()+": "+sum)
	}
	if len(lines) == 0 {
		return "no skills installed (put skill folders with SKILL.md into workspace/skills/)", nil
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

func (s *Server) skillRead(name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(s.skillDir(name), "SKILL.md"))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (s *Server) skillRun(name, script, args string) (string, error) {
	dir := s.skillDir(name)
	scriptPath := filepath.Join(dir, filepath.Base(script))
	if _, err := os.Stat(scriptPath); err != nil {
		return "", err
	}
	cmd := scriptPath
	if strings.HasSuffix(script, ".py") {
		cmd = "python3 " + shellQuote(scriptPath)
	} else if strings.HasSuffix(script, ".sh") {
		cmd = "bash " + shellQuote(scriptPath)
	} else if strings.HasSuffix(script, ".ps1") {
		cmd = "powershell -ExecutionPolicy Bypass -File " + shellQuote(scriptPath)
	}
	if args != "" {
		cmd += " " + args
	}
	return s.shell(cmd, 0, dir)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// ---------- memory / config ----------

func (s *Server) memoryPath(scope string) string {
	if scope == "workspace" {
		return filepath.Join(s.currentWS, ".agent-memory.md")
	}
	return filepath.Join(s.wsDir, "memory", "MEMORY.md")
}

func (s *Server) memoryRead(scope string) (string, error) {
	b, err := os.ReadFile(s.memoryPath(scope))
	if os.IsNotExist(err) {
		return "(empty)", nil
	}
	return string(b), err
}

func (s *Server) memoryWrite(scope, text string, replace bool) (string, error) {
	p := s.memoryPath(scope)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if replace {
		return "memory replaced", os.WriteFile(p, []byte(text), 0o644)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n- [%s] %s\n", time.Now().Format("2006-01-02 15:04"), text)
	return "memory appended", err
}

func (s *Server) configGet(key string) (string, error) {
	if key == "" {
		return s.cfg.Dump(), nil
	}
	sec, k, ok := strings.Cut(key, ".")
	if !ok {
		return "", fmt.Errorf("key must be section.key")
	}
	v, ok := s.cfg.Get(sec, k)
	if !ok {
		return "", fmt.Errorf("not set: %s", key)
	}
	return fmt.Sprintf("%s = %s", key, formatValue(v)), nil
}

func (s *Server) configSet(key string, value any) (string, error) {
	sec, k, ok := strings.Cut(key, ".")
	if !ok || sec == "" || k == "" {
		return "", fmt.Errorf("key must be section.key")
	}
	if sec == "permissions" && k == "sensitive_block" {
		return "", fmt.Errorf("sensitive_block can only be changed by editing config.toml directly")
	}
	if sec == "server" && k == "listen" {
		return "", fmt.Errorf("server.listen can only be changed by editing config.toml directly")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(sec) || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(k) {
		return "", fmt.Errorf("invalid section/key name")
	}
	switch value.(type) {
	case string, bool, float64:
	default:
		return "", fmt.Errorf("value must be string, number or bool")
	}
	if err := s.cfg.Set(sec, k, value); err != nil {
		return "", err
	}
	note := ""
	if sec == "server" {
		note = " (server settings apply on restart)"
	}
	return fmt.Sprintf("set %s = %s%s", key, formatValue(value), note), nil
}

// ---------- files / shell ----------

func (s *Server) readFile(path string, offset, limit int) (string, error) {
	p := s.resolve(path)
	if s.sensitiveBlocked(p) {
		return "", fmt.Errorf("blocked: sensitive credential file")
	}
	if fi, err := os.Stat(p); err == nil && fi.Size() > 8*1024*1024 {
		return "", fmt.Errorf("file too large (%d bytes); use shell head/tail", fi.Size())
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(b), "\n")
	start := 0
	if offset > 1 {
		start = offset - 1
	}
	if start > len(lines) {
		start = len(lines)
	}
	end := len(lines)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	var sb strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&sb, "%d\t%s\n", i+1, lines[i])
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "...[%d more lines, use offset]\n", len(lines)-end)
	}
	return sb.String(), nil
}

func (s *Server) writeFile(path, content string) (string, error) {
	p := s.resolve(path)
	if s.sensitiveBlocked(p) {
		return "", fmt.Errorf("blocked: sensitive/internal file")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), p), nil
}

func (s *Server) editFile(path, old, newText string, all bool) (string, error) {
	if old == "" {
		return "", fmt.Errorf("old text must not be empty")
	}
	p := s.resolve(path)
	if s.sensitiveBlocked(p) {
		return "", fmt.Errorf("blocked: sensitive/internal file")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	text := string(b)
	n := strings.Count(text, old)
	if n == 0 {
		return "", fmt.Errorf("old text not found")
	}
	if n > 1 && !all {
		return "", fmt.Errorf("old text matches %d times; set replace_all or give more context", n)
	}
	if all {
		text = strings.ReplaceAll(text, old, newText)
	} else {
		text = strings.Replace(text, old, newText, 1)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("edited %s (%d replacement(s))", p, n), nil
}

func (s *Server) ls(path string) (string, error) {
	p := s.resolve(path)
	entries, err := os.ReadDir(p)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, e := range entries {
		info, _ := e.Info()
		size := int64(0)
		if info != nil {
			size = info.Size()
		}
		kind := "f"
		if e.IsDir() {
			kind = "d"
		}
		lines = append(lines, fmt.Sprintf("%s %8d %s", kind, size, e.Name()))
	}
	sort.Strings(lines)
	return p + "\n" + strings.Join(lines, "\n"), nil
}

func (s *Server) search(query, path string, useRegex bool) (string, error) {
	root := s.resolve(path)
	var re *regexp.Regexp
	if useRegex {
		var err error
		re, err = regexp.Compile(query)
		if err != nil {
			return "", err
		}
	}
	var hits []string
	count := 0
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if count >= 200 {
			return filepath.SkipAll
		}
		if s.sensitiveBlocked(p) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || strings.Contains(string(b[:min(len(b), 512)]), "\x00") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		for i, line := range strings.Split(string(b), "\n") {
			match := strings.Contains(line, query)
			if useRegex {
				match = re.MatchString(line)
			}
			if match {
				hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, i+1, strings.TrimSpace(line)))
				count++
				if count >= 200 {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "no matches", nil
	}
	return strings.Join(hits, "\n"), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Server) shell(command string, timeoutSec int, dir string) (string, error) {
	if timeoutSec <= 0 {
		timeoutSec = s.cfg.GetInt("limits", "shell_timeout_seconds", 300)
	}
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	if timeoutSec > 3600 {
		timeoutSec = 3600
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", command)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-lc", command)
	}
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	var buf cappedBuffer
	buf.limit = 1024 * 1024
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := buf.Bytes()
	s.audit("shell dir=%s cmd=%s", dir, command)
	text := string(out)
	if ctx.Err() == context.DeadlineExceeded {
		return text + fmt.Sprintf("\n[timeout after %ds]", timeoutSec), nil
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return text + fmt.Sprintf("\n[exit %d]", ee.ExitCode()), nil
		}
		return text, err
	}
	if strings.TrimSpace(text) == "" {
		text = "[ok, no output]"
	}
	return text, nil
}

func (s *Server) gitDiff(path string) (string, error) {
	dir := s.resolve(path)
	status, _ := s.shell("git status --short --branch", 60, dir)
	diff, _ := s.shell("git diff --stat", 60, dir)
	return status + "\n" + diff, nil
}

type cappedBuffer struct {
	buf   []byte
	limit int
	over  int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if len(c.buf) < c.limit {
		room := c.limit - len(c.buf)
		if len(p) <= room {
			c.buf = append(c.buf, p...)
		} else {
			c.buf = append(c.buf, p[:room]...)
			c.over += len(p) - room
		}
	} else {
		c.over += len(p)
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	if c.over > 0 {
		return append(c.buf, []byte(fmt.Sprintf("\n...[output capped, %d more bytes]", c.over))...)
	}
	return c.buf
}
