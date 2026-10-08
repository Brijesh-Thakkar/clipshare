// Command compress measures what compressing a clipboard payload would cost and save, per payload and algorithm, using only the
// standard library (compress/flate). It exists to decide whether compression (M4) is worth building: it measures, it does not
// recommend. See docs/MEASUREMENTS.md section 6 and benchmarks/compress/prepare.sh.
//
//	go run ./benchmarks/compress DIR   (DIR from prepare.sh)
package main

import (
	"bytes"
	"compress/flate"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// links are the effective payload throughputs the analysis compares against, in bytes per second. They are assumptions about
// networks, not measurements of this machine's: a 100 Mbit/s link, a good Wi-Fi link (300 Mbit/s), gigabit Ethernet, and the
// loopback transfer measured in M3.5 (about 10 ms per MiB end to end, i.e. ~100 MiB/s, which includes the xclip read and write).
var links = []struct {
	name string
	bps  float64
}{
	{"100 Mbit/s", 100e6 / 8},
	{"300 Mbit/s Wi-Fi", 300e6 / 8},
	{"1 Gbit/s", 1e9 / 8},
	{"loopback M3.5 (~100 MiB/s)", 100 * 1024 * 1024},
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: compress DIR")
		os.Exit(2)
	}
	files, _ := filepath.Glob(filepath.Join(os.Args[1], "*"))
	sort.Strings(files)

	fmt.Println("| payload | bytes | level | compressed | ratio | compress | decompress | saved per CPU-second | " + linkHeader() + " |")
	fmt.Println("|---|---|---|---|---|---|---|---|" + linkSep() + "|")

	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, level := range []int{1, 6, 9} {
			comp := deflate(data, level)
			tc := timeOp(func() { _ = deflate(data, level) })
			td := timeOp(func() { inflate(comp) })
			if !bytes.Equal(inflate(comp), data) {
				fmt.Fprintln(os.Stderr, "round trip failed for", f)
				os.Exit(1)
			}

			saved := float64(len(data) - len(comp))
			cpu := (tc + td).Seconds()
			perCPU := "n/a"
			if saved > 0 && cpu > 0 {
				perCPU = fmt.Sprintf("%.0f MB/s", saved/cpu/1e6)
			} else if saved <= 0 {
				perCPU = "none (grew)"
			}

			row := fmt.Sprintf("| %s | %d | flate-%d | %d | %.3f | %s | %s | %s |",
				filepath.Base(f), len(data), level, len(comp), float64(len(comp))/float64(len(data)), dur(tc), dur(td), perCPU)
			for _, l := range links {
				// Net effect per transfer, sequential (no overlap of compression with sending): positive = compression finishes the
				// transfer sooner. wire time saved = saved bytes / throughput; cost = compress + decompress CPU time.
				net := saved/l.bps - cpu
				row += fmt.Sprintf(" %+.1f ms |", net*1000)
			}
			fmt.Println(row)
		}
	}
}

func linkHeader() string {
	s := ""
	for i, l := range links {
		if i > 0 {
			s += " | "
		}
		s += "net vs " + l.name
	}
	return s
}

func linkSep() string {
	s := ""
	for range links {
		s += "---|"
	}
	return s[:len(s)-1]
}

func dur(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%.0f µs", float64(d)/1e3)
	default:
		return fmt.Sprintf("%.1f ms", float64(d)/1e6)
	}
}

func deflate(data []byte, level int) []byte {
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, level)
	_, _ = w.Write(data)
	_ = w.Close()
	return b.Bytes()
}

func inflate(comp []byte) []byte {
	out, err := io.ReadAll(flate.NewReader(bytes.NewReader(comp)))
	if err != nil {
		panic(err)
	}
	return out
}

// timeOp returns the median time of repeated runs of f: at least 7 runs and at least 300 ms in total (more runs for tiny payloads).
func timeOp(f func()) time.Duration {
	f() // warm-up
	var runs []time.Duration
	start := time.Now()
	for len(runs) < 7 || time.Since(start) < 300*time.Millisecond {
		t := time.Now()
		f()
		runs = append(runs, time.Since(t))
		if len(runs) > 5000 {
			break
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i] < runs[j] })
	return runs[len(runs)/2]
}
