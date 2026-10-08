package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflow struct {
	Jobs map[string]struct {
		Name            string         `yaml:"name"`
		ContinueOnError any            `yaml:"continue-on-error"`
		Steps           []workflowStep `yaml:"steps"`
	} `yaml:"jobs"`
}

type workflowStep struct {
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

func loadWorkflow(t *testing.T) (workflow, string) {
	t.Helper()
	raw, err := os.ReadFile("../../.github/workflows/go.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatalf("the workflow is not valid YAML: %v", err)
	}
	return w, string(raw)
}

// CI is the last line of defence, so its configuration is tested like code: the checks a release depends on are present, they are not optional, and the
// formatting gate really fails on an unformatted file.
func TestCIRunsTheChecksTheReleaseDependsOn(t *testing.T) {
	w, raw := loadWorkflow(t)

	// 1. The build-and-test job: formatting, vet, build, and the race detector over everything, with the prerequisites REQUIRED (a missing tool must fail, not skip).
	bt, ok := w.Jobs["build-and-test"]
	if !ok {
		t.Fatal("no build-and-test job")
	}
	var all, fmtRun, testStep strings.Builder
	var testEnv map[string]string
	for _, s := range bt.Steps {
		all.WriteString(s.Run + "\n")
		if strings.Contains(s.Run, "gofmt -l") {
			fmtRun.WriteString(s.Run)
		}
		if strings.Contains(s.Run, "go test") {
			testStep.WriteString(s.Run)
			testEnv = s.Env
		}
	}
	for _, want := range []string{"gofmt -l", "go vet ./...", "go build"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("build-and-test does not run %q", want)
		}
	}
	if !strings.Contains(testStep.String(), "-race") || !strings.Contains(testStep.String(), "./...") {
		t.Errorf("the test step must run `go test -race ./...`: %q", testStep.String())
	}
	for _, env := range []string{"CLIPSHARE_REQUIRE_X11", "CLIPSHARE_REQUIRE_GTK"} {
		if testEnv[env] == "" {
			t.Errorf("the test step does not set %s, so a missing tool would skip tests instead of failing", env)
		}
	}
	if bt.ContinueOnError != nil {
		t.Error("build-and-test must not be allowed to fail")
	}

	// 2. Cross-compilation covers the platforms in scope (Linux on amd64 and arm64), and not macOS: the daemon needs X11 and macOS is out of scope.
	cc := w.Jobs["cross-compile"]
	var ccText strings.Builder
	for _, s := range cc.Steps {
		ccText.WriteString(s.Run + "\n")
	}
	for _, want := range []string{"GOOS=linux GOARCH=amd64", "GOOS=linux GOARCH=arm64"} {
		if !strings.Contains(ccText.String(), want) {
			t.Errorf("cross-compile does not build %q", want)
		}
	}
	if strings.Contains(raw, "darwin") {
		t.Error("the workflow still builds for macOS, which is out of scope for v1")
	}

	// 3. The network-namespace job blocks merges, and its image scenarios cannot silently skip.
	ns, ok := w.Jobs["netns-integration"]
	if !ok {
		t.Fatal("no netns-integration job")
	}
	if ns.ContinueOnError != nil {
		t.Error("the netns job is still allowed to fail (continue-on-error)")
	}
	var nsText strings.Builder
	for _, s := range ns.Steps {
		nsText.WriteString(s.Run + "\n")
	}
	for _, want := range []string{"xclip", "xvfb", "NETNS_REQUIRE_X11=1", "netns-test.sh"} {
		if !strings.Contains(nsText.String(), want) {
			t.Errorf("the netns job does not mention %q (scenarios 3-4 skip silently without the tools)", want)
		}
	}

	// 4. The formatting gate fails on a badly formatted file and passes on a formatted one: run its actual command.
	if fmtRun.Len() == 0 {
		t.Fatal("no formatting step")
	}
	run := func(src string) error {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", fmtRun.String())
		cmd.Dir = dir
		return cmd.Run()
	}
	if err := run("package a\n\nfunc F()   {}\n"); err == nil {
		t.Error("the formatting step passed an unformatted file")
	}
	if err := run("package a\n\nfunc F() {}\n"); err != nil {
		t.Errorf("the formatting step failed a formatted file: %v", err)
	}
}
