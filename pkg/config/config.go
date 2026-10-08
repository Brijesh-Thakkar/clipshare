package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"gopkg.in/yaml.v3"
)

const (
	MinPollInterval = 50 * time.Millisecond
	MaxPollInterval = 1 * time.Hour

	MinPayloadSize int64 = 1

	// WireHeadroom is reserved on top of the clipboard content for the
	// frame header and the encryption envelope (about 46 bytes today), with
	// slack for the header to grow in M3.
	WireHeadroom int64 = 4096

	// MaxPayloadSize is the largest configurable clipboard content size.
	// It is bounded by the wire protocol's frame ceiling, so a maximum-size
	// clipboard item still fits in one frame after encryption. Larger values
	// would be accepted by validation but could never be sent.
	MaxPayloadSize int64 = protocol.MaxPayloadSize - WireHeadroom
)

// Config holds all non-secret runtime configuration parameters for ClipShare.
type Config struct {
	ListenAddr     string        `yaml:"listen_addr"`
	BcastAddr      string        `yaml:"bcast_addr"`
	BcastListen    string        `yaml:"bcast_listen"`
	PollInterval   time.Duration `yaml:"poll_interval"`
	MaxPayloadSize int64         `yaml:"max_payload_size"`
	LogLevel       string        `yaml:"log_level"`

	// ClipboardBackend selects how clipboard changes are detected: "auto" uses the windowing
	// system's change events when available and falls back to polling; "xclip" always polls.
	ClipboardBackend string `yaml:"clipboard_backend"`

	// PullThreshold is the content size, in bytes, from which an item is announced with a small ref and
	// sent only when the receiver asks (debounced pull) instead of being sent inline. 0 disables it.
	PullThreshold int64 `yaml:"pull_threshold"`

	// PullSettle is how long a receiver waits for a newer announcement before it fetches the latest one.
	PullSettle time.Duration `yaml:"pull_settle"`
}

// Debounced-pull bounds.
const (
	MinPullSettle = 100 * time.Millisecond
	MaxPullSettle = 1 * time.Minute
)

// Clipboard backend choices.
const (
	BackendAuto  = "auto"
	BackendXclip = "xclip"
)

// CLIFlags holds raw flag overrides passed at process launch.
type CLIFlags struct {
	ListenAddr     *string
	BcastAddr      *string
	BcastListen    *string
	PollInterval   *time.Duration
	MaxPayloadSize *int64
	LogLevel       *string
	ConfigPath     *string

	ClipboardBackend *string
	PullThreshold    *int64
	PullSettle       *time.Duration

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
		ListenAddr:   ":9090",
		BcastAddr:    "255.255.255.255:9999",
		BcastListen:  ":9999",
		PollInterval: 500 * time.Millisecond,
		// Matches the effective limit of earlier versions (the 10 MiB wire
		// ceiling less headroom), so upgrading does not silently start
		// dropping clipboard items that used to sync.
		MaxPayloadSize: MaxPayloadSize,
		LogLevel:       "info",

		ClipboardBackend: BackendAuto,

		// Small items cost less to send than to announce and fetch; images and large text are what
		// pile up when the user copies several in a row.
		PullThreshold: 256 * 1024,
		PullSettle:    2 * time.Second,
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
		data, err := readConfigFile(configPath)

		switch {
		case err == nil:
			if err := decodeConfig(data, &cfg); err != nil {
				return nil, fmt.Errorf("config file %q: %w", configPath, err)
			}

		case errors.Is(err, os.ErrNotExist):
			// A missing DEFAULT file is a normal path (run on defaults);
			// a missing file the user explicitly asked for is an error.
			if explicitlyConfigured {
				return nil, fmt.Errorf("configured file %q not found", configPath)
			}

		default:
			return nil, fmt.Errorf("config file %q: %w", configPath, err)
		}
	}

	applyCLIOverrides(&cfg, flags)

	// Normalize user-facing string values before validation.
	cfg.LogLevel = strings.ToLower(strings.TrimSpace(cfg.LogLevel))
	cfg.ClipboardBackend = strings.ToLower(strings.TrimSpace(cfg.ClipboardBackend))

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
	if err := validateListenAddr(c.ListenAddr); err != nil {
		return err
	}

	if strings.TrimSpace(c.BcastAddr) == "" {
		return errors.New("bcast_addr is required")
	}
	if err := validateIPv4Addr("bcast_addr", c.BcastAddr, false); err != nil {
		return err
	}

	if strings.TrimSpace(c.BcastListen) == "" {
		return errors.New("bcast_listen is required")
	}
	if err := validateIPv4Addr("bcast_listen", c.BcastListen, true); err != nil {
		return err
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
			"max_payload_size must not exceed %d bytes (the wire protocol's 10 MiB frame limit less headroom)",
			MaxPayloadSize,
		)
	}

	switch c.ClipboardBackend {
	case BackendAuto, BackendXclip:
	default:
		return fmt.Errorf(
			"invalid clipboard_backend %q: must be %q (use change events, fall back to polling) or %q (always poll)",
			c.ClipboardBackend, BackendAuto, BackendXclip,
		)
	}

	if c.PullThreshold < 0 || c.PullThreshold > MaxPayloadSize {
		return fmt.Errorf("pull_threshold must be between 0 (disabled) and %d bytes", MaxPayloadSize)
	}

	if c.PullSettle < MinPullSettle || c.PullSettle > MaxPullSettle {
		return fmt.Errorf("pull_settle must be between %s and %s", MinPullSettle, MaxPullSettle)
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

// resolveConfigPath returns the config file to read and whether the user
// asked for it explicitly. Default location, per the XDG Base Directory
// spec: $XDG_CONFIG_HOME/clipshare/config.yaml when XDG_CONFIG_HOME is set
// to an absolute path, otherwise ~/.config/clipshare/config.yaml.
func resolveConfigPath(path *string) (string, bool) {
	if path != nil && *path != "" {
		return *path, true
	}

	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "clipshare", "config.yaml"), false
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}

	return filepath.Join(homeDir, ".config", "clipshare", "config.yaml"), false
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

	if isProvided(flags, "clipboard-backend") {
		cfg.ClipboardBackend = *flags.ClipboardBackend
	}

	if isProvided(flags, "pull-threshold") {
		cfg.PullThreshold = *flags.PullThreshold
	}

	if isProvided(flags, "pull-settle") {
		cfg.PullSettle = *flags.PullSettle
	}
}

func isProvided(flags CLIFlags, name string) bool {
	if flags.Provided == nil {
		return false
	}

	return flags.Provided[name]
}

// maxConfigSize bounds how much of a config file is read.
const maxConfigSize = 64 * 1024

// forbiddenKeys must never appear in the YAML file: the shared secret is
// supplied only through -password-file, so it cannot end up in a file that
// people commit, back up or share.
var forbiddenKeys = map[string]bool{
	"password": true, "passphrase": true, "secret": true, "key": true, "psk": true,
}

// readConfigFile opens path and returns its bytes. The checks run on the
// opened descriptor so the file checked is the file read.
func readConfigFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	// The file holds no secrets, but whoever can write it controls what we
	// listen on and where we announce ourselves. Group-writable is tolerated
	// (0664 is the default on several distributions); world-writable is not.
	if info.Mode().Perm()&0o002 != 0 {
		return nil, fmt.Errorf(
			"mode %04o is world-writable; anyone could change the settings (run: chmod o-w %s)",
			info.Mode().Perm(), path,
		)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigSize {
		return nil, fmt.Errorf("larger than %d bytes", maxConfigSize)
	}
	return data, nil
}

// decodeConfig decodes exactly one YAML mapping into cfg.
//
// Unknown keys are an ERROR, not ignored: a typo such as `bcast_adr` would
// otherwise silently leave a security-relevant setting at its default.
// Inline secrets are rejected with an explanation.
func decodeConfig(data []byte, cfg *Config) error {
	probe := yaml.NewDecoder(bytes.NewReader(data))

	var root yaml.Node
	if err := probe.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty or comment-only file: run on defaults
		}
		return fmt.Errorf("invalid YAML: %w", err)
	}

	var extra yaml.Node
	if err := probe.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("must contain a single YAML document")
	}

	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		body := root.Content[0]

		if body.Kind == yaml.ScalarNode && body.Tag == "!!null" {
			return nil // "---" alone
		}
		if body.Kind != yaml.MappingNode {
			return errors.New("top level must be a mapping of settings")
		}

		for i := 0; i+1 < len(body.Content); i += 2 {
			if k := strings.ToLower(body.Content[i].Value); forbiddenKeys[k] {
				return fmt.Errorf(
					"key %q is not allowed: the shared password must never be stored in the config file; use the -password-file flag",
					body.Content[i].Value,
				)
			}
		}
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	// Reject unknown fields so configuration typos fail loudly.
	decoder.KnownFields(true)

	if err := decoder.Decode(cfg); err != nil {
		return fmt.Errorf("invalid settings: %w", err)
	}
	return nil
}

// splitHostPort validates "host:port" and returns the host. The port must be
// a number in 1..65535 (0 would make an unreachable advertised address).
func splitHostPort(field, addr string) (string, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%s %q: must be host:port (%v)", field, addr, err)
	}

	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return "", fmt.Errorf("%s %q: port must be a number from 1 to 65535", field, addr)
	}

	return host, nil
}

var hostnameRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

func validateListenAddr(addr string) error {
	host, err := splitHostPort("listen_addr", addr)
	if err != nil {
		return err
	}
	if host != "" && net.ParseIP(host) == nil && !hostnameRE.MatchString(host) {
		return fmt.Errorf("listen_addr %q: %q is not an IP address or hostname", addr, host)
	}
	return nil
}

// validateIPv4Addr is for the UDP discovery sockets, which are IPv4-only
// ("udp4"). allowEmptyHost permits ":9999" (all interfaces).
func validateIPv4Addr(field, addr string, allowEmptyHost bool) error {
	host, err := splitHostPort(field, addr)
	if err != nil {
		return err
	}
	if host == "" && allowEmptyHost {
		return nil
	}
	if ip := net.ParseIP(host); ip == nil || ip.To4() == nil {
		return fmt.Errorf("%s %q: host must be an IPv4 address", field, addr)
	}
	return nil
}
