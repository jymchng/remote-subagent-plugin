package spawn

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"syscall"
)

const (
	defaultMinFreeRAM  = 512 << 20
	defaultMinFreeDisk = 512 << 20
)

// DefaultGuard refuses a spawn when free RAM or free disk under dir is below the minimum
// (PRD-11 P11-R12). A figure that cannot be read (no /proc/meminfo on macOS, a missing
// dir) is not checked: the guard fails open rather than blocking every spawn.
func DefaultGuard(dir string, minRAM, minDisk uint64) func() error {
	return func() error {
		if ram, ok := freeRAM(); ok && ram < minRAM {
			return newErr(CodeResourceExhausted, "free RAM %d MiB is below the minimum %d MiB",
				ram>>20, minRAM>>20)
		}
		if dir != "" {
			if disk, ok := freeDisk(dir); ok && disk < minDisk {
				return newErr(CodeResourceExhausted, "free disk %d MiB under %s is below the minimum %d MiB",
					disk>>20, dir, minDisk>>20)
			}
		}
		return nil
	}
}

func freeRAM() (uint64, bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	var avail, free uint64
	var haveAvail, haveFree bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemAvailable":
			avail, haveAvail = kb<<10, true
		case "MemFree":
			free, haveFree = kb<<10, true
		}
	}
	switch {
	case haveAvail:
		return avail, true
	case haveFree:
		return free, true
	}
	return 0, false
}

func freeDisk(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true
}
