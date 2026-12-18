package main

// `loadtest benchgate`: the decision of the CI benchmark gate (P19-R6). It reads the CSV that
// `benchstat -format csv base.txt head.txt` prints and fails when a benchmark got slower by more
// than the threshold (benchstat prints a percentage only for a statistically significant
// change, p < 0.05; "~" means no detectable change) or allocates more per op than on the base.
// Benchmarks present on one side only are listed and ignored.

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type gateFinding struct {
	Name, Unit, Old, New, Delta string
}

func runBenchGate(args []string) error {
	fs := newFlags("benchgate")
	threshold := fs.Float64("threshold", 10, "maximum ns/op increase in percent")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: loadtest benchgate [-threshold 10] benchstat.csv")
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()
	bad, checked, err := benchGate(f, *threshold)
	if err != nil {
		return err
	}
	fmt.Printf("benchgate: %d comparisons checked, threshold +%.0f%% sec/op, any allocs/op increase\n", checked, *threshold)
	for _, b := range bad {
		fmt.Printf("REGRESSION %s %s: %s -> %s (%s)\n", b.Name, b.Unit, b.Old, b.New, b.Delta)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d benchmark regression(s)", len(bad))
	}
	fmt.Println("benchgate: no regression")
	return nil
}

// benchGate parses benchstat's CSV: blocks separated by blank lines, each with a header row
// (",<old>,,<new>,,,"), a unit row (",sec/op,CI,sec/op,CI,vs base,P") and one row per
// benchmark ("Name,old,CI,new,CI,delta,P"), ending with a geomean row.
func benchGate(r io.Reader, threshold float64) (bad []gateFinding, checked int, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var unit string
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			unit = ""
			continue
		}
		rec, perr := csv.NewReader(strings.NewReader(line)).Read()
		if perr != nil || len(rec) < 6 {
			continue
		}
		if rec[0] == "" {
			if rec[1] != "" && (strings.Contains(rec[1], "/op") || strings.Contains(rec[1], "/s") || rec[1] == "sec/op") {
				unit = rec[1]
			}
			continue
		}
		if rec[0] == "geomean" || unit == "" {
			continue
		}
		name, old, nw, delta := rec[0], rec[1], rec[3], rec[5]
		if old == "" || nw == "" {
			continue // one side only
		}
		switch unit {
		case "sec/op":
			checked++
			if strings.HasPrefix(delta, "+") {
				p, perr := strconv.ParseFloat(strings.TrimSuffix(strings.TrimPrefix(delta, "+"), "%"), 64)
				if perr == nil && p > threshold {
					bad = append(bad, gateFinding{name, unit, old, nw, delta})
				}
			}
		case "allocs/op":
			checked++
			o, e1 := strconv.ParseFloat(old, 64)
			n, e2 := strconv.ParseFloat(nw, 64)
			if e1 == nil && e2 == nil && n > o+0.5 { // medians; allocs are whole numbers
				bad = append(bad, gateFinding{name, unit, old, nw, delta})
			}
		}
	}
	return bad, checked, sc.Err()
}
