package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A released project has a way in for contributors and a code of conduct, the README points at them, and the files they tell you to run exist: a
// CONTRIBUTING that names a script that was renamed is worse than none.
func TestProjectDocsExistAndOnlyReferenceThingsThatExist(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile("../../" + p)
		if err != nil {
			t.Fatalf("%s is missing: %v", p, err)
		}
		return string(b)
	}

	coc := read("CODE_OF_CONDUCT.md")
	for _, want := range []string{"Contributor Covenant", "version 2.1", "## Our Pledge", "## Enforcement Guidelines", "### 4. Permanent Ban"} {
		if !strings.Contains(coc, want) {
			t.Errorf("CODE_OF_CONDUCT.md lacks %q", want)
		}
	}
	if strings.Contains(coc, "[INSERT CONTACT METHOD]") {
		t.Error("CODE_OF_CONDUCT.md still has the template's placeholder contact")
	}

	readme := read("README.md")
	for _, f := range []string{"CONTRIBUTING.md", "CODE_OF_CONDUCT.md", "SECURITY.md", "LICENSE", "THIRD_PARTY_LICENSES"} {
		if !strings.Contains(readme, f) {
			t.Errorf("README.md does not mention %s", f)
		}
	}

	paths := regexp.MustCompile("(?:scripts|deployments/systemd|docs|benchmarks)/[A-Za-z0-9_./-]*[A-Za-z0-9_]\\.(?:sh|md)")
	for _, doc := range []string{"CONTRIBUTING.md", "README.md"} {
		for _, p := range paths.FindAllString(read(doc), -1) {
			if _, err := os.Stat("../../" + p); err != nil {
				t.Errorf("%s refers to %s, which does not exist", doc, p)
			}
		}
	}
}
