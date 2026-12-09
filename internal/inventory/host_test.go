//go:build linux

package inventory

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func fixtureHost(name string) (proc, cg string) {
	return filepath.Join("testdata", name, "proc"), filepath.Join("testdata", name, "cgroup")
}

func TestReadHostPlain(t *testing.T) {
	proc, cg := fixtureHost("host")
	h := readHost(proc, cg)
	if len(h.unsupported) != 0 {
		t.Fatalf("unsupported: %v", h.unsupported)
	}
	if h.cpus != 8 || h.load1 != 0.42 || h.load5 != 0.58 || h.load15 != 0.71 ||
		h.memTotal != 64<<30 || h.memAvail != 33<<30 || h.swapUsed != 1<<30 || h.uptime != 86400.50 ||
		h.memLimit != 0 || h.cpuLimit != 0 {
		t.Fatalf("%+v", h)
	}
}

func TestCgroupV2Limits(t *testing.T) {
	proc, cg := fixtureHost("ctr")
	h := readHost(proc, cg)
	// Leaf memory.max 2 GiB (parent "max"); leaf cpu.max 1.5 CPUs beats the parent's 4.
	if h.memLimit != 2<<30 || h.memTotal != 2<<30 {
		t.Fatalf("total RAM in a 2 GiB container must be 2 GiB: limit=%d total=%d", h.memLimit, h.memTotal)
	}
	if h.cpuLimit != 1.5 || h.cpus != 8 {
		t.Fatalf("cpu limit %v cpus %d", h.cpuLimit, h.cpus)
	}
	// available = limit - (memory.current - inactive_file) = 2147483648 - (805306368-105306368)
	if h.memAvail != 2147483648-700000000 {
		t.Fatalf("avail %d", h.memAvail)
	}
	if h.swapUsed != 262144 {
		t.Fatalf("swap %d", h.swapUsed)
	}
}

func TestCgroupV2MaxMeansNoLimit(t *testing.T) {
	proc, cg := fixtureHost("ctr-max")
	h := readHost(proc, cg)
	if h.memLimit != 0 || h.cpuLimit != 0 || h.memTotal != 64<<30 || h.memAvail != 33<<30 {
		t.Fatalf("%+v", h)
	}
}

func TestCgroupParentLimitBinds(t *testing.T) {
	proc, cg := fixtureHost("ctr-parent")
	h := readHost(proc, cg)
	if h.memLimit != 1<<30 || h.memTotal != 1<<30 || h.memAvail != 1<<30-100000000 {
		t.Fatalf("%+v", h)
	}
}

func TestMissingProcFilesAreReportedNotFatal(t *testing.T) {
	h := readHost(t.TempDir(), t.TempDir())
	want := map[string]bool{"load": true, "ram": true, "swap": true, "uptime": true, "cpu_util": true}
	for _, u := range h.unsupported {
		delete(want, u)
	}
	if len(want) != 0 {
		t.Fatalf("not reported: %v (got %v)", want, h.unsupported)
	}
}

func TestSamplerFixtureRecord(t *testing.T) {
	proc, cg := fixtureHost("ctr")
	s := New(Config{Name: "gpu1", ProcRoot: proc, CgroupRoot: cg, WorkDir: t.TempDir(),
		Sessions: func() SessionCounts { return SessionCounts{Busy: 1, Idle: 2} }})
	r := s.Current()
	if r.RAMTotal != 2<<30 || r.MemLimit != 2<<30 || r.CPULimit != 1.5 || r.EffectiveCPUs() != 1.5 {
		t.Fatalf("%+v", r)
	}
	if r.Sessions.Total() != 3 || r.CPUUtilPct != -1 || r.DiskTotal == 0 || r.Name != "gpu1" {
		t.Fatalf("%+v", r)
	}
}

// Live smoke test: the real /proc against `free -b` and `df`, within 5%.
func TestLiveAgainstFreeAndDf(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Name: "live", WorkDir: dir}).Current()

	cg, _ := os.ReadFile("/proc/self/cgroup")
	if p, ok := parseCgroupPath(cg); ok && r.MemLimit != 0 {
		t.Skipf("cgroup memory limit in force (%s): free -b reports the host, not the container", p)
	}
	within := func(name string, got, want uint64) {
		t.Helper()
		if want == 0 {
			t.Fatalf("%s: reference is zero", name)
		}
		diff := float64(got) - float64(want)
		if diff < 0 {
			diff = -diff
		}
		t.Logf("%s: got %d, reference %d (%.2f%%)", name, got, want, 100*diff/float64(want))
		if diff/float64(want) > 0.05 {
			t.Errorf("%s: got %d, reference %d", name, got, want)
		}
	}

	if out, err := exec.Command("free", "-b").Output(); err != nil {
		t.Logf("no free(1): %v", err)
	} else {
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) >= 7 && f[0] == "Mem:" {
				total, _ := strconv.ParseUint(f[1], 10, 64)
				avail, _ := strconv.ParseUint(f[6], 10, 64)
				within("RAM total", r.RAMTotal, total)
				within("RAM available", r.RAMAvail, avail)
			}
		}
	}
	if out, err := exec.Command("df", "-B1", "--output=size,avail", dir).Output(); err != nil {
		t.Logf("no df: %v", err)
	} else {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		f := strings.Fields(lines[len(lines)-1])
		total, _ := strconv.ParseUint(f[0], 10, 64)
		avail, _ := strconv.ParseUint(f[1], 10, 64)
		within("disk total", r.DiskTotal, total)
		within("disk free", r.DiskFree, avail)
	}
	if r.CPUs < 1 || r.UptimeSec <= 0 || len(r.Unsupported) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestDiskUsageUsesNearestExistingParent(t *testing.T) {
	d := t.TempDir()
	total, free, ok := diskUsage(filepath.Join(d, "not", "yet", "created"))
	if !ok || total == 0 || free > total {
		t.Fatal(total, free, ok)
	}
}
