package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// installEnv runs deployments/systemd/install.sh against throwaway directories
// and never calls systemctl, so it cannot touch the developer's real setup.
type installEnv struct {
	t                    *testing.T
	home, bin, unit, cfg string
	daemon               string
}

func newInstallEnv(t *testing.T) *installEnv {
	t.Helper()
	root := t.TempDir()
	e := &installEnv{
		t:      t,
		home:   filepath.Join(root, "home"),
		bin:    filepath.Join(root, "bin"),
		unit:   filepath.Join(root, "unit"),
		cfg:    filepath.Join(root, "cfg"),
		daemon: buildDaemon(t, root),
	}
	if err := os.MkdirAll(e.home, 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *installEnv) run(args ...string) (string, error) {
	e.t.Helper()
	cmd := exec.Command("bash", append([]string{"../../deployments/systemd/install.sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"HOME="+e.home,
		"CLIPSHARE_BIN_DIR="+e.bin,
		"CLIPSHARE_UNIT_DIR="+e.unit,
		"CLIPSHARE_CONFIG_DIR="+e.cfg,
		"CLIPSHARE_NO_SYSTEMCTL=1",
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func (e *installEnv) writePassword(content string, mode os.FileMode) string {
	e.t.Helper()
	if err := os.MkdirAll(e.cfg, 0o700); err != nil {
		e.t.Fatal(err)
	}
	p := filepath.Join(e.cfg, "password")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestInstallRefusesWithoutAUsablePassword(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}

	cases := map[string]struct {
		setup func(*installEnv)
		want  string
	}{
		"missing":        {func(*installEnv) {}, "no password file"},
		"group-readable": {func(e *installEnv) { e.writePassword("secret-value\n", 0o640) }, "chmod 600"},
		"world-readable": {func(e *installEnv) { e.writePassword("secret-value\n", 0o644) }, "chmod 600"},
		"empty":          {func(e *installEnv) { e.writePassword("", 0o600) }, "empty"},
	}
	for name, tc := range cases {
		e := newInstallEnv(t)
		tc.setup(e)
		out, err := e.run("install", "--binary", e.daemon, "--no-enable")
		if err == nil {
			t.Errorf("%s: install succeeded", name)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s: output %q lacks %q", name, out, tc.want)
		}
		if strings.Contains(out, "secret-value") {
			t.Errorf("%s: output leaks the password", name)
		}
		// Nothing may be installed when the secret is unusable: a service that
		// is enabled before its password exists just fails on every start.
		if exists(filepath.Join(e.bin, "clipshare")) || exists(filepath.Join(e.unit, "clipshare.service")) {
			t.Errorf("%s: files were installed despite the refusal", name)
		}
	}
}

func TestInstallWithExistingPassword(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}
	e := newInstallEnv(t)
	pw := e.writePassword("a-long-random-password\n", 0o600)

	out, err := e.run("install", "--binary", e.daemon, "--no-enable")
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}

	info, err := os.Stat(filepath.Join(e.bin, "clipshare"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("binary not installed 0755: %v %v", info, err)
	}
	got, _ := os.ReadFile(filepath.Join(e.unit, "clipshare.service"))
	want, _ := os.ReadFile("../../deployments/systemd/clipshare.service")
	if !bytes.Equal(got, want) {
		t.Fatal("installed unit differs from the shipped unit")
	}
	if b, _ := os.ReadFile(pw); string(b) != "a-long-random-password\n" {
		t.Fatal("existing password was modified")
	}
	if strings.Contains(out, "a-long-random-password") {
		t.Fatal("output leaks the password")
	}
}

func TestInstallGeneratePasswordIsPrivateAndNeverOverwritten(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}
	e := newInstallEnv(t)

	out, err := e.run("install", "--binary", e.daemon, "--generate-password", "--no-enable")
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	p := filepath.Join(e.cfg, "password")
	info, err := os.Stat(p)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("generated password must be 0600: %v %v", info, err)
	}
	if d, _ := os.Stat(e.cfg); d.Mode().Perm() != 0o700 {
		t.Fatalf("config dir must be 0700, got %v", d.Mode().Perm())
	}
	first, _ := os.ReadFile(p)
	if len(strings.TrimSpace(string(first))) < 20 {
		t.Fatalf("generated password too short: %d chars", len(first))
	}
	if strings.Contains(out, strings.TrimSpace(string(first))) {
		t.Fatal("the generated password was printed")
	}

	// Re-running (e.g. to upgrade the binary) must never replace the secret:
	// other devices already hold the old one.
	if out, err := e.run("install", "--binary", e.daemon, "--generate-password", "--no-enable"); err != nil {
		t.Fatalf("second install failed: %v\n%s", err, out)
	}
	second, _ := os.ReadFile(p)
	if !bytes.Equal(first, second) {
		t.Fatal("re-running install replaced the existing password")
	}
}

func TestInstallRejectsAnOutdatedBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}
	e := newInstallEnv(t)
	e.writePassword("a-long-random-password\n", 0o600)
	old := filepath.Join(t.TempDir(), "old")
	if err := os.WriteFile(old, []byte("#!/bin/sh\necho 'usage: -password only'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := e.run("install", "--binary", old, "--no-enable")
	if err == nil || !strings.Contains(out, "not a current clipshare build") {
		t.Fatalf("outdated binary accepted: err=%v out=%s", err, out)
	}
}

func TestUninstallKeepsThePasswordUnlessPurged(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}
	e := newInstallEnv(t)
	pw := e.writePassword("a-long-random-password\n", 0o600)
	if out, err := e.run("install", "--binary", e.daemon, "--no-enable"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if out, err := e.run("uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(filepath.Join(e.bin, "clipshare")) || exists(filepath.Join(e.unit, "clipshare.service")) {
		t.Fatal("uninstall left the binary or unit behind")
	}
	if !exists(pw) {
		t.Fatal("uninstall deleted the password; other devices still depend on it, so it must be kept by default")
	}

	if out, err := e.run("uninstall", "--purge"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(e.cfg) {
		t.Fatal("--purge left the config directory behind")
	}
}

func TestInstallScriptRejectsUnknownInput(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping install script test in short mode")
	}
	e := newInstallEnv(t)
	for _, args := range [][]string{{}, {"frobnicate"}, {"install", "--bogus"}, {"uninstall", "--bogus"}} {
		if _, err := e.run(args...); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
}

// BREAKING in v2.0.0: the real binary refuses -password, exits with the configuration-error status (so a supervisor does not restart-loop it) and
// says exactly what to use instead, without echoing what the user typed.
func TestTheRemovedPasswordFlagIsRefusedByTheBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	bin := buildDaemon(t, t.TempDir())

	for _, args := range [][]string{{"-password", "typed-secret-sentinel"}, {"-password=typed-secret-sentinel"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 78 {
			t.Errorf("%v: exit = %v, want 78", args, err)
		}
		for _, want := range []string{"removed", "-password-file", "stdin"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("%v: output lacks %q: %s", args, want, out)
			}
		}
		if strings.Contains(string(out), "typed-secret-sentinel") {
			t.Errorf("%v: the secret was echoed", args)
		}
	}
}

// `-version` on the real binary, stamped the way a release is built: it answers before anything else is needed (no password, no display) and exits 0.
func TestVersionOfAStampedBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon")
	}
	bin := filepath.Join(t.TempDir(), "clipshare")
	ld := "-X main.version=v9.9.9-e2e -X main.commit=feedbee -X main.date=2030-01-02T03:04:05Z"
	if out, err := exec.Command("go", "build", "-ldflags", ld, "-o", bin, "../../cmd/clipshare").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	cmd := exec.Command(bin, "-version")
	cmd.Env = []string{"PATH=/nonexistent"} // no DISPLAY, no xclip, no password: -version must not care
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("-version failed: %v\n%s", err, out)
	}
	for _, want := range []string{"v9.9.9-e2e", "feedbee", "2030-01-02T03:04:05Z", "protocol 3"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}
}
