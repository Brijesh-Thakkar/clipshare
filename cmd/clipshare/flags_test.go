package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/config"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// isolate points HOME and XDG_CONFIG_HOME at an empty temp dir so the
// developer's real ~/.config/clipshare/config.yaml cannot influence a test.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	return home
}

func yamlFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func parse(t *testing.T, args ...string) (*options, error) {
	t.Helper()
	return parseOptions(args, &bytes.Buffer{})
}

func TestDefaultsWithNoFlagsAndNoFile(t *testing.T) {
	isolate(t)
	o, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	want := config.DefaultConfig()
	if *o.cfg != want {
		t.Fatalf("got %+v, want defaults %+v", *o.cfg, want)
	}
	// -listen is no longer required.
	if o.cfg.ListenAddr != ":9090" {
		t.Fatalf("listen default = %q", o.cfg.ListenAddr)
	}
}

// Precedence matrix: defaults < YAML < explicit flags.
func TestPrecedenceMatrix(t *testing.T) {
	const y = "listen_addr: \"127.0.0.1:8001\"\nlog_level: warn\npoll_interval: 2s\nmax_payload_size: 2048\n"

	cases := []struct {
		name     string
		yaml     string // "" = no file
		args     []string
		listen   string
		level    string
		interval time.Duration
		maxSize  int64
	}{
		{"defaults only", "", nil, ":9090", "info", 500 * time.Millisecond, config.MaxPayloadSize},
		{"yaml over defaults", y, nil, "127.0.0.1:8001", "warn", 2 * time.Second, 2048},
		{"flag over defaults", "", []string{"-listen", ":7000", "-log-level", "debug", "-interval", "1s", "-max-payload-size", "512"}, ":7000", "debug", time.Second, 512},
		{"flag over yaml", y, []string{"-listen", ":7000", "-log-level", "error"}, ":7000", "error", 2 * time.Second, 2048},
		{"flag equal to its default still beats yaml", y, []string{"-listen", ":9090", "-log-level", "info"}, ":9090", "info", 2 * time.Second, 2048},
		{"unset flags do not clobber yaml", y, []string{"-interval", "3s"}, "127.0.0.1:8001", "warn", 3 * time.Second, 2048},
		{"clipboard backend flag over yaml", "clipboard_backend: xclip\n", []string{"-clipboard-backend", "auto"}, ":9090", "info", 500 * time.Millisecond, config.MaxPayloadSize},
		{"log level is case-normalised", "", []string{"-log-level", "DEBUG"}, ":9090", "debug", 500 * time.Millisecond, config.MaxPayloadSize},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			args := tc.args
			if tc.yaml != "" {
				args = append([]string{"-config", yamlFile(t, tc.yaml)}, args...)
			}
			o, err := parse(t, args...)
			if err != nil {
				t.Fatal(err)
			}
			c := o.cfg
			if c.ListenAddr != tc.listen || c.LogLevel != tc.level || c.PollInterval != tc.interval || c.MaxPayloadSize != tc.maxSize {
				t.Fatalf("got listen=%q level=%q interval=%v max=%d; want %q %q %v %d",
					c.ListenAddr, c.LogLevel, c.PollInterval, c.MaxPayloadSize,
					tc.listen, tc.level, tc.interval, tc.maxSize)
			}
		})
	}
}

// An explicitly passed zero value must be validated, never mistaken for
// "unset" (which would silently fall back to the YAML value or default).
func TestExplicitZeroValuesFailInsteadOfBeingIgnored(t *testing.T) {
	yml := yamlFile(t, "listen_addr: \"127.0.0.1:8001\"\npoll_interval: 2s\nmax_payload_size: 2048\n")

	for _, args := range [][]string{
		{"-listen", ""},
		{"-interval", "0s"},
		{"-interval", "0"},
		{"-max-payload-size", "0"},
		{"-log-level", ""},
		{"-bcast", ""},
		{"-bcast-listen", ""},
	} {
		isolate(t)
		withFile := append([]string{"-config", yml}, args...)
		if o, err := parse(t, withFile...); err == nil {
			t.Errorf("%v: accepted (cfg %+v); explicit zero value was ignored", args, *o.cfg)
		}
		if o, err := parse(t, args...); err == nil {
			t.Errorf("%v without a file: accepted (cfg %+v)", args, *o.cfg)
		}
	}
}

func TestMalformedFlagsFailAtStartup(t *testing.T) {
	isolate(t)
	for _, args := range [][]string{
		{"-listen", "9090"},
		{"-listen", ":99999"},
		{"-bcast", "example.com:9999"},
		{"-interval", "10ms"},
		{"-interval", "soon"},
		{"-max-payload-size", "-5"},
		{"-max-payload-size", "99999999999"},
		{"-log-level", "verbose"},
		{"-no-such-flag"},
		{"stray-positional"},
		{"-config", "/nonexistent/clipshare.yaml"},
	} {
		if _, err := parse(t, args...); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
}

func TestMissingDefaultConfigIsNotAnError(t *testing.T) {
	isolate(t)
	if _, err := parse(t); err != nil {
		t.Fatalf("no config file must mean 'run on defaults': %v", err)
	}
}

func TestConfigFileInXDGDirIsPickedUpWithoutFlag(t *testing.T) {
	isolate(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.MkdirAll(filepath.Join(xdg, "clipshare"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "clipshare", "config.yaml"), []byte("log_level: debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o, err := parse(t)
	if err != nil || o.cfg.LogLevel != "debug" {
		t.Fatalf("got %+v err %v", o, err)
	}
}

// The password may only come from -password-file (or stdin), never YAML.
func TestYAMLCannotCarryThePassword(t *testing.T) {
	isolate(t)
	p := yamlFile(t, "password: hunter2-sentinel\n")
	_, err := parse(t, "-config", p)
	if err == nil {
		t.Fatal("inline password accepted in YAML")
	}
	if !strings.Contains(err.Error(), "-password-file") || strings.Contains(err.Error(), "hunter2-sentinel") {
		t.Fatalf("bad error: %v", err)
	}
}

func TestPasswordFileIsCarriedSeparatelyFromConfig(t *testing.T) {
	isolate(t)
	o, err := parse(t, "-password-file", "/some/file")
	if err != nil {
		t.Fatal(err)
	}
	if o.passwordFile != "/some/file" {
		t.Fatalf("the password file was lost: %+v", o)
	}
}

// BREAKING in v1.0.0: -password is gone (the secret was visible to every local user in ps, /proc/PID/cmdline and the shell history).
// Whoever still passes it must be told exactly what to use instead, in every spelling the flag package would have accepted, and the
// secret they typed must not be echoed back. It must not be confused with -password-file.
func TestTheRemovedPasswordFlagSaysWhatToUseInstead(t *testing.T) {
	isolate(t)
	const secret = "typed-secret-sentinel"

	for _, args := range [][]string{
		{"-password", secret},
		{"--password", secret},
		{"-password=" + secret},
		{"--password=" + secret},
		{"-listen", ":9999", "-password", secret},
		{"-password"}, // no value at all: still the removal message, not "flag needs an argument"
	} {
		_, err := parse(t, args...)
		if err == nil {
			t.Errorf("%v: accepted", args)
			continue
		}
		msg := err.Error()
		for _, want := range []string{"-password", "removed", "-password-file", "chmod 600", "stdin"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%v: the error does not mention %q: %s", args, want, msg)
			}
		}
		if strings.Contains(msg, secret) {
			t.Errorf("%v: the error echoes the secret", args)
		}
		if strings.Contains(msg, "flag provided but not defined") {
			t.Errorf("%v: the generic flag error leaked through: %s", args, msg)
		}
	}

	// The real flag is untouched, and a lookalike value is not mistaken for the removed flag.
	for _, args := range [][]string{{"-password-file", "/some/file"}, {"--password-file=/x"}, {"-config", "-password"}} {
		if _, err := parse(t, args...); err != nil && strings.Contains(err.Error(), "removed") {
			t.Errorf("%v: wrongly treated as the removed flag: %v", args, err)
		}
	}
}

func TestHelpIsNotAnError(t *testing.T) {
	isolate(t)
	var out bytes.Buffer
	_, err := parseOptions([]string{"-h"}, &out)
	if !isHelp(err) {
		t.Fatalf("got %v", err)
	}
	for _, f := range []string{"-listen", "-bcast", "-bcast-listen", "-interval", "-max-payload-size", "-log-level", "-config", "-password-file"} {
		if !strings.Contains(out.String(), f) {
			t.Errorf("usage is missing %s", f)
		}
	}
}

// The maximum configurable item must still fit one message after sealing, and the
// receiver limit derived in main must admit its body.
func TestMaxConfiguredPayloadFitsTheWire(t *testing.T) {
	c, err := clipcrypto.NewCipherWithParams("pw", clipcrypto.Params{Time: 1, MemoryKiB: 64, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	content := make([]byte, config.MaxPayloadSize)
	msg, err := wire.SealItem(c, clipcrypto.SenderID{}, clipboard.Item{Data: content, Format: clipboard.FormatText}, wire.CopyNow())
	if err != nil {
		t.Fatalf("max-size item cannot be sealed: %v", err)
	}

	var buf bytes.Buffer
	if err := protocol.WriteMessage(&buf, msg); err != nil {
		t.Fatalf("max-size item does not fit the wire: %v", err)
	}
	limit := uint32(config.MaxPayloadSize + config.WireHeadroom)
	if _, err := protocol.ReadMessage(&buf, limit); err != nil {
		t.Fatalf("receiver limit %d rejects a max-size item: %v", limit, err)
	}
}
