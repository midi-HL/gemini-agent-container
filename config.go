package main

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Minimal TOML subset: [section] + key = value (quoted string/int/float/bool).
// Names are bare [A-Za-z0-9_-]+ identifiers; the empty section is the root.
// config_set rewrites the file with a checked .bak backup and header comment.

type Config struct {
	mu   sync.Mutex
	path string
	data map[string]map[string]any
}

func LoadConfig(path string) (*Config, error) {
	c := &Config{path: path, data: map[string]map[string]any{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	section := ""
	for i, raw := range strings.Split(string(b), "\n") {
		lineError := func(err error) (*Config, error) {
			return nil, fmt.Errorf("config %s: line %d: %w", path, i+1, err)
		}
		line, err := configLine(raw)
		if err != nil {
			return lineError(err)
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return lineError(fmt.Errorf("invalid section header"))
			}
			section = strings.TrimSpace(line[1 : len(line)-1])
			if !configNameOK.MatchString(section) {
				return lineError(fmt.Errorf("invalid section name"))
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return lineError(fmt.Errorf("expected key = value"))
		}
		k = strings.TrimSpace(k)
		if !configNameOK.MatchString(k) {
			return lineError(fmt.Errorf("invalid key name"))
		}
		value, err := parseValue(strings.TrimSpace(v))
		if err != nil {
			return lineError(err)
		}
		if c.data[section] == nil {
			c.data[section] = map[string]any{}
		}
		c.data[section][k] = value
	}
	return c, nil
}

var configNameOK = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Strip comments only outside double-quoted (escaped) or single-quoted
// (literal) strings, including comments after section headers.
func configLine(raw string) (string, error) {
	var quote byte
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote == '"' && escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && ch == '\\' {
				escaped = true
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '#':
			return strings.TrimSpace(raw[:i]), nil
		case '"', '\'':
			quote = ch
		}
	}
	if quote != 0 {
		return "", fmt.Errorf("unterminated quoted string")
	}
	return strings.TrimSpace(raw), nil
}

func parseValue(v string) (any, error) {
	if v == "" {
		return nil, fmt.Errorf("value required")
	}
	if v[0] == '"' {
		s, err := strconv.Unquote(v)
		if err != nil {
			return nil, fmt.Errorf("invalid quoted string: %w", err)
		}
		return s, nil
	}
	if v[0] == '\'' {
		if len(v) < 2 || v[len(v)-1] != '\'' || strings.ContainsRune(v[1:len(v)-1], '\'') {
			return nil, fmt.Errorf("invalid literal string")
		}
		return v[1 : len(v)-1], nil
	}
	if v == "true" {
		return true, nil
	}
	if v == "false" {
		return false, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f, nil
	}
	return nil, fmt.Errorf("unsupported value (expected quoted string, number or boolean)")
}

func (c *Config) Get(section, key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.data[section]; ok {
		v, ok := s[key]
		return v, ok
	}
	return nil, false
}

func (c *Config) GetString(section, key, def string) string {
	if v, ok := c.Get(section, key); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return def
}

func (c *Config) GetInt(section, key string, def int) int {
	if v, ok := c.Get(section, key); ok {
		switch n := v.(type) {
		case int64:
			return int(n)
		case float64:
			return int(n)
		}
	}
	return def
}

// Only a missing port uses the default. Check the TOML type and range before
// narrowing to int, including on 32-bit builds.
func (c *Config) httpPort(override int) (int, error) {
	if override != 0 {
		if override < 1 || override > 65535 {
			return 0, fmt.Errorf("HTTP port must be between 1 and 65535")
		}
		return override, nil
	}
	value, present := c.Get("server", "port")
	if !present {
		return 8765, nil
	}
	port, ok := value.(int64)
	if !ok || port < 1 || port > 65535 {
		return 0, fmt.Errorf("server.port must be an integer between 1 and 65535")
	}
	return int(port), nil
}

func (c *Config) GetBool(section, key string, def bool) bool {
	if v, ok := c.Get(section, key); ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}

func (c *Config) Set(section, key string, value any) error {
	if (section != "" && !configNameOK.MatchString(section)) || !configNameOK.MatchString(key) {
		return fmt.Errorf("section/key names must be [A-Za-z0-9_-]+ (empty section means root)")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	data := make(map[string]map[string]any, len(c.data)+1)
	for s, values := range c.data {
		data[s] = make(map[string]any, len(values))
		for k, v := range values {
			data[s][k] = v
		}
	}
	if data[section] == nil {
		data[section] = map[string]any{}
	}
	data[section][key] = value
	if err := c.saveLocked(data); err != nil {
		return err
	}
	c.data = data
	return nil
}

func (c *Config) Dump() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renderLocked()
}

func (c *Config) renderLocked() string {
	return renderConfig(c.data)
}

func renderConfig(data map[string]map[string]any) string {
	var b strings.Builder
	b.WriteString("# gemini-agent-container config. Gemini can edit this via config_get/config_set.\n")
	sections := make([]string, 0, len(data))
	for s := range data {
		sections = append(sections, s)
	}
	sort.Strings(sections)
	for _, s := range sections {
		if s != "" {
			fmt.Fprintf(&b, "\n[%s]\n", s)
		}
		keys := make([]string, 0, len(data[s]))
		for k := range data[s] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", k, formatValue(data[s][k]))
		}
	}
	return b.String()
}

func formatValue(v any) string {
	switch t := v.(type) {
	case string:
		return strconv.Quote(t)
	case bool:
		return strconv.FormatBool(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return strconv.Quote(fmt.Sprint(v))
	}
}

func (c *Config) saveLocked(data map[string]map[string]any) error {
	b, err := os.ReadFile(c.path)
	if err == nil {
		if err := atomicWriteFile(c.path+".bak", b, 0o600, nil); err != nil {
			return fmt.Errorf("backup config %s: %w", c.path, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read config before save %s: %w", c.path, err)
	}
	if err := atomicWriteFile(c.path, []byte(renderConfig(data)), 0o600, nil); err != nil {
		return fmt.Errorf("save config %s: %w", c.path, err)
	}
	return nil
}
