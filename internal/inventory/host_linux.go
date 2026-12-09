//go:build linux

package inventory

import (
	"os"
	"path/filepath"
)

// hostStats is what a platform can tell us. Unset numeric fields are zero.
type hostStats struct {
	cpus                 int
	cpuLimit             float64
	load1, load5, load15 float64
	memTotal, memAvail   uint64
	memLimit             uint64
	swapUsed             uint64
	uptime               float64
	haveCPU              bool
	cpuTotal, cpuIdle    uint64
	unsupported          []string
}

// readHost reads /proc under procRoot and cgroup v2 under cgroupRoot. A file that cannot
// be read leaves its fields zero and is named in unsupported; it never fails the sample.
func readHost(procRoot, cgroupRoot string) hostStats {
	var h hostStats
	if b, err := os.ReadFile(filepath.Join(procRoot, "loadavg")); err == nil {
		if h.load1, h.load5, h.load15, err = parseLoadavg(b); err != nil {
			h.unsupported = append(h.unsupported, "load")
		}
	} else {
		h.unsupported = append(h.unsupported, "load")
	}
	if b, err := os.ReadFile(filepath.Join(procRoot, "meminfo")); err == nil {
		if m, err := parseMeminfo(b); err == nil {
			h.memTotal, h.memAvail = m.Total, m.Available
			if m.SwapTotal > m.SwapFree {
				h.swapUsed = m.SwapTotal - m.SwapFree
			}
		} else {
			h.unsupported = append(h.unsupported, "ram", "swap")
		}
	} else {
		h.unsupported = append(h.unsupported, "ram", "swap")
	}
	if b, err := os.ReadFile(filepath.Join(procRoot, "uptime")); err == nil {
		if h.uptime, err = parseUptime(b); err != nil {
			h.unsupported = append(h.unsupported, "uptime")
		}
	} else {
		h.unsupported = append(h.unsupported, "uptime")
	}
	if b, err := os.ReadFile(filepath.Join(procRoot, "stat")); err == nil {
		if c, err := parseCPUStat(b); err == nil {
			h.cpus, h.haveCPU, h.cpuTotal, h.cpuIdle = c.CPUs, true, c.Total, c.Idle
		}
	}
	if !h.haveCPU {
		h.unsupported = append(h.unsupported, "cpu_util")
	}
	applyCgroup(&h, procRoot, cgroupRoot)
	return h
}

// applyCgroup honours cgroup v2 limits (P15-R11). The limit that applies is the smallest
// one on the path from this process's cgroup up to the root, because a parent's limit caps
// its children. Where memory.max is the binding limit, total RAM becomes that limit and
// available RAM becomes limit - (memory.current - inactive_file), capped by the host's
// MemAvailable. With no cgroup v2 (or "max" everywhere) the host numbers stand.
func applyCgroup(h *hostStats, procRoot, cgroupRoot string) {
	rel := "/"
	if b, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup")); err == nil {
		if p, ok := parseCgroupPath(b); ok {
			rel = p
		} else {
			return // cgroup v1 only: not handled, host numbers stand
		}
	}
	var dirs []string // leaf first, root last
	for p := filepath.Clean("/" + rel); ; p = filepath.Dir(p) {
		dirs = append(dirs, filepath.Join(cgroupRoot, p))
		if p == "/" || p == "." {
			break
		}
	}
	var memDir string
	for _, d := range dirs {
		if b, err := os.ReadFile(filepath.Join(d, "memory.max")); err == nil {
			if n, limited, err := parseMemMax(b); err == nil && limited && (h.memLimit == 0 || n < h.memLimit) {
				h.memLimit, memDir = n, d
			}
		}
		if b, err := os.ReadFile(filepath.Join(d, "cpu.max")); err == nil {
			if c, limited, err := parseCPUMax(b); err == nil && limited && (h.cpuLimit == 0 || c < h.cpuLimit) {
				h.cpuLimit = c
			}
		}
	}
	if h.memLimit != 0 && (h.memTotal == 0 || h.memLimit < h.memTotal) {
		h.memTotal = h.memLimit
		avail := h.memLimit
		if b, err := os.ReadFile(filepath.Join(memDir, "memory.current")); err == nil {
			if cur, err := parseUint(b); err == nil {
				used := cur
				if sb, err := os.ReadFile(filepath.Join(memDir, "memory.stat")); err == nil {
					if inactive := parseKV(sb)["inactive_file"]; inactive < used {
						used -= inactive
					}
				}
				if used < h.memLimit {
					avail = h.memLimit - used
				} else {
					avail = 0
				}
			}
		}
		if h.memAvail == 0 || avail < h.memAvail {
			h.memAvail = avail
		}
		if b, err := os.ReadFile(filepath.Join(memDir, "memory.swap.current")); err == nil {
			if n, err := parseUint(b); err == nil {
				h.swapUsed = n
			}
		}
	} else {
		h.memLimit = 0 // a limit above physical RAM is not a limit
	}
}
