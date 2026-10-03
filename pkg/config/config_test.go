package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	t.Parallel()

	cfg := DefaultConfig()

	tests := []struct {
		name string
		got  any
		want any
	}{
		{
			name: "listen address",
			got:  cfg.ListenAddr,
			want: ":9090",
		},
		{
			name: "broadcast address",
			got:  cfg.BcastAddr,
			want: "255.255.255.255:9999",
		},
		{
			name: "broadcast listen address",
			got:  cfg.BcastListen,
			want: ":9999",
		},
		{
			name: "poll interval",
			got:  cfg.PollInterval,
			want: 500 * time.Millisecond,
		},
		{
			name: "maximum payload size",
			got:  cfg.MaxPayloadSize,
			// Was 1 MiB, which no code path ever enforced. The effective limit
			// has always been the 10 MiB wire ceiling; the default now says so.
			want: MaxPayloadSize,
		},
		{
			name: "log level",
			got:  cfg.LogLevel,
			want: "info",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Fatalf(
					"unexpected %s: got %v, want %v",
					tt.name,
					tt.got,
					tt.want,
				)
			}
		})
	}
}

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	cfg, err := Load(CLIFlags{})
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	want := DefaultConfig()

	if cfg.ListenAddr != want.ListenAddr {
		t.Fatalf(
			"ListenAddr mismatch: got %q, want %q",
			cfg.ListenAddr,
			want.ListenAddr,
		)
	}

	if cfg.BcastAddr != want.BcastAddr {
		t.Fatalf(
			"BcastAddr mismatch: got %q, want %q",
			cfg.BcastAddr,
			want.BcastAddr,
		)
	}

	if cfg.BcastListen != want.BcastListen {
		t.Fatalf(
			"BcastListen mismatch: got %q, want %q",
			cfg.BcastListen,
			want.BcastListen,
		)
	}

	if cfg.PollInterval != want.PollInterval {
		t.Fatalf(
			"PollInterval mismatch: got %v, want %v",
			cfg.PollInterval,
			want.PollInterval,
		)
	}

	if cfg.MaxPayloadSize != want.MaxPayloadSize {
		t.Fatalf(
			"MaxPayloadSize mismatch: got %d, want %d",
			cfg.MaxPayloadSize,
			want.MaxPayloadSize,
		)
	}

	if cfg.LogLevel != want.LogLevel {
		t.Fatalf(
			"LogLevel mismatch: got %q, want %q",
			cfg.LogLevel,
			want.LogLevel,
		)
	}
}

func TestLoad_YAMLOverride(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")

	configData := `
listen_addr: "127.0.0.1:8080"
bcast_addr: "192.168.1.255:9999"
bcast_listen: "0.0.0.0:9999"
poll_interval: 1s
max_payload_size: 2097152
log_level: "debug"
`

	if err := os.WriteFile(
		configPath,
		[]byte(strings.TrimSpace(configData)),
		0o600,
	); err != nil {
		t.Fatalf("failed to write temporary config: %v", err)
	}

	cfg, err := Load(CLIFlags{
		ConfigPath: &configPath,
		Provided:   map[string]bool{},
	})
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	tests := []struct {
		name string
		got  any
		want any
	}{
		{
			name: "listen address",
			got:  cfg.ListenAddr,
			want: "127.0.0.1:8080",
		},
		{
			name: "broadcast address",
			got:  cfg.BcastAddr,
			want: "192.168.1.255:9999",
		},
		{
			name: "broadcast listen address",
			got:  cfg.BcastListen,
			want: "0.0.0.0:9999",
		},
		{
			name: "poll interval",
			got:  cfg.PollInterval,
			want: 1 * time.Second,
		},
		{
			name: "maximum payload size",
			got:  cfg.MaxPayloadSize,
			want: int64(2097152),
		},
		{
			name: "log level",
			got:  cfg.LogLevel,
			want: "debug",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Fatalf(
					"unexpected %s: got %v, want %v",
					tt.name,
					tt.got,
					tt.want,
				)
			}
		})
	}
}

func TestLoad_CLIOverridePrecedence(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")

	configData := `
listen_addr: "127.0.0.1:8080"
bcast_addr: "192.168.1.255:9999"
bcast_listen: "0.0.0.0:9999"
poll_interval: 1s
max_payload_size: 2097152
log_level: "debug"
`

	if err := os.WriteFile(
		configPath,
		[]byte(strings.TrimSpace(configData)),
		0o600,
	); err != nil {
		t.Fatalf("failed to write temporary config: %v", err)
	}

	listenAddr := "127.0.0.1:9090"
	bcastAddr := "255.255.255.255:9999"
	pollInterval := 750 * time.Millisecond
	maxPayloadSize := int64(4194304)
	logLevel := "WARN"

	cfg, err := Load(CLIFlags{
		ListenAddr:     &listenAddr,
		BcastAddr:      &bcastAddr,
		PollInterval:   &pollInterval,
		MaxPayloadSize: &maxPayloadSize,
		LogLevel:       &logLevel,
		ConfigPath:     &configPath,
		Provided: map[string]bool{
			"listen":           true,
			"bcast":            true,
			"interval":         true,
			"max-payload-size": true,
			"log-level":        true,
		},
	})
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	// Explicit CLI values must override YAML.
	if cfg.ListenAddr != listenAddr {
		t.Fatalf(
			"CLI ListenAddr did not override YAML: got %q, want %q",
			cfg.ListenAddr,
			listenAddr,
		)
	}

	if cfg.BcastAddr != bcastAddr {
		t.Fatalf(
			"CLI BcastAddr did not override YAML: got %q, want %q",
			cfg.BcastAddr,
			bcastAddr,
		)
	}

	if cfg.PollInterval != pollInterval {
		t.Fatalf(
			"CLI PollInterval did not override YAML: got %v, want %v",
			cfg.PollInterval,
			pollInterval,
		)
	}

	if cfg.MaxPayloadSize != maxPayloadSize {
		t.Fatalf(
			"CLI MaxPayloadSize did not override YAML: got %d, want %d",
			cfg.MaxPayloadSize,
			maxPayloadSize,
		)
	}

	// Also verifies log-level normalization.
	if cfg.LogLevel != "warn" {
		t.Fatalf(
			"CLI LogLevel was not normalized: got %q, want %q",
			cfg.LogLevel,
			"warn",
		)
	}

	// BcastListen was not explicitly supplied by CLI, so YAML should win.
	if cfg.BcastListen != "0.0.0.0:9999" {
		t.Fatalf(
			"BcastListen should come from YAML: got %q, want %q",
			cfg.BcastListen,
			"0.0.0.0:9999",
		)
	}
}

func TestLoad_CLIValuesNotProvidedDoNotOverride(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")

	configData := `
listen_addr: "127.0.0.1:8080"
poll_interval: 1s
log_level: "debug"
`

	if err := os.WriteFile(
		configPath,
		[]byte(strings.TrimSpace(configData)),
		0o600,
	); err != nil {
		t.Fatalf("failed to write temporary config: %v", err)
	}

	// These pointers exist, but none of the corresponding flags
	// were actually supplied by the user.
	listenAddr := ""
	pollInterval := time.Duration(0)
	logLevel := ""

	cfg, err := Load(CLIFlags{
		ListenAddr:   &listenAddr,
		PollInterval: &pollInterval,
		LogLevel:     &logLevel,
		ConfigPath:   &configPath,
		Provided:     map[string]bool{},
	})
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	if cfg.ListenAddr != "127.0.0.1:8080" {
		t.Fatalf(
			"non-provided ListenAddr overwrote YAML: got %q",
			cfg.ListenAddr,
		)
	}

	if cfg.PollInterval != time.Second {
		t.Fatalf(
			"non-provided PollInterval overwrote YAML: got %v",
			cfg.PollInterval,
		)
	}

	if cfg.LogLevel != "debug" {
		t.Fatalf(
			"non-provided LogLevel overwrote YAML: got %q",
			cfg.LogLevel,
		)
	}
}

func TestLoad_ExplicitConfigFileNotFound(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(
		t.TempDir(),
		"does-not-exist.yaml",
	)

	_, err := Load(CLIFlags{
		ConfigPath: &configPath,
		Provided:   map[string]bool{},
	})

	if err == nil {
		t.Fatal("Load() succeeded for missing explicitly configured file")
	}

	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf(
			"unexpected error: got %v",
			err,
		)
	}
}

func TestLoad_UnknownYAMLFields(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")

	configData := `
listen_address: "127.0.0.1:9090"
`

	if err := os.WriteFile(
		configPath,
		[]byte(strings.TrimSpace(configData)),
		0o600,
	); err != nil {
		t.Fatalf("failed to write temporary config: %v", err)
	}

	_, err := Load(CLIFlags{
		ConfigPath: &configPath,
		Provided:   map[string]bool{},
	})

	if err == nil {
		t.Fatal("Load() accepted unknown YAML field")
	}

	if !strings.Contains(err.Error(), "listen_address") {
		t.Fatalf(
			"error does not mention unknown field: %v",
			err,
		)
	}
}

func TestConfig_Validate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		modify  func(*Config)
		wantErr bool
	}{
		{
			name: "valid defaults",
			modify: func(cfg *Config) {
				// Keep defaults.
			},
			wantErr: false,
		},
		{
			name: "poll interval below minimum",
			modify: func(cfg *Config) {
				cfg.PollInterval = MinPollInterval - time.Millisecond
			},
			wantErr: true,
		},
		{
			name: "poll interval at minimum",
			modify: func(cfg *Config) {
				cfg.PollInterval = MinPollInterval
			},
			wantErr: false,
		},
		{
			name: "poll interval above maximum",
			modify: func(cfg *Config) {
				cfg.PollInterval = MaxPollInterval + time.Millisecond
			},
			wantErr: true,
		},
		{
			name: "poll interval at maximum",
			modify: func(cfg *Config) {
				cfg.PollInterval = MaxPollInterval
			},
			wantErr: false,
		},
		{
			name: "payload size below minimum",
			modify: func(cfg *Config) {
				cfg.MaxPayloadSize = MinPayloadSize - 1
			},
			wantErr: true,
		},
		{
			name: "payload size at minimum",
			modify: func(cfg *Config) {
				cfg.MaxPayloadSize = MinPayloadSize
			},
			wantErr: false,
		},
		{
			name: "payload size above maximum",
			modify: func(cfg *Config) {
				cfg.MaxPayloadSize = MaxPayloadSize + 1
			},
			wantErr: true,
		},
		{
			name: "payload size at maximum",
			modify: func(cfg *Config) {
				cfg.MaxPayloadSize = MaxPayloadSize
			},
			wantErr: false,
		},
		{
			name: "empty log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = ""
			},
			wantErr: true,
		},
		{
			name: "valid debug log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "debug"
			},
			wantErr: false,
		},
		{
			name: "valid info log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "info"
			},
			wantErr: false,
		},
		{
			name: "valid warn log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "warn"
			},
			wantErr: false,
		},
		{
			name: "valid error log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "error"
			},
			wantErr: false,
		},
		{
			name: "invalid log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "trace"
			},
			wantErr: true,
		},
		{
			name: "uppercase log level",
			modify: func(cfg *Config) {
				cfg.LogLevel = "INFO"
			},
			wantErr: false,
		},
		{
			name: "missing listen address",
			modify: func(cfg *Config) {
				cfg.ListenAddr = ""
			},
			wantErr: true,
		},
		{
			name: "missing broadcast address",
			modify: func(cfg *Config) {
				cfg.BcastAddr = ""
			},
			wantErr: true,
		},
		{
			name: "missing broadcast listen address",
			modify: func(cfg *Config) {
				cfg.BcastListen = ""
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()

			tt.modify(&cfg)

			err := cfg.Validate()

			if tt.wantErr && err == nil {
				t.Fatal("Validate() succeeded, want error")
			}

			if !tt.wantErr && err != nil {
				t.Fatalf(
					"Validate() returned unexpected error: %v",
					err,
				)
			}
		})
	}
}
