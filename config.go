package main

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Minimal TOML subset: [section] + key = value (string/int/bool).
// Enough for this app's config; comments preserved on rewrite only for
// untouched lines is not attempted — config_set rewrites the whole file
// with a .bak backup, keeping a header comment.

type Config struct {
	mu   sync.Mutex
	path string
	data map[string]map[string]any
}

func LoadConfig(path string) (*Config, error) {
	c := &Config{path: path, data: map[string]map[string]any{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return c, nil
	}
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) >= 2 && strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		// strip inline comment outside quotes (simple)
		if !strings.HasPrefix(v, "\"") {
			if i := strings.Index(v, " #"); i >= 0 {
				v = strings.TrimSpace(v[:i])
			}
		}
		if c.data[section] == nil {
			c.data[section] = map[string]any{}
		}
		c.data[section][k] = parseValue(v)
	}
	return c, nil
}

func parseValue(v string) any {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
		return v[1 : len(v)-1]
	}
	if v == "true" {
		return true
	}
	if v == "false" {
		return false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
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

func (c *Config) GetBool(section, key string, def bool) bool {
	if v, ok := c.Get(section, key); ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}

func (c *Config) Set(section, key string, value any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data[section] == nil {
		c.data[section] = map[string]any{}
	}
	c.data[section][key] = value
	return c.saveLocked()
}

func (c *Config) Dump() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renderLocked()
}

func (c *Config) renderLocked() string {
	var b strings.Builder
	b.WriteString("# gemini-agent-container config. Gemini can edit this via config_get/config_set.\n")
	sections := make([]string, 0, len(c.data))
	for s := range c.data {
		sections = append(sections, s)
	}
	sort.Strings(sections)
	for _, s := range sections {
		if s != "" {
			fmt.Fprintf(&b, "\n[%s]\n", s)
		}
		keys := make([]string, 0, len(c.data[s]))
		for k := range c.data[s] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", k, formatValue(c.data[s][k]))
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

func (c *Config) saveLocked() error {
	if b, err := os.ReadFile(c.path); err == nil {
		_ = os.WriteFile(c.path+".bak", b, 0o644)
	}
	return os.WriteFile(c.path, []byte(c.renderLocked()), 0o644)
}
