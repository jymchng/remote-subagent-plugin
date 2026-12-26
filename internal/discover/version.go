package discover

import (
	"strconv"
	"strings"
)

// Tested Claude Code range (PRD-10 P10-R8). Layout facts were verified on 2.1.336; the
// recorded fixtures cover 2.1.332 to 2.1.339 and 2.1.352, whose session files the golden test
// parses. 2.1.352 also ran the Wave 5 two-machine run end to end, and `rsap doctor --wire` passed
// against 2.1.351 session files. 2.1.356 ran the hand-off, fetch, move and MCP runs of PRD-25 and
// PRD-28 on two machines, 2.1.357 all live suites and a run on five machines, 2.1.358 the live suites on one computer. Outside the range the scanner warns and carries on.
const (
	TestedMin = "2.1.332"
	TestedMax = "2.1.358"
)

// parseVersion extracts major.minor.patch from strings such as "2.1.336" or
// "2.1.336 (Claude Code)".
func parseVersion(s string) (v [3]int, ok bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t("); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "v")
	parts := strings.Split(s, ".")
	if len(parts) < 3 {
		return v, false
	}
	for i := 0; i < 3; i++ {
		p := parts[i]
		if j := strings.IndexAny(p, "-+"); j >= 0 { // 2.1.336-beta
			p = p[:j]
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// InTestedRange reports whether v lies in [TestedMin, TestedMax]. ok is false when v does
// not parse as a version.
func InTestedRange(v string) (in, ok bool) {
	got, ok := parseVersion(v)
	if !ok {
		return false, false
	}
	lo, _ := parseVersion(TestedMin)
	hi, _ := parseVersion(TestedMax)
	return cmp3(got, lo) >= 0 && cmp3(got, hi) <= 0, true
}

func cmp3(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
