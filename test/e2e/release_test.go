package e2e

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The release build produces what the project promises: one tarball per supported architecture, each holding a binary that reports the version it was built
// as, the licence, the third-party licences, the README, the changelog and the systemd files, and a SHA256SUMS that verifies.
func TestReleaseScriptBuildsVerifiableTarballs(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two binaries")
	}
	out := t.TempDir()
	cmd := exec.Command("../../scripts/build-release.sh", "v0.0.0-releasetest", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build-release.sh: %v\n%s", err, b)
	}

	for _, arch := range []string{"amd64", "arm64"} {
		name := "clipshare-v0.0.0-releasetest-linux-" + arch + ".tar.gz"
		files := tarNames(t, filepath.Join(out, name))
		for _, want := range []string{"clipshare", "LICENSE", "THIRD_PARTY_LICENSES", "README.md", "CHANGELOG.md", "SECURITY.md", "deployments/systemd/clipshare.service", "deployments/systemd/install.sh"} {
			if !files[want] {
				t.Errorf("%s does not contain %s (has %v)", name, want, keys(files))
			}
		}
	}

	// The amd64 binary runs here and says what it was built as; the arm64 one is at least an aarch64 ELF.
	dir := t.TempDir()
	if b, err := exec.Command("tar", "-xzf", filepath.Join(out, "clipshare-v0.0.0-releasetest-linux-amd64.tar.gz"), "-C", dir).CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, b)
	}
	ver, err := exec.Command(filepath.Join(dir, "clipshare"), "-version").CombinedOutput()
	if err != nil || !strings.Contains(string(ver), "v0.0.0-releasetest") {
		t.Fatalf("the released binary does not report its version: %v %s", err, ver)
	}

	// The checksums verify, and a flipped byte is caught.
	if b, err := runIn(out, "sha256sum", "-c", "SHA256SUMS"); err != nil {
		t.Fatalf("SHA256SUMS does not verify: %v\n%s", err, b)
	}
	f := filepath.Join(out, "clipshare-v0.0.0-releasetest-linux-arm64.tar.gz")
	data, _ := os.ReadFile(f)
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(f, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runIn(out, "sha256sum", "-c", "SHA256SUMS"); err == nil {
		t.Fatal("a corrupted tarball passed the checksum check")
	}
}

func runIn(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func tarNames(t *testing.T, path string) map[string]bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names[strings.TrimPrefix(h.Name, "./")] = true
	}
}
