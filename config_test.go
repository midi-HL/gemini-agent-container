package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestConfigSetServerPort(t *testing.T) {
	s := testServer(t)
	before := s.cfg.Dump()
	set := func(value any) (string, bool) {
		return s.callTool(context.Background(), "config_set", map[string]any{"key": "server.port", "value": value})
	}
	for _, value := range []any{"8765", false, 8765.9, -1.0, 0.0, 65536.0, 1e30} {
		if out, failed := set(value); !failed || !strings.Contains(out, "server.port") {
			t.Errorf("invalid port %v: failed=%t output=%q", value, failed, out)
		}
	}
	if s.cfg.Dump() != before {
		t.Fatal("invalid port changed configuration")
	}
	if _, err := os.Stat(s.cfg.path + ".bak"); !os.IsNotExist(err) {
		t.Fatal("rejected port reached persistence")
	}
	for _, port := range []int{1, 65535} {
		if out, failed := set(float64(port)); failed {
			t.Fatalf("rejected valid port %d: %s", port, out)
		}
		reloaded, err := LoadConfig(s.cfg.path)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := reloaded.Get("server", "port"); got != int64(port) {
			t.Errorf("persisted port = %#v, want integer %d", got, port)
		}
	}
}

func TestStartupRejectsInvalidServerPort(t *testing.T) {
	for _, value := range []string{`"8765"`, "true", "8765.9", "8765.0", "0", "-1", "65536", "4294976061"} {
		t.Run(value, func(t *testing.T) {
			// A malformed host also prevents binding if port validation regresses.
			dir := t.TempDir()
			ws := filepath.Join(dir, "workspace")
			if err := os.Mkdir(ws, 0o700); err != nil {
				t.Fatal(err)
			}
			config := "[server]\nlisten = \"invalid host\"\nport = " + value + "\n"
			if err := os.WriteFile(filepath.Join(ws, "config.toml"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(false, 0, dir); err == nil || !strings.Contains(err.Error(), "server.port") {
				t.Fatalf("expected port error for %s, got %v", value, err)
			}
		})
	}
}

func TestHTTPPortSelection(t *testing.T) {
	c := configFixture(t, "[other]\nport = 12.5\n")
	if got, err := c.httpPort(0); got != 8765 || err != nil || c.GetInt("other", "port", 0) != 12 {
		t.Fatalf("missing port default or unrelated GetInt changed: %d, %v", got, err)
	}
	c = configFixture(t, "[server]\nport = 1234\n")
	if got, err := c.httpPort(0); got != 1234 || err != nil {
		t.Fatalf("zero flag ignored configured port: %d, %v", got, err)
	}
	for _, flag := range []int{1, 65535, -1, 65536} {
		got, err := c.httpPort(flag)
		if flag < 1 || flag > 65535 {
			if err == nil {
				t.Errorf("invalid --port %d accepted", flag)
			}
		} else if err != nil || got != flag {
			t.Errorf("--port %d: got %d, %v", flag, got, err)
		}
	}
}

func configFixture(t *testing.T, text string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestConfigCommentsAndDefaultCompatibility(t *testing.T) {
	c := configFixture(t, defaultConfig)
	if c.GetString("server", "listen", "") != "127.0.0.1" || c.GetInt("server", "port", 0) != 8765 || !c.GetBool("permissions", "full_access", false) {
		t.Fatal("default config did not load correctly")
	}
	c = configFixture(t, `root = "root#value" # root comment
[service] # section comment
endpoint = "https://example.test/#fragment" # production
escaped = "a\"#b"# comment
literal = 'literal # data' # comment
port = 8765# comment
enabled = true # comment
[other]# another section
name = "other"
`)
	for _, tt := range []struct{ section, key, want string }{
		{"", "root", "root#value"},
		{"service", "endpoint", "https://example.test/#fragment"},
		{"service", "escaped", "a\"#b"},
		{"service", "literal", "literal # data"},
		{"other", "name", "other"},
	} {
		if got := c.GetString(tt.section, tt.key, "MISSING"); got != tt.want {
			t.Errorf("%s.%s = %q, want %q", tt.section, tt.key, got, tt.want)
		}
	}
	if c.GetInt("service", "port", 0) != 8765 || !c.GetBool("service", "enabled", false) {
		t.Fatal("scalar comments not parsed")
	}
	if err := c.Set("other", "new", "value#with-comment"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadConfig(c.path)
	if err != nil || reloaded.Dump() != c.Dump() {
		t.Fatalf("commented values did not survive rewrite: %v", err)
	}
}

func TestConfigInvalidSyntaxHasLineNumber(t *testing.T) {
	for _, line := range []string{"not an assignment", "[broken", "[a] trailing", "a =", `a = "unterminated`, `a = "value" trailing`, "a = [1, 2]", " = 1", "[bad]name]", "a\nb = 1", "a = unquoted", "a = 1 = 2", "a = 'unterminated"} {
		t.Run(line, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("# heading\n"+line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "line 2") {
				t.Fatalf("expected line 2 parse error, got %v", err)
			}
		})
	}
}

func TestConfigMissingVersusUnreadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	c, err := LoadConfig(path)
	if err != nil || c == nil {
		t.Fatalf("missing config should be empty: %v", err)
	}
	if err := c.Set("server", "port", int64(8765)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(filepath.Dir(path)); err == nil {
		t.Fatal("directory read error ignored")
	}
}

func TestConfigSetFailureRollsBack(t *testing.T) {
	for _, section := range []string{"original", "new-section"} {
		t.Run(section, func(t *testing.T) {
			original := "[original]\nkey = \"before\"\n"
			c := configFixture(t, original)
			before := c.Dump()
			if err := os.Mkdir(c.path+".bak", 0o700); err != nil {
				t.Fatal(err)
			}
			if err := c.Set(section, "key", "after"); err == nil {
				t.Error("backup failure was ignored")
			}
			if got := c.Dump(); got != before {
				t.Errorf("failed save changed memory: %q", got)
			}
			b, err := os.ReadFile(c.path)
			if err != nil || string(b) != original {
				t.Fatalf("backup failure changed original: %q, %v", b, err)
			}
			if err := os.Remove(c.path + ".bak"); err != nil {
				t.Fatal(err)
			}
			if err := c.Set("other", "committed", true); err != nil {
				t.Fatal(err)
			}
			reloaded, err := LoadConfig(c.path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(reloaded.Dump(), "after") || reloaded.Dump() != c.Dump() {
				t.Fatal("failed value leaked into a subsequent successful save")
			}
		})
	}
}

func TestConfigSetReadFailureRollsBack(t *testing.T) {
	c := configFixture(t, defaultConfig)
	before := c.Dump()
	if err := os.Rename(c.path, c.path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Set("new", "key", "uncommitted"); err == nil {
		t.Fatal("unreadable original config ignored")
	}
	if c.Dump() != before {
		t.Fatal("read failure changed memory")
	}
	if b, err := os.ReadFile(c.path + ".saved"); err != nil || string(b) != defaultConfig {
		t.Fatalf("read failure changed original: %q, %v", b, err)
	}
}

func TestConfigSaveAtomicallyReplacesFile(t *testing.T) {
	const original = "[service]\nvalue = \"old\"\n"
	c := configFixture(t, original)
	f, err := os.Open(c.path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := c.Set("service", "value", "new"); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(f)
	if err != nil || string(old) != original {
		t.Fatalf("open original was modified instead of atomically replaced: %q, %v", old, err)
	}
	if b, err := os.ReadFile(c.path + ".bak"); err != nil || string(b) != original {
		t.Fatalf("backup mismatch: %q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(c.path + ".bak")
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("new backup not 0600: %v, %v", fi, err)
		}
	}
}

func TestConfigSetRejectsIdentifierInjection(t *testing.T) {
	c := configFixture(t, defaultConfig)
	before := c.Dump()
	for _, name := range []string{"", "a\nb", "a\rb", "a=b", "a]", "[a", "a#b", "a.b", "a b", "a\x00b", `"a"`} {
		if name != "" {
			if err := c.Set(name, "valid", true); err == nil {
				t.Errorf("section injection accepted: %q", name)
			}
		}
		if err := c.Set("valid", name, true); err == nil {
			t.Errorf("key injection accepted: %q", name)
		}
	}
	if c.Dump() != before {
		t.Fatal("invalid identifier changed state")
	}
}

func TestConfigBackupContentsAndPermissions(t *testing.T) {
	const original = "[service]\nvalue = \"old\"\n"
	c := configFixture(t, original)
	if err := os.WriteFile(c.path+".bak", []byte("stale backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Set("service", "value", "new"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(c.path + ".bak")
	if err != nil || string(b) != original {
		t.Fatalf("incorrect backup: %q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		for _, path := range []string{c.path, c.path + ".bak"} {
			fi, err := os.Stat(path)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("expected 0600 for %s: %v, %v", path, fi, err)
			}
		}
	}
}
