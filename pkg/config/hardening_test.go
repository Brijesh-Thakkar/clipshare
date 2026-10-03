package config

import (
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCfg(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadFile(t *testing.T, content string) (*Config, error) {
	t.Helper()
	p := writeCfg(t, content, 0o600)
	return Load(CLIFlags{ConfigPath: &p})
}

func TestAddressValidation(t *testing.T) {
	good := func(c *Config) error { return c.Validate() }

	cases := []struct {
		name   string
		mutate func(*Config)
		ok     bool
	}{
		{"listen wildcard", func(c *Config) { c.ListenAddr = ":9090" }, true},
		{"listen ipv4", func(c *Config) { c.ListenAddr = "127.0.0.1:9090" }, true},
		{"listen hostname", func(c *Config) { c.ListenAddr = "localhost:9090" }, true},
		{"listen ipv6", func(c *Config) { c.ListenAddr = "[::1]:9090" }, true},
		{"listen no port", func(c *Config) { c.ListenAddr = "9090" }, false},
		{"listen port 0", func(c *Config) { c.ListenAddr = ":0" }, false},
		{"listen port too big", func(c *Config) { c.ListenAddr = ":65536" }, false},
		{"listen negative port", func(c *Config) { c.ListenAddr = ":-1" }, false},
		{"listen named port", func(c *Config) { c.ListenAddr = ":http" }, false},
		{"listen empty port", func(c *Config) { c.ListenAddr = "host:" }, false},
		{"listen space in host", func(c *Config) { c.ListenAddr = "a b:1" }, false},
		{"listen bare ipv6", func(c *Config) { c.ListenAddr = "::1:9090" }, false},

		{"bcast limited", func(c *Config) { c.BcastAddr = "255.255.255.255:9999" }, true},
		{"bcast subnet", func(c *Config) { c.BcastAddr = "192.168.1.255:9091" }, true},
		{"bcast needs ip", func(c *Config) { c.BcastAddr = ":9999" }, false},
		{"bcast hostname", func(c *Config) { c.BcastAddr = "example.com:9999" }, false},
		{"bcast no port", func(c *Config) { c.BcastAddr = "255.255.255.255" }, false},
		{"bcast port 0", func(c *Config) { c.BcastAddr = "10.0.0.1:0" }, false},
		{"bcast ipv6 (udp4 only)", func(c *Config) { c.BcastAddr = "[::1]:9999" }, false},

		{"bcast-listen wildcard", func(c *Config) { c.BcastListen = ":9999" }, true},
		{"bcast-listen ip", func(c *Config) { c.BcastListen = "127.0.0.1:9999" }, true},
		{"bcast-listen no port", func(c *Config) { c.BcastListen = "9999" }, false},
		{"bcast-listen port 0", func(c *Config) { c.BcastListen = ":0" }, false},
		{"bcast-listen hostname", func(c *Config) { c.BcastListen = "example.com:9999" }, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mutate(&c)
			err := good(&c)
			if tc.ok && err != nil {
				t.Fatalf("rejected a valid value: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted an invalid value")
			}
		})
	}
}

func TestYAMLRejectsInlineSecrets(t *testing.T) {
	for _, key := range []string{"password", "Password", "passphrase", "secret", "key", "psk"} {
		_, err := loadFile(t, key+": hunter2-sentinel\n")
		if err == nil {
			t.Fatalf("%q was accepted in YAML", key)
		}
		msg := err.Error()
		if !strings.Contains(msg, "-password-file") {
			t.Errorf("%q: error should point at -password-file: %v", key, err)
		}
		if strings.Contains(msg, "hunter2-sentinel") {
			t.Errorf("%q: error leaks the secret value: %v", key, err)
		}
	}
}

func TestEmptyAndCommentOnlyFilesUseDefaults(t *testing.T) {
	for _, content := range []string{"", "\n", "# nothing configured\n", "---\n"} {
		cfg, err := loadFile(t, content)
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if cfg.ListenAddr != DefaultConfig().ListenAddr {
			t.Fatalf("%q: defaults not applied", content)
		}
	}
}

func TestMalformedYAMLFailsWithoutPartialApply(t *testing.T) {
	bad := map[string]string{
		"not yaml":           "listen_addr: [unterminated\n",
		"wrong type":         "poll_interval: [1, 2]\n",
		"bad duration":       "poll_interval: soon\n",
		"unknown key":        "listen_adr: \":9090\"\n",
		"multiple documents": "log_level: debug\n---\nlog_level: error\n",
		"tab indentation":    "log_level:\n\t- x\n",
		"scalar document":    "hello\n",
		"invalid value":      "poll_interval: 1ms\n",
		"valid then invalid": "log_level: debug\nlisten_addr: nope\n",
	}
	for name, content := range bad {
		cfg, err := loadFile(t, content)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		if cfg != nil {
			t.Errorf("%s: returned a partially applied config", name)
		}
	}
}

// An explicitly supplied zero value must be validated, not ignored.
func TestExplicitZeroValuesAreNotTreatedAsUnset(t *testing.T) {
	p := writeCfg(t, "listen_addr: \"127.0.0.1:8081\"\npoll_interval: 2s\n", 0o600)

	empty := ""
	zero := time.Duration(0)

	// -listen "" was set: it must fail validation, not silently keep the YAML value.
	_, err := Load(CLIFlags{ConfigPath: &p, ListenAddr: &empty, Provided: map[string]bool{"listen": true}})
	if err == nil {
		t.Fatal("explicit -listen \"\" was silently ignored")
	}

	// -interval 0 was set: same.
	_, err = Load(CLIFlags{ConfigPath: &p, PollInterval: &zero, Provided: map[string]bool{"interval": true}})
	if err == nil {
		t.Fatal("explicit -interval 0 was silently ignored")
	}

	// Not provided: pointers hold flag defaults and must NOT clobber YAML.
	def := ":9090"
	d := 500 * time.Millisecond
	cfg, err := Load(CLIFlags{ConfigPath: &p, ListenAddr: &def, PollInterval: &d, Provided: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "127.0.0.1:8081" || cfg.PollInterval != 2*time.Second {
		t.Fatalf("unset flags clobbered YAML: %+v", cfg)
	}
}

func TestConfigPathDiscovery(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()

	write := func(dir string, content string) {
		if err := os.MkdirAll(filepath.Join(dir, "clipshare"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "clipshare", "config.yaml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("absent file runs on defaults", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		cfg, err := Load(CLIFlags{})
		if err != nil {
			t.Fatalf("absent default config must not be an error: %v", err)
		}
		if cfg.LogLevel != "info" {
			t.Fatal("defaults not used")
		}
	})

	t.Run("XDG_CONFIG_HOME wins", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		write(xdg, "log_level: debug\n")
		write(filepath.Join(home, ".config"), "log_level: error\n")
		cfg, err := Load(CLIFlags{})
		if err != nil || cfg.LogLevel != "debug" {
			t.Fatalf("got %+v err %v, want XDG file", cfg, err)
		}
	})

	t.Run("falls back to ~/.config", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		cfg, err := Load(CLIFlags{})
		if err != nil || cfg.LogLevel != "error" {
			t.Fatalf("got %+v err %v, want ~/.config file", cfg, err)
		}
	})

	t.Run("relative XDG_CONFIG_HOME is ignored per the spec", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "relative/dir")
		cfg, err := Load(CLIFlags{})
		if err != nil || cfg.LogLevel != "error" {
			t.Fatalf("got %+v err %v", cfg, err)
		}
	})
}

func TestWorldWritableConfigRefused(t *testing.T) {
	// Anyone who can write the file could redirect discovery/listen.
	p := writeCfg(t, "log_level: debug\n", 0o666)
	if _, err := Load(CLIFlags{ConfigPath: &p}); err == nil {
		t.Fatal("world-writable config accepted")
	}
	// Group-writable (default 0664 on many distros) is tolerated.
	p = writeCfg(t, "log_level: debug\n", 0o664)
	if _, err := Load(CLIFlags{ConfigPath: &p}); err != nil {
		t.Fatalf("0664 config refused: %v", err)
	}
}

func TestConfigPathMustBeRegularFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(CLIFlags{ConfigPath: &dir}); err == nil {
		t.Fatal("a directory was accepted as a config file")
	}
}

func TestMaxPayloadFitsInsideWireCeiling(t *testing.T) {
	if MaxPayloadSize+WireHeadroom > protocol.MaxPayloadSize {
		t.Fatalf("configurable maximum %d + headroom %d exceeds the wire ceiling %d",
			MaxPayloadSize, WireHeadroom, protocol.MaxPayloadSize)
	}
	if DefaultConfig().MaxPayloadSize != MaxPayloadSize {
		t.Fatal("default should preserve the effective limit of earlier versions")
	}
}

func TestClipboardBackendSetting(t *testing.T) {
	if DefaultConfig().ClipboardBackend != BackendAuto {
		t.Fatalf("default = %q, want auto", DefaultConfig().ClipboardBackend)
	}

	for _, ok := range []string{"auto", "xclip", "AUTO", "  Xclip "} {
		cfg, err := loadFile(t, "clipboard_backend: \""+ok+"\"\n")
		if err != nil {
			t.Fatalf("%q rejected: %v", ok, err)
		}
		if cfg.ClipboardBackend != strings.ToLower(strings.TrimSpace(ok)) {
			t.Fatalf("%q normalised to %q", ok, cfg.ClipboardBackend)
		}
	}

	for _, bad := range []string{"wayland", "events", "", "x11", "auto,xclip"} {
		if _, err := loadFile(t, "clipboard_backend: \""+bad+"\"\n"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	// A flag overrides the file; an unset flag does not.
	p := writeCfg(t, "clipboard_backend: xclip\n", 0o600)
	auto := "auto"
	cfg, err := Load(CLIFlags{ConfigPath: &p, ClipboardBackend: &auto, Provided: map[string]bool{"clipboard-backend": true}})
	if err != nil || cfg.ClipboardBackend != "auto" {
		t.Fatalf("flag did not override the file: %+v %v", cfg, err)
	}
	cfg, err = Load(CLIFlags{ConfigPath: &p, ClipboardBackend: &auto, Provided: map[string]bool{}})
	if err != nil || cfg.ClipboardBackend != "xclip" {
		t.Fatalf("an unset flag clobbered the file: %+v %v", cfg, err)
	}
}

func TestDebouncedPullSettings(t *testing.T) {
	d := DefaultConfig()
	if d.PullThreshold != 256*1024 || d.PullSettle != 2*time.Second {
		t.Fatalf("defaults = %d, %s", d.PullThreshold, d.PullSettle)
	}

	cfg, err := loadFile(t, "pull_threshold: 0\npull_settle: 500ms\n")
	if err != nil || cfg.PullThreshold != 0 || cfg.PullSettle != 500*time.Millisecond {
		t.Fatalf("valid settings: %+v %v", cfg, err)
	}

	for name, y := range map[string]string{
		"negative threshold":       "pull_threshold: -1\n",
		"threshold over the max":   "pull_threshold: 99999999999\n",
		"settle below the floor":   "pull_settle: 10ms\n",
		"settle above the ceiling": "pull_settle: 2h\n",
		"settle zero":              "pull_settle: 0s\n",
	} {
		if _, err := loadFile(t, y); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	p := writeCfg(t, "pull_threshold: 1000\npull_settle: 3s\n", 0o600)
	th, st := int64(5000), 4*time.Second
	cfg, err = Load(CLIFlags{ConfigPath: &p, PullThreshold: &th, PullSettle: &st, Provided: map[string]bool{"pull-threshold": true}})
	if err != nil || cfg.PullThreshold != 5000 || cfg.PullSettle != 3*time.Second {
		t.Fatalf("flag precedence: %+v %v (the unset -pull-settle must not clobber the file)", cfg, err)
	}
}
