package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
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
func integer(desc string, min, max int) map[string]any {
	return map[string]any{"type": "integer", "description": desc, "minimum": float64(min), "maximum": float64(max)}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func enum(desc string, values ...string) map[string]any {
	s := str(desc)
	s["enum"] = values
	return s
}

var cachedToolDefs = buildToolDefs()

func toolDefs() []toolDef { return cachedToolDefs }

func buildToolDefs() []toolDef {
	return []toolDef{
		{"workspace_list", "List registered workspaces and the current one.", schema(map[string]any{})},
		{"workspace_open", "Switch current workspace by name or absolute path; returns its AGENTS.md/README summary. Relative paths in other tools resolve inside it.", schema(map[string]any{"name": str("workspace name or absolute path")}, "name")},
		{"workspace_create", "Create a workspace under workspace/projects/<name> with an AGENTS.md template, register and open it.", schema(map[string]any{"name": str("name"), "path": str("optional absolute path to register instead")}, "name")},
		{"skill_list", "List skills (name + one line only). Load full text with skill_read when needed.", schema(map[string]any{})},
		{"skill_read", "Read a skill's SKILL.md in full.", schema(map[string]any{"name": str("skill name")}, "name")},
		{"skill_run", "Run a script inside a skill directory, passing arguments literally without shell expansion.", schema(map[string]any{"name": str("skill name"), "script": str("script filename inside the skill dir"), "args": map[string]any{"type": []string{"string", "array"}, "items": str("literal argument"), "description": "argument array (preferred); legacy quoted argument string is also accepted"}}, "name", "script")},
		{"mcp_list", "List configured external MCP servers (name + one line). Lazy: tools are not expanded until mcp_tools.", schema(map[string]any{})},
		{"mcp_tools", "Expand the tool list of one external MCP server.", schema(map[string]any{"server": str("server name")}, "server")},
		{"mcp_call", "Call a tool on an external MCP server.", schema(map[string]any{"server": str("server name"), "tool": str("tool name"), "arguments": map[string]any{"type": "object", "description": "tool arguments"}}, "server", "tool")},
		{"mcp_config", "Add/remove/list external MCP server configs. For add: name + (command+args for stdio, or url+headers for HTTP).", schema(map[string]any{"action": enum("add|remove|list", "add", "remove", "list"), "name": str("server name"), "command": str("stdio command"), "args": map[string]any{"type": []string{"string", "array"}, "items": str("literal argument"), "description": "argument array preferred; legacy string uses POSIX quotes/backslash on Unix or Windows command-line quoting on Windows; no shell expansion"}, "url": str("HTTP MCP URL"), "headers": map[string]any{"type": "object", "additionalProperties": str("header value"), "description": "HTTP headers (string values); protocol-managed headers cannot be overridden"}, "description": str("one line")}, "action")},
		{"memory_read", "Read long-term memory (global, or per-workspace with scope=workspace).", schema(map[string]any{"scope": enum("global|workspace", "global", "workspace")})},
		{"memory_write", "Append a note to long-term memory, or replace it entirely with replace=true.", schema(map[string]any{"text": str("note text"), "scope": enum("global|workspace", "global", "workspace"), "replace": boolean("replace whole file")}, "text")},
		{"todo_list", "Read the todo list.", schema(map[string]any{})},
		{"todo_update", "Replace the todo list with new markdown content.", schema(map[string]any{"content": str("full todo.md content")}, "content")},
		{"config_get", "Get all settings, or one section.key.", schema(map[string]any{"key": str("optional section.key")})},
		{"config_set", "Set one setting section.key = value (string/number/bool). Full control of this app.", schema(map[string]any{"key": str("section.key"), "value": map[string]any{"type": []string{"string", "number", "boolean"}, "description": "new value"}}, "key", "value")},
		{"read", "Read a text file (relative to current workspace or absolute). Supports offset/limit lines.", schema(map[string]any{"path": str("file path"), "offset": integer("start line (1-based)", 1, 1<<31-1), "limit": integer("max lines", 1, 1<<20)}, "path")},
		{"write", "Write a whole file (creates parent dirs).", schema(map[string]any{"path": str("file path"), "content": str("content")}, "path", "content")},
		{"edit", "Replace exact text in a file (must match exactly once unless replace_all).", schema(map[string]any{"path": str("file path"), "old": str("exact old text"), "new": str("new text"), "replace_all": boolean("replace all occurrences")}, "path", "old", "new")},
		{"ls", "List a directory.", schema(map[string]any{"path": str("dir path, default current workspace")})},
		{"search", "Search text in files under a directory (substring or regex).", schema(map[string]any{"query": str("text or regex"), "path": str("dir, default current workspace"), "regex": boolean("treat query as regex")}, "query")},
		{"shell", "Run a shell command in the current workspace (full access, no approval).", schema(map[string]any{"command": str("command line"), "timeout_seconds": integer("timeout override", 1, 3600)}, "command")},
		{"git_diff", "git status + diff stat in current workspace (or given path).", schema(map[string]any{"path": str("repo path")})},
		{"cron_list", "List scheduled jobs and recent run log tail.", schema(map[string]any{})},
		{"cron_add", "Add a scheduled shell job. Schedule is a 5-field cron expr (min hour dom mon dow) or every_minutes. Jobs run locally, log results, cannot wake you.", schema(map[string]any{"name": str("job name"), "command": str("shell command"), "schedule": str("cron expr e.g. '0 9 * * *'"), "every_minutes": integer("or interval minutes", 1, 525600)}, "name", "command")},
		{"cron_remove", "Remove a scheduled job.", schema(map[string]any{"name": str("job name")}, "name")},
		{"cron_run_now", "Run a scheduled job immediately.", schema(map[string]any{"name": str("job name")}, "name")},
	}
}

// Validate the same schemas that tools/list advertises. Presence is independent
// of value: an explicit empty content string is a valid write, a missing one is
// not. Unknown properties remain permitted, as in the advertised schemas.
func validateToolArgs(name string, args map[string]any) error {
	if args == nil {
		return fmt.Errorf("arguments must be an object, not null")
	}
	for _, def := range toolDefs() {
		if def.Name == name {
			return validateSchema(def.InputSchema, args, "arguments")
		}
	}
	return fmt.Errorf("unknown tool: %s", name)
}

func validateSchema(s map[string]any, v any, path string) error {
	types, _ := s["type"].([]string)
	if typ, ok := s["type"].(string); ok {
		types = []string{typ}
	}
	matches := len(types) == 0
	for _, typ := range types {
		switch typ {
		case "string":
			_, matches = v.(string)
		case "number":
			n, ok := v.(float64)
			matches = ok && !math.IsNaN(n) && !math.IsInf(n, 0)
		case "integer":
			n, ok := v.(float64)
			matches = ok && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
		case "array":
			switch v.(type) {
			case []any, []string:
				matches = true
			}
		case "boolean":
			_, matches = v.(bool)
		case "object":
			m, ok := v.(map[string]any)
			matches = ok && m != nil
		}
		if matches {
			break
		}
	}
	if !matches {
		return fmt.Errorf("%s must have type %s", path, strings.Join(types, " or "))
	}
	if n, ok := v.(float64); ok {
		if min, ok := s["minimum"].(float64); ok && n < min {
			return fmt.Errorf("%s must be >= %g", path, min)
		}
		if max, ok := s["maximum"].(float64); ok && n > max {
			return fmt.Errorf("%s must be <= %g", path, max)
		}
	}
	if item, ok := s["items"].(map[string]any); ok {
		var values []any
		switch v := v.(type) {
		case []any:
			values = v
		case []string:
			for _, value := range v {
				values = append(values, value)
			}
		}
		for i, value := range values {
			if err := validateSchema(item, value, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	if values, ok := s["enum"].([]string); ok {
		valid := false
		for _, allowed := range values {
			if v == allowed {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("%s must be one of %s", path, strings.Join(values, ", "))
		}
	}
	if object, ok := v.(map[string]any); ok {
		for _, required := range stringList(s["required"]) {
			if _, exists := object[required]; !exists {
				return fmt.Errorf("%s.%s is required", path, required)
			}
		}
		props, _ := s["properties"].(map[string]any)
		for key, value := range object {
			if prop, ok := props[key].(map[string]any); ok {
				if err := validateSchema(prop, value, path+"."+key); err != nil {
					return err
				}
			} else if prop, ok := s["additionalProperties"].(map[string]any); ok {
				if err := validateSchema(prop, value, path+"."+key); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func stringList(v any) []string {
	values, _ := v.([]string)
	return values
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
	return truncateOutput(text, s.outputByteLimit(), 0)
}

// omitted counts bytes already discarded while collecting paginated output.
func truncateOutput(text string, max int, omitted int64) string {
	// Limits are byte budgets. Replace invalid input before fixing only the
	// truncation boundary, so an invalid byte in the middle cannot erase output.
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= max && omitted == 0 {
		return text
	}
	// Making room for the suffix can add another digit to the omitted
	// count. Each retry shortens the prefix by at least one whole rune.
	cut := validUTF8Prefix(text, max)
	for {
		suffix := fmt.Sprintf("\n...[truncated %d bytes]", omitted+int64(len(text)-len(cut)))
		if len(suffix) > max {
			return validUTF8Prefix(text, max)
		}
		if len(cut)+len(suffix) <= max {
			return cut + suffix
		}
		cut = validUTF8Prefix(cut, max-len(suffix))
	}
}

func (s *Server) outputByteLimit() int {
	max := s.cfg.GetInt("limits", "max_output_chars", 12000)
	if max <= 0 {
		max = 12000
	}
	if max > maxResponseBytes/2 {
		max = maxResponseBytes / 2
	}
	return max
}

func validUTF8Prefix(text string, max int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= max {
		return text
	}
	end := max
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func escapeAuditControls(text string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(text, "\uFFFD") {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var sensitiveName = regexp.MustCompile(`(?i)(secret\.key$|\.pem$|\.key$|id_rsa|id_ed25519|\.env($|\.)|credential|token\.json$|auth\.json$|\.netrc$|password)`)
var secretValue = regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{16,}|hf_[A-Za-z0-9]{20,}|Bearer\s+[A-Za-z0-9._-]{16,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----)`)
var credentialAssignment = regexp.MustCompile(`(?i)((?:["']?[a-z0-9_-]*(?:token|password|passwd|secret|api[_-]?key|authorization)["']?)\s*(?:[:=]\s*|\s+))(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;]+)`)
var containerKeyValue = regexp.MustCompile(`(?i)\b[0-9a-f]{48}\b`)

func (s *Server) sensitiveBlocked(path string) bool {
	if !s.cfg.GetBool("permissions", "sensitive_block", true) {
		return false
	}
	original, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	real, err := canonicalPath(original)
	if err != nil {
		return true // fail closed for unresolved/looping links and I/O errors
	}
	root, err := filepath.Abs(s.wsDir)
	if err != nil {
		return true
	}
	realRoot, err := canonicalPath(root)
	if err != nil {
		return true
	}
	protected := make([]string, 0, 30)
	for _, internal := range []string{"secret.key", "config.toml", "config.toml.bak", "state.json",
		filepath.Join("projects", "registry.json"), filepath.Join("mcp", "servers.json"), filepath.Join("cron", "jobs.json"), filepath.Join("logs", "audit.log"), filepath.Join("logs", "audit.log.1")} {
		protected = append(protected, filepath.Join(root, internal), filepath.Join(realRoot, internal))
		// Protect the actual internal file too if that file or its parent is
		// itself a symlink, including access via a different external alias.
		if target, err := canonicalPath(filepath.Join(realRoot, internal)); err == nil {
			protected = append(protected, target)
		}
	}
	for _, candidate := range []string{original, real} {
		if sensitiveName.MatchString(candidate) {
			return true
		}
		for _, internal := range protected {
			if samePath(candidate, internal) {
				return true
			}
		}
	}
	return false
}

func (s *Server) redact(text string) string {
	if !s.cfg.GetBool("permissions", "sensitive_block", true) {
		return text
	}
	return s.redactSensitive(text)
}

func (s *Server) redactSensitive(text string) string {
	if secret := s.currentSecret(); secret != "" {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	text = secretValue.ReplaceAllString(text, "[REDACTED]")
	// Also cover a key from a request that was in flight during rotation.
	text = containerKeyValue.ReplaceAllString(text, "[REDACTED]")
	return credentialAssignment.ReplaceAllString(text, "${1}[REDACTED]")
}

func (s *Server) resolve(workspace, path string) string {
	if path == "" {
		return workspace
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return filepath.Join(workspace, path)
}

type toolCapability uint8

const (
	capRead toolCapability = iota
	capMutate
	capExec
)

// Every advertised tool must have an explicit capability. Unknown tools fail
// closed; mcp_config's list action is the sole read-only action of that tool.
var toolCapabilities = map[string]toolCapability{
	"workspace_list": capRead, "workspace_open": capRead, "workspace_create": capMutate,
	"skill_list": capRead, "skill_read": capRead, "skill_run": capExec,
	"mcp_list": capRead, "mcp_tools": capExec, "mcp_call": capExec, "mcp_config": capMutate,
	"memory_read": capRead, "memory_write": capMutate,
	"todo_list": capRead, "todo_update": capMutate,
	"config_get": capRead, "config_set": capMutate,
	"read": capRead, "write": capMutate, "edit": capMutate, "ls": capRead, "search": capRead,
	"shell": capExec, "git_diff": capExec,
	"cron_list": capRead, "cron_add": capMutate, "cron_remove": capMutate, "cron_run_now": capExec,
}

func (s *Server) checkCapability(name string, args map[string]any) error {
	capability, exists := toolCapabilities[name]
	if !exists {
		return fmt.Errorf("no capability declared for tool %s", name)
	}
	if name == "mcp_config" && argStr(args, "action") == "list" {
		capability = capRead
	}
	if capability != capRead && !s.cfg.GetBool("permissions", "full_access", true) {
		return fmt.Errorf("permissions.full_access=false; mutating/exec tools disabled")
	}
	return nil
}

func (s *Server) callTool(ctx context.Context, name string, a map[string]any) (string, bool) {
	// Apply the same final byte budget to successful results and all errors,
	// including validation and cancellation before dispatch.
	text, failed := s.dispatchTool(ctx, name, a)
	return s.truncate(s.redact(text)), failed
}

func (s *Server) dispatchTool(ctx context.Context, name string, a map[string]any) (string, bool) {
	if err := validateToolArgs(name, a); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := ctx.Err(); err != nil {
		return "error: " + err.Error(), true
	}
	s.audit("tool %s args=%s", name, s.truncate(s.redactSensitive(summarizeArgs(a))))
	// Each call takes exactly one workspace snapshot under the same lock used
	// by workspace_open. Long-running tools release it before doing any work.
	s.mu.Lock()
	workspace := s.currentWS
	if client := requestWorkspace(ctx); client != nil {
		workspace = client.workspace
	}
	if err := s.checkCapability(name, a); err != nil {
		s.mu.Unlock()
		return "error: " + err.Error(), true
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return "error: " + err.Error(), true
	}
	switch name {
	case "shell", "skill_run", "mcp_call", "mcp_tools", "mcp_config", "cron_run_now", "search", "git_diff":
		s.mu.Unlock()
	default:
		defer s.mu.Unlock()
	}
	var out string
	var err error
	switch name {
	case "workspace_list":
		out, err = s.wsList(workspace)
	case "workspace_open":
		out, err = s.wsOpenContext(ctx, argStr(a, "name"))
	case "workspace_create":
		out, err = s.wsCreateContext(ctx, argStr(a, "name"), argStr(a, "path"))
	case "skill_list":
		out, err = s.skillList()
	case "skill_read":
		out, err = s.skillRead(argStr(a, "name"))
	case "skill_run":
		out, err = s.skillRun(ctx, argStr(a, "name"), argStr(a, "script"), a["args"])
	case "mcp_list":
		out, err = s.relay.List()
	case "mcp_tools":
		out, err = s.relay.ToolsContext(ctx, argStr(a, "server"))
	case "mcp_call":
		args, _ := a["arguments"].(map[string]any)
		out, err = s.relay.CallContext(ctx, argStr(a, "server"), argStr(a, "tool"), args)
	case "mcp_config":
		out, err = s.relay.Config(argStr(a, "action"), a)
	case "memory_read":
		out, err = s.memoryRead(workspace, argStr(a, "scope"))
	case "memory_write":
		out, err = s.memoryWrite(workspace, argStr(a, "scope"), argStr(a, "text"), argBool(a, "replace"))
	case "todo_list":
		b, _, e := s.readSafeFile(filepath.Join(s.wsDir, "todo.md"), maxFileBytes)
		out, err = string(b), e
	case "todo_update":
		err = s.writeSafeFile(filepath.Join(s.wsDir, "todo.md"), []byte(argStr(a, "content")), nil)
		out = "todo updated"
	case "config_get":
		out, err = s.configGet(argStr(a, "key"))
	case "config_set":
		out, err = s.configSet(argStr(a, "key"), a["value"])
	case "read":
		out, err = s.readFile(workspace, argStr(a, "path"), int(argNum(a, "offset")), int(argNum(a, "limit")))
	case "write":
		out, err = s.writeFile(workspace, argStr(a, "path"), argStr(a, "content"))
	case "edit":
		out, err = s.editFile(workspace, argStr(a, "path"), argStr(a, "old"), argStr(a, "new"), argBool(a, "replace_all"))
	case "ls":
		out, err = s.ls(workspace, argStr(a, "path"))
	case "search":
		out, err = s.search(ctx, workspace, argStr(a, "query"), argStr(a, "path"), argBool(a, "regex"))
	case "shell":
		out, err = s.shell(ctx, argStr(a, "command"), int(argNum(a, "timeout_seconds")), workspace)
	case "git_diff":
		out, err = s.gitDiff(ctx, workspace, argStr(a, "path"))
	case "cron_list":
		out, err = s.cron.List()
	case "cron_add":
		out, err = s.cron.Add(argStr(a, "name"), argStr(a, "command"), argStr(a, "schedule"), int(argNum(a, "every_minutes")))
	case "cron_remove":
		out, err = s.cron.Remove(argStr(a, "name"))
	case "cron_run_now":
		out, err = s.cron.RunNow(ctx, argStr(a, "name"))
	default:
		return "unknown tool: " + name, true
	}
	if err != nil {
		if out != "" {
			out += "\n"
		}
		return out + "error: " + err.Error(), true
	}
	return out, false
}

func summarizeArgs(a map[string]any) string {
	b, _ := json.Marshal(summarizeArgValue(a))
	return string(b)
}

func summarizeArgValue(value any) any {
	if array, ok := value.([]any); ok {
		cp := make([]any, len(array))
		for i, value := range array {
			cp[i] = summarizeArgValue(value)
		}
		return cp
	}
	a, ok := value.(map[string]any)
	if !ok {
		return value
	}
	cp := map[string]any{}
	for k, v := range a {
		switch strings.ToLower(k) {
		case "old", "new", "value", "args", "arguments", "command", "content", "text", "headers":
			cp[k] = "<omitted>"
			continue
		}
		cp[k] = summarizeArgValue(v)
	}
	return cp
}

// ---------- workspaces ----------

type wsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (s *Server) registry() ([]wsEntry, error) {
	var list []wsEntry
	path := filepath.Join(s.wsDir, "projects", "registry.json")
	b, _, err := readRegularFile(path, maxFileBytes)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read workspace registry: %w", err)
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("parse workspace registry: %w", err)
	}
	if strings.TrimSpace(string(b)) == "null" {
		return nil, fmt.Errorf("workspace registry must be a JSON array")
	}
	seen := make(map[string]bool)
	for _, entry := range list {
		if validateComponent(entry.Name) != nil || !filepath.IsAbs(entry.Path) || seen[entry.Name] {
			return nil, fmt.Errorf("invalid workspace registry entry")
		}
		seen[entry.Name] = true
	}
	return list, nil
}

func (s *Server) saveRegistry(list []wsEntry) error {
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.wsDir, "projects", "registry.json")
	mode := os.FileMode(0o644)
	if fi, err := os.Lstat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("workspace registry must be a regular file")
		}
		mode = fi.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := atomicWriteFile(path, b, mode, nil); err != nil {
		return fmt.Errorf("save workspace registry: %w", err)
	}
	return nil
}

func (s *Server) wsList(workspace string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "current: %s\n", workspace)
	fmt.Fprintf(&b, "container workspace: %s\n", s.wsDir)
	list, err := s.registry()
	if err != nil {
		return "", err
	}
	for _, e := range list {
		fmt.Fprintf(&b, "- %s -> %s\n", e.Name, e.Path)
	}
	entries, err := os.ReadDir(filepath.Join(s.wsDir, "projects"))
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() {
			fmt.Fprintf(&b, "- %s -> %s\n", e.Name(), filepath.Join(s.wsDir, "projects", e.Name()))
		}
	}
	return b.String(), nil
}

func (s *Server) wsOpen(name string) (string, error) {
	return s.wsOpenContext(context.Background(), name)
}

func (s *Server) wsOpenContext(ctx context.Context, name string) (string, error) {
	target := ""
	if filepath.IsAbs(name) {
		target = name
	} else {
		if err := validateComponent(name); err != nil {
			return "", err
		}
		list, err := s.registry()
		if err != nil {
			return "", err
		}
		for _, e := range list {
			if e.Name == name {
				target = e.Path
			}
		}
		if target == "" {
			cand, err := namedPath(filepath.Join(s.wsDir, "projects"), name)
			if err != nil {
				return "", err
			}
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
	return s.openWorkspaceContext(ctx, target)
}

// Called with s.mu held by the tool dispatcher. Stdio persists before publishing;
// HTTP updates only its own session. Creation passes its saved target directly.
func (s *Server) openWorkspace(target string) (string, error) {
	return s.openWorkspaceContext(context.Background(), target)
}

func (s *Server) openWorkspaceContext(ctx context.Context, target string) (string, error) {
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %s", target)
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if client := requestWorkspace(ctx); client != nil {
		client.workspace = target
	} else {
		if err := s.saveState(target); err != nil {
			return "", err
		}
		s.currentWS = target
	}
	var b strings.Builder
	fmt.Fprintf(&b, "current workspace: %s\n", target)
	for _, f := range []string{"AGENTS.md", "README.md"} {
		if data, _, err := s.readSafeFile(filepath.Join(target, f), maxFileBytes); err == nil {
			text := string(data)
			if len(text) > 3000 {
				text = validUTF8Prefix(text, 3000) + "\n...[truncated]"
			}
			fmt.Fprintf(&b, "\n--- %s ---\n%s\n", f, text)
			break
		} else if !os.IsNotExist(err) {
			fmt.Fprintf(&b, "\n%s preview unavailable: %v\n", f, err)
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
	return s.wsCreateContext(context.Background(), name, path)
}

func (s *Server) wsCreateContext(ctx context.Context, name, path string) (string, error) {
	if err := validateComponent(name); err != nil {
		return "", err
	}
	if path != "" && !filepath.IsAbs(path) {
		return "", fmt.Errorf("workspace registration path must be absolute")
	}
	list, err := s.registry()
	if err != nil {
		return "", err
	}
	target := path
	if target == "" {
		target, err = namedPath(filepath.Join(s.wsDir, "projects"), name)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return "", err
		}
		agents := filepath.Join(target, "AGENTS.md")
		if _, err := os.Lstat(agents); os.IsNotExist(err) {
			real, err := s.checkedFilePath(agents)
			if err != nil {
				return "", err
			}
			if err := s.writeSafeFile(agents, []byte("# "+name+"\n\nWorkspace notes for the agent.\n"), &fileSnapshot{path: real}); err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
	} else if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %s", target)
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return "", err
	}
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
	if err := s.saveRegistry(list); err != nil {
		return "", err
	}
	return s.openWorkspaceContext(ctx, target)
}

// ---------- skills ----------

func (s *Server) skillDir(name string) (string, error) {
	return namedPath(filepath.Join(s.wsDir, "skills"), name)
}

func (s *Server) skillSummary(path string) string {
	b, _, err := s.readSafeFile(path, maxFileBytes)
	if err != nil {
		return "(summary unavailable)"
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
				line = validUTF8Prefix(line, 120)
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
		dir, err := s.skillDir(e.Name())
		if err != nil {
			continue
		}
		sum := s.skillSummary(filepath.Join(dir, "SKILL.md"))
		lines = append(lines, "- "+e.Name()+": "+sum)
	}
	if len(lines) == 0 {
		return "no skills installed (put skill folders with SKILL.md into workspace/skills/)", nil
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

func (s *Server) skillRead(name string) (string, error) {
	dir, err := s.skillDir(name)
	if err != nil {
		return "", err
	}
	b, _, err := s.readSafeFile(filepath.Join(dir, "SKILL.md"), maxFileBytes)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (s *Server) skillRun(ctx context.Context, name, script string, args any) (string, error) {
	dir, err := s.skillDir(name)
	if err != nil {
		return "", err
	}
	scriptPath, err := namedPath(dir, script)
	if err != nil {
		return "", err
	}
	scriptPath, err = s.checkedFilePath(scriptPath)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(scriptPath); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("script must be a regular file")
	}
	argv, err := skillArguments(args, runtime.GOOS == "windows")
	if err != nil {
		return "", err
	}
	program := scriptPath
	var prefix []string
	switch strings.ToLower(filepath.Ext(script)) {
	case ".py":
		program = "python3"
		if runtime.GOOS == "windows" {
			program = "python"
		}
		prefix = []string{scriptPath}
	case ".sh":
		program, prefix = "bash", []string{scriptPath}
	case ".ps1":
		program = "pwsh"
		if runtime.GOOS == "windows" {
			program = "powershell"
		}
		prefix = []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", scriptPath}
	case ".bat", ".cmd":
		if runtime.GOOS == "windows" {
			return "", fmt.Errorf("batch scripts require shell; use the shell tool explicitly")
		}
	}
	return s.runCommand(ctx, 0, dir, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, program, append(prefix, argv...)...)
	})
}

// ---------- memory / config ----------

func (s *Server) memoryPath(workspace, scope string) string {
	if scope == "workspace" {
		return filepath.Join(workspace, ".agent-memory.md")
	}
	return filepath.Join(s.wsDir, "memory", "MEMORY.md")
}

func (s *Server) memoryRead(workspace, scope string) (string, error) {
	if err := validateMemoryScope(scope); err != nil {
		return "", err
	}
	b, _, err := s.readSafeFile(s.memoryPath(workspace, scope), maxFileBytes)
	if os.IsNotExist(err) {
		return "(empty)", nil
	}
	return string(b), err
}

func (s *Server) memoryWrite(workspace, scope, text string, replace bool) (string, error) {
	if err := validateMemoryScope(scope); err != nil {
		return "", err
	}
	p := s.memoryPath(workspace, scope)
	if replace {
		return "memory replaced", s.writeSafeFile(p, []byte(text), nil)
	}
	b, snapshot, err := s.readSafeFile(p, maxFileBytes)
	if os.IsNotExist(err) {
		real, err := s.checkedFilePath(p)
		if err != nil {
			return "", err
		}
		snapshot = &fileSnapshot{path: real}
	} else if err != nil {
		return "", err
	}
	b = append(b, fmt.Sprintf("\n- [%s] %s\n", time.Now().Format("2006-01-02 15:04"), text)...)
	if len(b) > maxFileBytes {
		return "", fmt.Errorf("memory too large (maximum %d bytes)", maxFileBytes)
	}
	return "memory appended", s.writeSafeFile(p, b, snapshot)
}

func validateMemoryScope(scope string) error {
	if scope != "" && scope != "global" && scope != "workspace" {
		return fmt.Errorf("scope must be global or workspace")
	}
	return nil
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
	if !s.cfg.GetBool("permissions", "full_access", true) {
		return "", fmt.Errorf("permissions.full_access=false; config_set disabled")
	}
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
	if sec == "permissions" && k == "full_access" {
		if _, ok := value.(bool); !ok {
			return "", fmt.Errorf("permissions.full_access must be boolean")
		}
	}
	var max float64
	switch key {
	case "server.port":
		max = 65535
	case "limits.shell_timeout_seconds":
		max = 3600
	case "limits.max_output_chars":
		max = maxResponseBytes / 2
	}
	if max != 0 {
		n, ok := value.(float64)
		if !ok || math.IsNaN(n) || n < 1 || n > max || math.Trunc(n) != n {
			return "", fmt.Errorf("%s must be an integer between 1 and %g", key, max)
		}
		if key == "server.port" {
			value = int64(n) // JSON numbers arrive as float64, TOML integers as int64.
		}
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

func (s *Server) readFile(workspace, path string, offset, limit int) (string, error) {
	p := s.resolve(workspace, path)
	b, _, err := s.readSafeFile(p, maxFileBytes)
	if err != nil {
		return "", err
	}
	// Filter complete values before cutting output; a credential spanning the
	// output boundary must not leave its prefix in the result or audit trail.
	text := s.redact(string(b))
	budget := s.outputByteLimit()
	var sb strings.Builder
	emitted := 0
	for lineNumber := 1; ; lineNumber++ {
		line, rest, more := strings.Cut(text, "\n")
		if lineNumber >= offset {
			if limit > 0 && emitted >= limit {
				return withReadNotice(sb.String(), "...[more lines, use offset]\n", budget), nil
			}
			if !appendBounded(&sb, strconv.Itoa(lineNumber)+"\t", budget) ||
				!appendBounded(&sb, line, budget) || !appendBounded(&sb, "\n", budget) {
				return withReadNotice(sb.String(), "\n...[truncated; use offset/limit]\n", budget), nil
			}
			emitted++
		}
		if !more {
			break
		}
		text = rest
	}
	return sb.String(), nil
}

func withReadNotice(text, notice string, budget int) string {
	if len(notice) > budget {
		return text // appendBounded already enforced the budget
	}
	return validUTF8Prefix(text, budget-len(notice)) + notice
}

func appendBounded(b *strings.Builder, text string, budget int) bool {
	remaining := budget - b.Len()
	if remaining < 0 {
		return false
	}
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= remaining {
		b.WriteString(text)
		return true
	}
	b.WriteString(validUTF8Prefix(text, remaining))
	return false
}

func (s *Server) writeFile(workspace, path, content string) (string, error) {
	p := s.resolve(workspace, path)
	if err := s.writeSafeFile(p, []byte(content), nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), p), nil
}

func (s *Server) editFile(workspace, path, old, newText string, all bool) (string, error) {
	if old == "" {
		return "", fmt.Errorf("old text must not be empty")
	}
	p := s.resolve(workspace, path)
	b, snapshot, err := s.readSafeFile(p, maxFileBytes)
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
	if err := s.writeSafeFile(p, []byte(text), snapshot); err != nil {
		return "", err
	}
	return fmt.Sprintf("edited %s (%d replacement(s))", p, n), nil
}

func (s *Server) ls(workspace, path string) (string, error) {
	p := s.resolve(workspace, path)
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

func (s *Server) search(ctx context.Context, workspace, query, path string, useRegex bool) (string, error) {
	root := s.resolve(workspace, path)
	if s.sensitiveBlocked(root) {
		return "", errSensitiveFile
	}
	realRoot, err := canonicalPath(root)
	if err != nil {
		return "", err
	}
	rootInfo, err := os.Stat(realRoot)
	if err != nil {
		return "", err
	}
	if !rootInfo.IsDir() && !rootInfo.Mode().IsRegular() {
		return "", fmt.Errorf("search root must be a directory or regular file")
	}
	var re *regexp.Regexp
	if useRegex {
		var err error
		re, err = regexp.Compile(query)
		if err != nil {
			return "", err
		}
	}
	var hits strings.Builder
	outputBudget := s.outputByteLimit()
	outputFull := false
	count := 0
	skipped := 0
	reasons := map[string]int{}
	noteSkip := func(reason string) {
		skipped++
		reasons[reason]++
	}
	// Walk the real root (WalkDir does not descend into a symlinked root).
	err = filepath.WalkDir(realRoot, func(p string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if samePath(p, realRoot) {
				return err
			}
			noteSkip("I/O errors")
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
			noteSkip("sensitive files")
			return nil
		}
		b, _, err := s.readSafeFile(p, maxSearchBytes)
		if err != nil {
			if samePath(p, realRoot) {
				return err
			}
			noteSkip("unreadable, non-regular or oversized files")
			return nil
		}
		if strings.Contains(string(b[:min(len(b), 512)]), "\x00") {
			return nil
		}
		rel, _ := filepath.Rel(realRoot, p)
		text := string(b)
		for i := 0; ; i++ {
			line, rest, more := strings.Cut(text, "\n")
			match := strings.Contains(line, query)
			if useRegex {
				match = re.MatchString(line)
			}
			if match {
				// Redact a complete matching line before limiting it. Do not
				// accumulate 200 potentially multi-megabyte matching lines.
				if (count > 0 && !appendBounded(&hits, "\n", outputBudget)) ||
					!appendBounded(&hits, s.redact(fmt.Sprintf("%s:%d: ", rel, i+1)), outputBudget) ||
					!appendBounded(&hits, s.redact(strings.TrimSpace(line)), outputBudget) {
					outputFull = true
					return filepath.SkipAll
				}
				count++
				if count >= 200 {
					break
				}
			}
			if !more {
				break
			}
			text = rest
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	out := hits.String()
	if out == "" {
		out = "no matches"
	}
	if skipped > 0 || count >= 200 || outputFull {
		var details []string
		for reason, n := range reasons {
			details = append(details, fmt.Sprintf("%s: %d", reason, n))
		}
		if count >= 200 {
			details = append(details, "200-match limit reached")
		}
		if outputFull {
			details = append(details, "output byte limit reached")
		}
		sort.Strings(details)
		out = fmt.Sprintf("[partial search: skipped %d item(s); %s]\n", skipped, strings.Join(details, "; ")) + out
	}
	return validUTF8Prefix(out, outputBudget), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Server) shell(parent context.Context, command string, timeoutSec int, dir string) (string, error) {
	return s.runCommand(parent, timeoutSec, dir, func(ctx context.Context) *exec.Cmd {
		if runtime.GOOS == "windows" {
			return exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", command)
		}
		return exec.CommandContext(ctx, "bash", "-lc", command)
	})
}

func (s *Server) runCommand(parent context.Context, timeoutSec int, dir string, build func(context.Context) *exec.Cmd) (string, error) {
	if timeoutSec <= 0 {
		timeoutSec = s.cfg.GetInt("limits", "shell_timeout_seconds", 300)
	}
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	if timeoutSec > 3600 {
		timeoutSec = 3600
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeoutSec)*time.Second)
	defer cancel()
	cmd := build(ctx)
	configureCommand(cmd)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	var buf cappedBuffer
	buf.limit = 1024 * 1024
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := runCommandWithTreeCancellation(ctx, cmd)
	out := buf.Bytes()
	// Command bodies and argv may contain credentials. Record metadata only;
	// the dispatcher already logs a field-filtered argument summary.
	s.audit("exec dir=%s program=%s argc=%d failed=%t", dir, cmd.Path, len(cmd.Args)-1, err != nil)
	text := string(out)
	if ctx.Err() == context.DeadlineExceeded {
		return text, fmt.Errorf("timeout/cancellation deadline (limit %ds): %w", timeoutSec, errors.Join(ctx.Err(), err))
	}
	if ctx.Err() != nil {
		return text, errors.Join(ctx.Err(), err)
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return text, fmt.Errorf("command exited with code %d: %w", ee.ExitCode(), err)
		}
		return text, err
	}
	if strings.TrimSpace(text) == "" {
		text = "[ok, no output]"
	}
	return text, nil
}

func runCommandWithTreeCancellation(ctx context.Context, cmd *exec.Cmd) error {
	afterStart, cleanup, err := prepareCommandTree(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	cancelTree := cmd.Cancel
	if cancelTree == nil {
		cancelTree = func() error { return cmd.Process.Kill() }
	}
	// os/exec stops watching Context once the immediate process exits, even
	// when Wait is still draining inherited pipes. Own the tree watcher until
	// Wait finishes instead, and avoid racing two cancellation callbacks.
	cmd.Cancel = nil
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := afterStart(); err != nil {
		_ = cancelTree()
		_ = cmd.Process.Kill() // assignment may have failed before joining the tree
		_ = cmd.Wait()
		return err
	}
	type cancellation struct {
		attempted bool
		err       error
	}
	finished := make(chan struct{})
	cancelled := make(chan cancellation, 1)
	go func() {
		select {
		case <-ctx.Done():
			cancelled <- cancellation{true, cancelTree()}
		case <-finished:
			cancelled <- cancellation{}
		}
	}()
	err = cmd.Wait()
	close(finished)
	result := <-cancelled
	if !result.attempted && (ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay)) {
		result.err = cancelTree()
	}
	if errors.Is(result.err, os.ErrProcessDone) {
		result.err = nil
	}
	return errors.Join(err, result.err)
}

func (s *Server) gitDiff(ctx context.Context, workspace, path string) (string, error) {
	dir := s.resolve(workspace, path)
	status, err := s.runCommand(ctx, 60, dir, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "git", "--no-optional-locks", "status", "--short", "--branch")
	})
	if err != nil {
		return status, fmt.Errorf("git status: %w", err)
	}
	diff, err := s.runCommand(ctx, 60, dir, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "git", "--no-optional-locks", "diff", "--stat")
	})
	if err != nil {
		return status + "\n" + diff, fmt.Errorf("git diff: %w", err)
	}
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
