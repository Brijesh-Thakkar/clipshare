package e2e

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Measurements, not assertions. Run with
//
//	CLIPSHARE_MEASURE=1 CLIPSHARE_MEASURE_OUT=/tmp/measure.txt go test ./test/e2e -run Measure -v -timeout 30m
//
// They use two REAL daemons on loopback, each on its own private Xvfb with the real xclip, so they include
// everything except a real network and a real desktop. Numbers from them are one machine's readings
// (docs/MEASUREMENTS.md records the hardware), never guarantees.

func measuring(t *testing.T) {
	t.Helper()
	if os.Getenv("CLIPSHARE_MEASURE") == "" {
		t.Skip("set CLIPSHARE_MEASURE=1 to run the measurements")
	}
}

func emit(t *testing.T, format string, args ...any) {
	t.Helper()
	line := fmt.Sprintf(format, args...)
	t.Log(line)
	if p := os.Getenv("CLIPSHARE_MEASURE_OUT"); p != "" {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
}

// cpuSeconds is the CPU time of a process and of its waited-for children (the xclip runs), from /proc.
func cpuSeconds(t *testing.T, pid int) float64 {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:]) // fields after "(comm) "
	var ticks float64
	for _, i := range []int{11, 12, 13, 14} { // utime stime cutime cstime (field 14..17 of the full line)
		v, _ := strconv.ParseFloat(f[i], 64)
		ticks += v
	}
	return ticks / 100 // CLK_TCK is 100 on Linux
}

func rssMiB(t *testing.T, pid int) float64 {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	m := regexp.MustCompile(`VmHWM:\s+(\d+) kB`).FindStringSubmatch(string(b))
	if m == nil {
		return 0
	}
	kb, _ := strconv.ParseFloat(m[1], 64)
	return kb / 1024
}

func median(d []time.Duration) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

func minmax(d []time.Duration) (time.Duration, time.Duration) {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[0], s[len(s)-1]
}

var tsRe = regexp.MustCompile(`time=(\S+) level=\w+ msg="debounced pull".*event=(fetching|applied)`)

// pullPhases returns, from a daemon's debug log, how long each fetch took from "fetching" to "applied"
// (the fetch round trip, verification and the clipboard write).
func pullPhases(log string) []time.Duration {
	var out []time.Duration
	var started time.Time
	for _, line := range strings.Split(log, "\n") {
		m := tsRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ts, err := time.Parse("2006-01-02T15:04:05.000Z07:00", m[1])
		if err != nil {
			continue
		}
		if m[2] == "fetching" {
			started = ts
		} else if !started.IsZero() {
			out = append(out, ts.Sub(started))
			started = time.Time{}
		}
	}
	return out
}

func TestMeasureLargeImageTransfer(t *testing.T) {
	measuring(t)

	sizes := []struct {
		name string
		side int // noise RGBA image side; PNG size is about 3 bytes per pixel
	}{{"~100 KiB", 185}, {"~1 MiB", 590}, {"~3 MiB", 1025}, {"~8 MiB", 1640}}

	modes := []struct {
		name  string
		extra []string
		n     int
	}{
		{"inline (-pull-threshold 0)", []string{"-pull-threshold", "0"}, 12},
		{"announce/fetch, settle 100ms", []string{"-pull-threshold", "1", "-pull-settle", "100ms"}, 12},
		{"announce/fetch, settle 2s (default)", []string{"-pull-threshold", "1"}, 4},
	}

	emit(t, "## large-image transfer, A's xclip copy returns -> B's clipboard offers identical bytes")
	emit(t, "| mode | size | actual bytes | median | min | max | n | fetch+apply on B (median) |")
	emit(t, "|---|---|---|---|---|---|---|---|")

	for _, mode := range modes {
		p := startPair(t, append([]string{"-clipboard-backend", "auto"}, mode.extra...)...)
		for si, sz := range sizes {
			var lat []time.Duration
			var actual int
			logOffset := len(p.logsB.String())
			for i := 0; i < mode.n; i++ {
				img := noiseImagePNG(t, sz.side, sz.side, int64(si*1000+i+1))
				actual = len(img)
				copyImageOnDisplay(t, p.displayA, img)
				t0 := time.Now()
				deadline := t0.Add(60 * time.Second)
				for {
					if bytes.Equal(readOnDisplay(p.displayB, "image/png"), img) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s %s: iteration %d never arrived", mode.name, sz.name, i)
					}
					time.Sleep(3 * time.Millisecond)
				}
				lat = append(lat, time.Since(t0))
				time.Sleep(400 * time.Millisecond)
			}
			lo, hi := minmax(lat)
			fa := "n/a"
			if ph := pullPhases(p.logsB.String()[logOffset:]); len(ph) > 0 {
				fa = median(ph).Round(100 * time.Microsecond).String()
			}
			emit(t, "| %s | %s | %d | %s | %s | %s | %d | %s |", mode.name, sz.name, actual,
				median(lat).Round(time.Millisecond), lo.Round(time.Millisecond), hi.Round(time.Millisecond), len(lat), fa)
		}
	}
}

// CPU and memory of the two daemons while a user keeps copying images, in each detection mode.
func TestMeasureDetectionModesUnderActivity(t *testing.T) {
	measuring(t)

	emit(t, "## CPU while images are copied every 2 s for 60 s (A copies, B receives); daemon + its xclip children")
	emit(t, "| detection mode | image | A CPU ms/s | B CPU ms/s | A peak RSS | B peak RSS |")
	emit(t, "|---|---|---|---|---|---|")

	for _, mode := range []struct {
		name  string
		extra []string
	}{
		{"events (auto)", []string{"-clipboard-backend", "auto"}},
		{"polling 250ms", []string{"-clipboard-backend", "xclip", "-interval", "250ms"}},
		{"polling 500ms", []string{"-clipboard-backend", "xclip", "-interval", "500ms"}},
	} {
		for _, sz := range []struct {
			name string
			side int
		}{{"~1 MiB PNG", 590}, {"~100 KiB PNG", 185}} {
			p := startPair(t, append(mode.extra, "-pull-threshold", "0")...)
			time.Sleep(2 * time.Second)

			a0, b0 := cpuSeconds(t, p.cmdA.Process.Pid), cpuSeconds(t, p.cmdB.Process.Pid)
			start := time.Now()
			for i := 0; time.Since(start) < 60*time.Second; i++ {
				img := noiseImagePNG(t, sz.side, sz.side, int64(i+1))
				copyImageOnDisplay(t, p.displayA, img)
				deadline := time.Now().Add(20 * time.Second)
				for !bytes.Equal(readOnDisplay(p.displayB, "image/png"), img) && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				time.Sleep(time.Until(start.Add(time.Duration(i+1) * 2 * time.Second)))
			}
			el := time.Since(start).Seconds()
			a1, b1 := cpuSeconds(t, p.cmdA.Process.Pid), cpuSeconds(t, p.cmdB.Process.Pid)
			emit(t, "| %s | %s | %.1f | %.1f | %.0f MiB | %.0f MiB |", mode.name, sz.name,
				(a1-a0)*1000/el, (b1-b0)*1000/el, rssMiB(t, p.cmdA.Process.Pid), rssMiB(t, p.cmdB.Process.Pid))
		}
	}
}
