package inventory

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The parsers below are platform independent so tests can feed them fixtures anywhere.

var errFormat = errors.New("inventory: unexpected file format")

// parseLoadavg reads /proc/loadavg: "0.52 0.58 0.59 1/467 12345".
func parseLoadavg(b []byte) (l1, l5, l15 float64, err error) {
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return 0, 0, 0, errFormat
	}
	vals := [3]float64{}
	for i := 0; i < 3; i++ {
		if vals[i], err = strconv.ParseFloat(f[i], 64); err != nil {
			return 0, 0, 0, err
		}
	}
	return vals[0], vals[1], vals[2], nil
}

// meminfo holds the /proc/meminfo values we use, in bytes.
type meminfo struct{ Total, Available, SwapTotal, SwapFree uint64 }

func parseMeminfo(b []byte) (m meminfo, err error) {
	var haveTotal, haveAvail bool
	free, buffers, cached := uint64(0), uint64(0), uint64(0)
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, perr := strconv.ParseUint(f[0], 10, 64)
		if perr != nil {
			continue
		}
		if len(f) > 1 && strings.EqualFold(f[1], "kB") {
			n *= 1024
		}
		switch k {
		case "MemTotal":
			m.Total, haveTotal = n, true
		case "MemAvailable":
			m.Available, haveAvail = n, true
		case "MemFree":
			free = n
		case "Buffers":
			buffers = n
		case "Cached":
			cached = n
		case "SwapTotal":
			m.SwapTotal = n
		case "SwapFree":
			m.SwapFree = n
		}
	}
	if !haveTotal {
		return m, errFormat
	}
	if !haveAvail { // kernels before 3.14
		m.Available = free + buffers + cached
	}
	if m.Available > m.Total {
		m.Available = m.Total
	}
	return m, nil
}

// parseUptime reads the first field of /proc/uptime, in seconds.
func parseUptime(b []byte) (float64, error) {
	f := strings.Fields(string(b))
	if len(f) < 1 {
		return 0, errFormat
	}
	return strconv.ParseFloat(f[0], 64)
}

// cpuStat is the aggregate "cpu" line of /proc/stat plus the number of cpuN lines.
type cpuStat struct {
	Total, Idle uint64
	CPUs        int
}

func parseCPUStat(b []byte) (c cpuStat, err error) {
	seen := false
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "cpu") {
			continue
		}
		f := strings.Fields(line)
		if f[0] != "cpu" {
			if _, perr := strconv.Atoi(f[0][3:]); perr == nil {
				c.CPUs++
			}
			continue
		}
		if len(f) < 5 {
			return c, errFormat
		}
		// user nice system idle iowait irq softirq steal (guest is inside user).
		for i := 1; i < len(f) && i <= 8; i++ {
			n, perr := strconv.ParseUint(f[i], 10, 64)
			if perr != nil {
				return c, perr
			}
			c.Total += n
			if i == 4 || i == 5 {
				c.Idle += n
			}
		}
		seen = true
	}
	if !seen {
		return c, errFormat
	}
	return c, nil
}

// parseCgroupPath returns the cgroup v2 path from /proc/<pid>/cgroup ("0::/a/b"). ok is
// false on a pure cgroup v1 system.
func parseCgroupPath(b []byte) (path string, ok bool) {
	for _, line := range strings.Split(string(b), "\n") {
		if rest, found := strings.CutPrefix(line, "0::"); found {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}

// parseMemMax reads memory.max: a byte count or "max". limited is false for "max".
func parseMemMax(b []byte) (n uint64, limited bool, err error) {
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return 0, false, nil
	}
	n, err = strconv.ParseUint(s, 10, 64)
	return n, err == nil, err
}

// parseCPUMax reads cpu.max: "<quota|max> <period>". cpus is quota/period, limited false
// for "max".
func parseCPUMax(b []byte) (cpus float64, limited bool, err error) {
	f := strings.Fields(string(b))
	if len(f) < 1 {
		return 0, false, errFormat
	}
	if f[0] == "max" {
		return 0, false, nil
	}
	period := 100000.0
	if len(f) > 1 {
		if period, err = strconv.ParseFloat(f[1], 64); err != nil || period <= 0 {
			return 0, false, errFormat
		}
	}
	q, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, false, err
	}
	return q / period, true, nil
}

// parseKV reads flat-keyed files such as memory.stat ("anon 123\nfile 456").
func parseKV(b []byte) map[string]uint64 {
	m := map[string]uint64{}
	for _, line := range bytes.Split(b, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) == 2 {
			if n, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				m[f[0]] = n
			}
		}
	}
	return m
}

func parseUint(b []byte) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}

// existingDir returns dir, or its nearest existing parent.
func existingDir(dir string) (string, bool) {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			return d, true
		}
		if d == filepath.Dir(d) {
			return "", false
		}
	}
}
