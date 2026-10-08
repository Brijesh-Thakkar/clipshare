package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/Brijesh-Thakkar/clipshare/pkg/config"
)

// options is everything main needs after command-line and config parsing.
type options struct {
	cfg *config.Config

	// Secret sources. These deliberately do NOT live in config.Config: the
	// shared password must never come from the YAML file.
	passwordFile string
}

// parseOptions parses args and resolves settings with the precedence
//
//	built-in defaults  <  YAML config file  <  explicitly passed flags
//
// "Explicitly passed" is detected with flag.FlagSet.Visit, which reports only
// flags that appeared on the command line. That is what distinguishes
// "-interval 0s" (set, must be validated and rejected) from "-interval not
// given" (the flag's default must NOT overwrite the config file value).
func parseOptions(args []string, usageOut io.Writer) (*options, error) {
	def := config.DefaultConfig()

	fs := flag.NewFlagSet("clipshare", flag.ContinueOnError)
	fs.SetOutput(usageOut)

	listen := fs.String("listen", def.ListenAddr, "TCP address to listen on for clipboard items")
	bcast := fs.String("bcast", def.BcastAddr, "UDP broadcast destination for peer discovery")
	bcastListen := fs.String("bcast-listen", def.BcastListen, "UDP address to listen on for peer discovery beacons")
	interval := fs.Duration("interval", def.PollInterval, "local clipboard polling interval")
	maxPayload := fs.Int64("max-payload-size", def.MaxPayloadSize, "largest clipboard item to send or accept, in bytes")
	logLevel := fs.String("log-level", def.LogLevel, "log verbosity: debug, info, warn or error")
	backend := fs.String("clipboard-backend", def.ClipboardBackend, "how clipboard changes are detected: auto (use change events, fall back to polling) or xclip (always poll)")
	pullThreshold := fs.Int64("pull-threshold", def.PullThreshold, "items of at least this many bytes are announced and sent only when the receiver asks (debounced pull); 0 sends everything inline")
	pullSettle := fs.Duration("pull-settle", def.PullSettle, "how long a receiver waits for a newer announcement before fetching the latest")
	configPath := fs.String("config", "", "path to a YAML config file (default: $XDG_CONFIG_HOME/clipshare/config.yaml or ~/.config/clipshare/config.yaml)")
	passwordFile := fs.String("password-file", "", "file containing the shared password (mode 0600, owned by you); \"-\" reads stdin")

	showVersion := fs.Bool("version", false, "print the version, commit, build date and wire protocol, then exit")

	// -password was removed (BREAKING, see CHANGELOG.md). It stays defined only so that someone still passing it gets an exact
	// instruction instead of "flag provided but not defined". It is a boolean flag so that a following secret is never taken as
	// its value, and Set never fails, so the flag package never echoes the secret back in an "invalid value" message.
	var removed removedPasswordFlag
	fs.Var(&removed, "password", "REMOVED (breaking); use -password-file")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if *showVersion {
		return nil, errShowVersion
	}
	if removed.used {
		return nil, errPasswordFlagRemoved
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	provided := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })

	cfg, err := config.Load(config.CLIFlags{
		ListenAddr:     listen,
		BcastAddr:      bcast,
		BcastListen:    bcastListen,
		PollInterval:   interval,
		MaxPayloadSize: maxPayload,
		LogLevel:       logLevel,
		ConfigPath:     configPath,

		ClipboardBackend: backend,
		PullThreshold:    pullThreshold,
		PullSettle:       pullSettle,
		Provided:         provided,
	})
	if err != nil {
		return nil, err
	}

	return &options{cfg: cfg, passwordFile: *passwordFile}, nil
}

// errHelp is returned by parseOptions for -h/-help; main exits 0.
var errHelp = flag.ErrHelp

func isHelp(err error) bool { return errors.Is(err, errHelp) }

// errPasswordFlagRemoved is the whole answer to anyone still passing -password: what happened, why, and exactly what to do.
var errPasswordFlagRemoved = errors.New("the -password flag has been removed, because a secret on the command line is visible to every " +
	"local user (ps, /proc/<pid>/cmdline) and is saved in the shell history. Put the password in a file only you can read and pass its path: " +
	"`umask 077; printf '%s\\n' 'YOUR-PASSWORD' > ~/.config/clipshare/password` (or chmod 600 the file), then run `clipshare -password-file ~/.config/clipshare/password`; " +
	"or read it from stdin with `clipshare -password-file -`. Every machine must use the same password")

// removedPasswordFlag records that the removed -password flag appeared on the command line.
type removedPasswordFlag struct{ used bool }

func (r *removedPasswordFlag) String() string   { return "" }
func (r *removedPasswordFlag) Set(string) error { r.used = true; return nil }
func (r *removedPasswordFlag) IsBoolFlag() bool { return true }
