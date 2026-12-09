package inventory

import (
	"encoding/json"
	"strings"
	"testing"
)

func sampleRecord() Record {
	return Record{
		Name: "gpu1", State: "up",
		RAMTotal: 64 << 30, RAMAvail: 33 << 30, // 31 GiB used
		DiskFree: 410 << 30,
		Load1:    0.4,
		Sessions: SessionCounts{Busy: 1, Idle: 2},
		RTTUs:    2000,
		Tags:     []string{"gpu"},
	}
}

func TestLineMatchesPRD15Example(t *testing.T) {
	const want = "gpu1  up  ram 31/64G  disk 410G  load 0.4  sess 3  rtt 2ms  tags gpu"
	if got := sampleRecord().Line(); got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

func TestLineOmitsUnknownRTTAndEmptyTags(t *testing.T) {
	r := sampleRecord()
	r.RTTUs, r.Tags = 0, nil
	const want = "gpu1  up  ram 31/64G  disk 410G  load 0.4  sess 3"
	if got := r.Line(); got != want {
		t.Fatalf("got %q", got)
	}
	r.RTTUs = 300 // under 1ms but known
	if got := r.Line(); !strings.Contains(got, "rtt <1ms") {
		t.Fatal(got)
	}
}

func TestLineSmallMachines(t *testing.T) {
	r := Record{Name: "pi", RAMTotal: 2 << 30, RAMAvail: 1<<30 + 1<<29, DiskFree: 5 << 30, Load1: 1.04, State: "stale"}
	if got, want := r.Line(), "pi  stale  ram 0.5/2G  disk 5G  load 1.0  sess 0"; got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
	r.DiskFree = 2 << 40
	if got := r.diskField(); got != "disk 2T" {
		t.Fatal(got)
	}
	r.DiskFree = 300 << 20
	if got := r.diskField(); got != "disk 300M" {
		t.Fatal(got)
	}
}

func TestLineBudget(t *testing.T) {
	r := sampleRecord()
	r.Tags = []string{"gpu", "big-disk", "fast-net"}
	r.Name = "machine-with-a-long-name"
	for _, max := range []int{MaxLineLen, 60, 50} {
		if got := r.LineN(max); len(got) > max {
			t.Fatalf("LineN(%d) = %d chars: %q", max, len(got), got)
		}
	}
	// the example itself is 68 characters: P15-R9's "<= 60" cannot hold for it.
	if n := len(sampleRecord().Line()); n != 68 {
		t.Fatalf("example is %d chars", n)
	}
	if got := sampleRecord().LineN(60); len(got) > 60 || !strings.HasPrefix(got, "gpu1  up  ram 31/64G") {
		t.Fatalf("LineN(60) = %q", got)
	}
}

func TestLineUnsupportedPrintsQuestionMark(t *testing.T) {
	r := sampleRecord()
	r.Unsupported = []string{"load", "ram"}
	got := r.Line()
	if !strings.Contains(got, "load ?") || !strings.Contains(got, "ram ?") {
		t.Fatal(got)
	}
}

func TestRecordJSONRoundTrip(t *testing.T) {
	b, err := sampleRecord().JSON()
	if err != nil {
		t.Fatal(err)
	}
	var back Record
	if err := json.Unmarshal(b, &back); err != nil || back.RAMTotal != 64<<30 || back.Name != "gpu1" || back.RTTUs != 2000 {
		t.Fatalf("%+v %v", back, err)
	}
	if sampleRecord().WithRTT(0).RTTUs != 0 {
		t.Fatal("WithRTT(0) clears")
	}
}
