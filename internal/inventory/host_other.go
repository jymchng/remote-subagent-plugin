//go:build !linux

package inventory

import "runtime"

// hostStats: see host_linux.go.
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

// readHost is the non-Linux stub (Darwin included). PRD-15 P15-R2 wants sysctl and
// host_statistics, but reading them needs either cgo or golang.org/x/sys, and this
// module allows neither. Only the CPU count (runtime.NumCPU) and, via diskUsage, disk are
// real; everything else is reported as explicitly unsupported rather than as a made-up
// zero, and Line() prints "?" for it.
func readHost(procRoot, cgroupRoot string) hostStats {
	return hostStats{
		cpus:        runtime.NumCPU(),
		unsupported: []string{"load", "ram", "swap", "uptime", "cpu_util"},
	}
}
