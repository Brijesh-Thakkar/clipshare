package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	MinPollInterval = 50 * time.Millisecond
	MaxPollInterval = 1 * time.Hour

	MinPayloadSize int64 = 1
	MaxPayloadSize int64 = 64 * 1024 * 1024 // 64 MiB
)

// Config holds all non-secret runtime configuration parameters for ClipShare.
type Config struct {
	ListenAddr     string        `yaml:"listen_addr"`
	BcastAddr      string        `yaml:"bcast_addr"`
	BcastListen    string        `yaml:"bcast_listen"`
	PollInterval   time.Duration `yaml:"poll_interval"`
	MaxPayloadSize int64         `yaml:"max_payload_size"`
	LogLevel       string        `yaml:"log_level"`
}

// CLIFlags holds raw flag overrides passed at process launch.
type CLIFlags struct {
	ListenAddr     *string
	BcastAddr      *string
	BcastListen    *string
	PollInterval   *time.Duration
	MaxPayloadSize *int64
	LogLevel       *string
	ConfigPath     *string

	// Provided records which CLI flags were explicitly supplied
	// by the user.
	//
	// This is necessary because Go's standard flag package gives
	// every flag a non-nil pointer even when the user did not
	// explicitly provide that flag.
	Provided map[string]bool
}

// DefaultConfig returns a Config populated with secure, sensible defaults.
func DefaultConfig() Config {
	return Config{
		ListenAddr:     ":9090",
		BcastAddr:      "255.255.255.255:9999",
		BcastListen:    ":9999",
		PollInterval:   500 * time.Millisecond,
		MaxPayloadSize: 1024 * 1024,
		LogLevel:       "info",
	}
}

// Load resolves configuration in the following order:
//
//	Default configuration
//	    ↓
//	YAML configuration file
//	    ↓
//	Explicit CLI flag overrides
//
// The resulting configuration is validated before being returned.
func Load(flags CLIFlags) (*Config, error) {
	cfg := DefaultConfig()

	configPath, explicitlyConfigured := resolveConfigPath(flags.ConfigPath)

	if configPath != "" {
		data, err := os.ReadFile(configPath)

		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if explicitlyConfigured {
					return nil, fmt.Errorf(
						"configured file %q not found",
						configPath,
					)
				}
			} else {
				return nil, fmt.Errorf(
					"failed to read config file %q: %w",
					configPath,
					err,
				)
			}
		} else {
			decoder := yaml.NewDecoder(
				strings.NewReader(string(data)),
			)

			// Reject unknown YAML fields so configuration typos
			// fail loudly instead of being silently ignored.
			decoder.KnownFields(true)

			if err := decoder.Decode(&cfg); err != nil {
				return nil, fmt.Errorf(
					"failed to parse config file %q: %w",
					configPath,
					err,
				)
			}
		}
	}

	applyCLIOverrides(&cfg, flags)

	// Normalize user-facing string values before validation.
	cfg.LogLevel = strings.ToLower(strings.TrimSpace(cfg.LogLevel))

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf(
			"invalid configuration: %w",
			err,
		)
	}

	return &cfg, nil
}

// Validate enforces bounds and sanity checks on every configuration field.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("listen_addr is required")
	}

	if strings.TrimSpace(c.BcastAddr) == "" {
		return errors.New("bcast_addr is required")
	}

	if strings.TrimSpace(c.BcastListen) == "" {
		return errors.New("bcast_listen is required")
	}

	if c.PollInterval < MinPollInterval {
		return fmt.Errorf(
			"poll_interval must be at least %s",
			MinPollInterval,
		)
	}

	if c.PollInterval > MaxPollInterval {
		return fmt.Errorf(
			"poll_interval must not exceed %s",
			MaxPollInterval,
		)
	}

	if c.MaxPayloadSize < MinPayloadSize {
		return fmt.Errorf(
			"max_payload_size must be at least %d byte",
			MinPayloadSize,
		)
	}

	if c.MaxPayloadSize > MaxPayloadSize {
		return fmt.Errorf(
			"max_payload_size must not exceed %d bytes (64 MiB)",
			MaxPayloadSize,
		)
	}

	if strings.TrimSpace(c.LogLevel) == "" {
		return errors.New("log_level is required")
	}

	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
		return nil

	default:
		return fmt.Errorf(
			"invalid log_level %q: must be one of debug, info, warn, error",
			c.LogLevel,
		)
	}
}

func resolveConfigPath(path *string) (string, bool) {
	if path != nil && *path != "" {
		return *path, true
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}

	return filepath.Join(
		homeDir,
		".config",
		"clipshare",
		"config.yaml",
	), false
}

func applyCLIOverrides(cfg *Config, flags CLIFlags) {
	if isProvided(flags, "listen") {
		cfg.ListenAddr = *flags.ListenAddr
	}

	if isProvided(flags, "bcast") {
		cfg.BcastAddr = *flags.BcastAddr
	}

	if isProvided(flags, "bcast-listen") {
		cfg.BcastListen = *flags.BcastListen
	}

	if isProvided(flags, "interval") {
		cfg.PollInterval = *flags.PollInterval
	}

	if isProvided(flags, "max-payload-size") {
		cfg.MaxPayloadSize = *flags.MaxPayloadSize
	}

	if isProvided(flags, "log-level") {
		cfg.LogLevel = *flags.LogLevel
	}
}

func isProvided(flags CLIFlags, name string) bool {
	if flags.Provided == nil {
		return false
	}

	return flags.Provided[name]
}
