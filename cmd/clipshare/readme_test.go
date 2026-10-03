package main

import (
	"bytes"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/config"
)

// TestREADMEMatchesTheCode keeps the configuration docs honest. The README
// was wrong twice in one session (invented Argon2id, then flags and defaults
// that did not exist), both times because it was written from intent rather
// than from the code. This fails if a flag is added/removed/changed without
// the README following.
func TestREADMEMatchesTheCode(t *testing.T) {
	isolate(t)

	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(raw)

	var usage bytes.Buffer
	_, _ = parseOptions([]string{"-h"}, &usage)

	// Flags and their defaults as printed by `-h`.
	flagRE := regexp.MustCompile(`(?m)^  -([a-z-]+)`)
	defRE := regexp.MustCompile(`\(default "?([^")]+)"?\)`)

	var registered []string
	text := usage.String()
	idx := flagRE.FindAllStringSubmatchIndex(text, -1)
	if len(idx) < 9 {
		t.Fatalf("found only %d flags in -h output; parser broken?\n%s", len(idx), text)
	}
	for i, m := range idx {
		name := text[m[2]:m[3]]
		end := len(text)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		block := text[m[0]:end]
		registered = append(registered, name)

		var row string
		for _, line := range strings.Split(readme, "\n") {
			if strings.HasPrefix(line, "| `-"+name+"`") {
				row = line
				break
			}
		}
		if row == "" {
			t.Errorf("flag -%s is not documented in the README flag table", name)
			continue
		}
		if d := defRE.FindStringSubmatch(block); d != nil && !strings.Contains(row, d[1]) {
			t.Errorf("README default for -%s does not contain the real default %q:\n%s", name, d[1], row)
		}
	}

	// Every flag the README documents must exist.
	docRE := regexp.MustCompile("(?m)^\\| `-([a-z-]+)`")
	for _, m := range docRE.FindAllStringSubmatch(readme, -1) {
		found := false
		for _, r := range registered {
			found = found || r == m[1]
		}
		if !found {
			t.Errorf("README documents -%s, which is not a real flag", m[1])
		}
	}

	// Every YAML key in the config struct is documented.
	typ := reflect.TypeOf(config.Config{})
	for i := 0; i < typ.NumField(); i++ {
		key := strings.Split(typ.Field(i).Tag.Get("yaml"), ",")[0]
		if !strings.Contains(readme, "`"+key+"`") {
			t.Errorf("YAML key %q is not documented in the README", key)
		}
	}

	// The README must not advertise a YAML password key as valid.
	if strings.Contains(readme, "\npassword:") {
		t.Error("README shows a password in YAML")
	}
}
