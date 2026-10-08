package e2e

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The Argon2id derivation needs a 64 MiB table, once, at startup. The Go runtime used to keep those pages for the life of the process, so
// an idle daemon held ~73 MiB resident instead of ~9 (docs/MEASUREMENTS.md section 7). The daemon now hands them back right after the
// derivation. This pins the steady state: once the daemon is listening, its resident memory must be far below the table's size.
// (The startup PEAK is still about the table's size, by necessity; this test says nothing about it.)
func TestIdleResidentMemoryIsFarBelowTheArgon2idTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	const tableMiB, limitMiB = 64, 32

	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	node := startLoopbackNode(t, bin, dir, "idle", freeTCPPort(t), freeUDPPort(t), freeUDPPort(t)) // returns once "listening on" was logged

	f, err := os.Open(fmt.Sprintf("/proc/%d/status", node.cmd.Process.Pid))
	if err != nil {
		t.Skipf("no /proc here: %v", err)
	}
	defer f.Close()

	var rssKiB int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			rssKiB, err = strconv.Atoi(strings.Fields(rest)[0])
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if rssKiB == 0 {
		t.Fatal("could not read VmRSS")
	}
	t.Logf("resident memory once listening: %d MiB (Argon2id table: %d MiB, limit %d MiB)", rssKiB/1024, tableMiB, limitMiB)
	if rssKiB/1024 >= limitMiB {
		t.Fatalf("the idle daemon holds %d MiB resident, at least %d: the Argon2id table was not returned to the OS", rssKiB/1024, limitMiB)
	}
}
