package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A binary that statically links third-party code must carry that code's licence notices. THIRD_PARTY_LICENSES ships in the repository and in every
// release tarball. This test makes it impossible for it to rot: every module the daemon is actually built from must have a section containing the
// module's licence (and NOTICE, where it has one) VERBATIM, and no section may name a module that is no longer linked.
func TestThirdPartyLicensesCoverEveryLinkedModule(t *testing.T) {
	raw, err := os.ReadFile("../../THIRD_PARTY_LICENSES")
	if err != nil {
		t.Fatalf("THIRD_PARTY_LICENSES is missing: %v", err)
	}
	doc := string(raw)

	out, err := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}

	linked := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		path, ver, dir := f[0], f[1], f[2]
		if linked[path] {
			continue
		}
		linked[path] = true

		if !strings.Contains(doc, "## "+path+" "+ver+"\n") {
			t.Errorf("THIRD_PARTY_LICENSES has no section for %s %s (run scripts/gen-third-party.sh)", path, ver)
			continue
		}

		for _, name := range []string{"LICENSE", "NOTICE"} {
			text, err := os.ReadFile(dir + "/" + name)
			if err != nil {
				if name == "LICENSE" {
					t.Errorf("%s has no LICENSE file in the module cache", path)
				}
				continue
			}
			if !strings.Contains(doc, strings.TrimSpace(string(text))) {
				t.Errorf("THIRD_PARTY_LICENSES does not contain %s's %s verbatim (a new version? run scripts/gen-third-party.sh)", path, name)
			}
		}
	}

	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "## ") && !strings.HasPrefix(line, "## The Go ") {
			f := strings.Fields(strings.TrimPrefix(line, "## "))
			if len(f) >= 1 && !linked[f[0]] {
				t.Errorf("THIRD_PARTY_LICENSES lists %q, which the daemon is not built from", line)
			}
		}
	}

	if !strings.Contains(doc, "## The Go standard library and runtime") {
		t.Error("the Go standard library and runtime (statically linked into every binary) are not credited")
	}
}
