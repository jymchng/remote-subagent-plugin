package inventory

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t testing.TB, rel ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, rel...)...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestParseMeminfo(t *testing.T) {
	m, err := parseMeminfo(fixture(t, "host", "proc", "meminfo"))
	if err != nil {
		t.Fatal(err)
	}
	// kB values are KiB: 67108864 kB = 64 GiB, 34603008 kB = 33 GiB.
	if m.Total != 64<<30 || m.Available != 33<<30 || m.SwapTotal != 4<<30 || m.SwapFree != 3<<30 {
		t.Fatalf("%+v", m)
	}
}

func TestParseMeminfoOldKernelHasNoMemAvailable(t *testing.T) {
	m, err := parseMeminfo(fixture(t, "meminfo-old"))
	if err != nil {
		t.Fatal(err)
	}
	// free + buffers + cached = 1000000 + 500000 + 1500000 kB
	if m.Total != 8000000*1024 || m.Available != 3000000*1024 {
		t.Fatalf("%+v", m)
	}
}

func TestParseMeminfoErrors(t *testing.T) {
	if _, err := parseMeminfo([]byte("MemFree: 1 kB\n")); err == nil {
		t.Fatal("no MemTotal must be an error")
	}
	if _, err := parseMeminfo(nil); err == nil {
		t.Fatal("empty must be an error")
	}
	m, err := parseMeminfo([]byte("MemTotal: 100 kB\nMemAvailable: 900 kB\n"))
	if err != nil || m.Available != m.Total {
		t.Fatalf("available must be capped at total: %+v %v", m, err)
	}
}

func TestParseLoadavg(t *testing.T) {
	a, b, c, err := parseLoadavg(fixture(t, "host", "proc", "loadavg"))
	if err != nil || a != 0.42 || b != 0.58 || c != 0.71 {
		t.Fatalf("%v %v %v %v", a, b, c, err)
	}
	for _, bad := range []string{"", "1 2", "x y z"} {
		if _, _, _, err := parseLoadavg([]byte(bad)); err == nil {
			t.Fatalf("%q must fail", bad)
		}
	}
}

func TestParseUptime(t *testing.T) {
	u, err := parseUptime(fixture(t, "host", "proc", "uptime"))
	if err != nil || u != 86400.50 {
		t.Fatal(u, err)
	}
	if _, err := parseUptime(nil); err == nil {
		t.Fatal("empty must fail")
	}
}

func TestParseCPUStat(t *testing.T) {
	c, err := parseCPUStat(fixture(t, "host", "proc", "stat"))
	if err != nil {
		t.Fatal(err)
	}
	// 1000+100+400+7000+300+0+100+100 = 9000 ; idle = 7000 + iowait 300
	if c.Total != 9000 || c.Idle != 7300 || c.CPUs != 8 {
		t.Fatalf("%+v", c)
	}
	if _, err := parseCPUStat([]byte("intr 1\n")); err == nil {
		t.Fatal("no cpu line must fail")
	}
}

func TestParseCgroupFiles(t *testing.T) {
	cases := []struct {
		in      string
		n       uint64
		limited bool
	}{{"2147483648\n", 2147483648, true}, {"max\n", 0, false}}
	for _, c := range cases {
		n, lim, err := parseMemMax([]byte(c.in))
		if err != nil || n != c.n || lim != c.limited {
			t.Fatalf("memory.max %q: %d %v %v", c.in, n, lim, err)
		}
	}
	if _, _, err := parseMemMax([]byte("junk")); err == nil {
		t.Fatal("junk memory.max must fail")
	}

	cpuCases := []struct {
		in      string
		cpus    float64
		limited bool
	}{{"150000 100000\n", 1.5, true}, {"max 100000\n", 0, false}, {"50000\n", 0.5, true}, {"max\n", 0, false}}
	for _, c := range cpuCases {
		v, lim, err := parseCPUMax([]byte(c.in))
		if err != nil || !near(v, c.cpus) || lim != c.limited {
			t.Fatalf("cpu.max %q: %v %v %v", c.in, v, lim, err)
		}
	}
	if _, _, err := parseCPUMax([]byte("100 0")); err == nil {
		t.Fatal("zero period must fail")
	}

	p, ok := parseCgroupPath([]byte("12:cpu:/x\n0::/a/b\n"))
	if !ok || p != "/a/b" {
		t.Fatal(p, ok)
	}
	if _, ok := parseCgroupPath([]byte("12:cpu:/x\n")); ok {
		t.Fatal("cgroup v1 only must report !ok")
	}
}
