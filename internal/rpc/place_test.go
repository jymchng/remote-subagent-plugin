package rpc

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const gib = 1 << 30

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func live(name string, ram, disk uint64, load float64, sess int) Candidate {
	return Candidate{Machine: name, Alive: true, HasClaude: true, FreeRAM: ram * gib, FreeDisk: disk * gib,
		Load1: load, Sessions: sess, InventoryAt: t0.Add(-time.Second)}
}

func code(err error) string {
	var c interface{ ErrorCode() string }
	if errors.As(err, &c) {
		return c.ErrorCode()
	}
	return ""
}

func TestPlace(t *testing.T) {
	stale := live("old", 64, 500, 0, 0)
	stale.InventoryAt = t0.Add(-time.Minute)
	staleFlag := live("flag", 64, 500, 0, 0)
	staleFlag.Stale = true
	dead := live("dead", 64, 500, 0, 0)
	dead.Alive = false
	noClaude := live("bare", 64, 500, 0, 0)
	noClaude.HasClaude = false
	gpu := live("gpu1", 32, 100, 0.4, 1)
	gpu.Tags = []string{"gpu", "linux"}
	small := live("small", 4, 50, 0.1, 0)
	small.Tags = []string{"linux"}

	tests := []struct {
		name     string
		cands    []Candidate
		req      PlaceRequest
		want     string
		wantCode string
		errHas   string
		reason   string
	}{
		{name: "no candidates", wantCode: CodeNoMachineFits, errHas: "no machines"},
		{name: "one candidate", cands: []Candidate{gpu}, want: "gpu1", reason: "placed on gpu1: 32 GiB free RAM, load 0.4"},
		{name: "zero values do not divide by zero",
			cands: []Candidate{{Machine: "z", Alive: true, HasClaude: true}}, want: "z"},
		{name: "all zero ties by name",
			cands: []Candidate{{Machine: "b", Alive: true, HasClaude: true}, {Machine: "a", Alive: true, HasClaude: true}}, want: "a"},
		{name: "more ram and disk wins",
			cands: []Candidate{live("a", 8, 100, 0.5, 1), live("b", 64, 400, 0.5, 1)}, want: "b"},
		{name: "lower load wins when equal otherwise",
			cands: []Candidate{live("a", 16, 100, 3, 1), live("b", 16, 100, 0.2, 1)}, want: "b"},
		{name: "fewer sessions wins",
			cands: []Candidate{live("a", 16, 100, 1, 9), live("b", 16, 100, 1, 1)}, want: "b"},
		{name: "ties go to lowest RTT",
			cands: []Candidate{withRTT(live("a", 16, 100, 1, 1), 50*time.Millisecond), withRTT(live("b", 16, 100, 1, 1), 5*time.Millisecond)}, want: "b"},
		{name: "full tie goes to name",
			cands: []Candidate{live("b", 16, 100, 1, 1), live("a", 16, 100, 1, 1)}, want: "a"},
		{name: "dead skipped", cands: []Candidate{dead, small}, want: "small"},
		{name: "no claude skipped", cands: []Candidate{noClaude, small}, want: "small"},
		{name: "stale by age skipped", cands: []Candidate{stale, small}, want: "small"},
		{name: "stale by flag skipped", cands: []Candidate{staleFlag, small}, want: "small"},
		{name: "all stale",
			cands: []Candidate{stale, staleFlag}, wantCode: CodeNoMachineFits, errHas: "stale inventory"},
		{name: "min ram filter", cands: []Candidate{small, gpu}, req: PlaceRequest{MinRAM: 16 * gib}, want: "gpu1"},
		{name: "min disk filter", cands: []Candidate{small, gpu}, req: PlaceRequest{MinDisk: 80 * gib}, want: "gpu1"},
		{name: "tag filter", cands: []Candidate{small, gpu}, req: PlaceRequest{Tags: []string{"gpu"}}, want: "gpu1"},
		{name: "all tags required", cands: []Candidate{small, gpu}, req: PlaceRequest{Tags: []string{"linux", "gpu"}}, want: "gpu1"},
		{name: "tag nobody has", cands: []Candidate{small, gpu}, req: PlaceRequest{Tags: []string{"tpu"}},
			wantCode: CodeNoMachineFits, errHas: "tag tpu"},
		{name: "exclude", cands: []Candidate{gpu, small}, req: PlaceRequest{Exclude: []string{"gpu1"}}, want: "small"},
		{name: "exclude all", cands: []Candidate{gpu}, req: PlaceRequest{Exclude: []string{"gpu1"}},
			wantCode: CodeNoMachineFits, errHas: "excluded"},
		{name: "no fit names closest and shortfall",
			cands: []Candidate{small, live("tiny", 1, 1, 0, 0)}, req: PlaceRequest{MinRAM: 8 * gib},
			wantCode: CodeNoMachineFits, errHas: "closest is small, which lacks: 4 GiB more free RAM"},
		{name: "explicit machine", cands: []Candidate{gpu, small}, req: PlaceRequest{Prefer: "small"}, want: "small",
			reason: "placed on small: requested explicitly"},
		{name: "explicit ignores score and filters", cands: []Candidate{gpu, small}, req: PlaceRequest{Prefer: "small", MinRAM: 99 * gib}, want: "small"},
		{name: "explicit dead", cands: []Candidate{dead, gpu}, req: PlaceRequest{Prefer: "dead"},
			wantCode: CodeMachineUnreachable, errHas: "live machines: gpu1"},
		{name: "explicit unknown", cands: []Candidate{gpu, small, dead}, req: PlaceRequest{Prefer: "nope"},
			wantCode: CodeMachineUnknown, errHas: "live machines: gpu1, small"},
		{name: "explicit unknown nobody alive", cands: []Candidate{dead}, req: PlaceRequest{Prefer: "nope"},
			wantCode: CodeMachineUnknown, errHas: "live machines: none"},
		{name: "explicit without claude", cands: []Candidate{noClaude}, req: PlaceRequest{Prefer: "bare"},
			wantCode: CodeNoMachineFits, errHas: "no claude"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Now = t0
			got, reason, err := Place(tc.cands, tc.req)
			if tc.wantCode != "" {
				if err == nil {
					t.Fatalf("want error %s, got machine %s", tc.wantCode, got.Machine)
				}
				if code(err) != tc.wantCode {
					t.Fatalf("code = %q (%v), want %s", code(err), err, tc.wantCode)
				}
				if !strings.Contains(err.Error(), tc.errHas) {
					t.Fatalf("error %q lacks %q", err, tc.errHas)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Machine != tc.want {
				t.Fatalf("placed on %s, want %s (%s)", got.Machine, tc.want, reason)
			}
			if tc.reason != "" && !strings.HasPrefix(string(reason), tc.reason) {
				t.Fatalf("reason %q, want prefix %q", reason, tc.reason)
			}
			if !strings.Contains(string(reason), got.Machine) {
				t.Fatalf("reason %q does not name the machine", reason)
			}
		})
	}
}

func withRTT(c Candidate, d time.Duration) Candidate { c.RTT = d; return c }

func TestPlaceStaleBoundary(t *testing.T) {
	c := live("a", 8, 10, 0, 0)
	c.InventoryAt = t0.Add(-StaleAfter)
	if _, _, err := Place([]Candidate{c}, PlaceRequest{Now: t0}); err != nil {
		t.Fatalf("exactly %s old should still be usable: %v", StaleAfter, err)
	}
	c.InventoryAt = t0.Add(-StaleAfter - time.Millisecond)
	if _, _, err := Place([]Candidate{c}, PlaceRequest{Now: t0}); err == nil {
		t.Fatal("older than the limit should be stale")
	}
}

func TestPlaceWeights(t *testing.T) {
	ramRich := live("ram", 64, 10, 5, 5)
	idle := live("idle", 8, 10, 0, 0)
	got, _, err := Place([]Candidate{ramRich, idle}, PlaceRequest{Now: t0, Weights: Weights{RAM: 1}})
	if err != nil || got.Machine != "ram" {
		t.Fatalf("RAM-only weights: %v %v", got.Machine, err)
	}
	got, _, err = Place([]Candidate{ramRich, idle}, PlaceRequest{Now: t0, Weights: Weights{Load: 1, Sessions: 1}})
	if err != nil || got.Machine != "idle" {
		t.Fatalf("load-only weights: %v %v", got.Machine, err)
	}
}

func TestPlaceIsPure(t *testing.T) {
	cands := []Candidate{live("b", 8, 10, 1, 1), live("a", 64, 10, 0, 0)}
	Place(cands, PlaceRequest{Now: t0})
	if cands[0].Machine != "b" || cands[1].Machine != "a" {
		t.Fatalf("Place reordered its input: %v", cands)
	}
}

// A session of another coding agent goes only where that agent is; Claude Code is not needed there.
func TestPlaceOtherAgents(t *testing.T) {
	bare := live("bare", 4, 50, 1, 5)
	bare.HasClaude, bare.Agents = false, []string{"codex"}
	big := live("big", 64, 500, 0, 0)
	got, _, err := Place([]Candidate{big, bare}, PlaceRequest{Now: t0, With: "codex"})
	if err != nil || got.Machine != "bare" {
		t.Errorf("%v %v", got.Machine, err)
	}
	for _, prefer := range []string{"", "big"} {
		if _, _, err := Place([]Candidate{big}, PlaceRequest{Now: t0, With: "codex", Prefer: prefer}); code(err) != CodeNoMachineFits || !strings.Contains(err.Error(), "codex") {
			t.Errorf("%q: %v", prefer, err)
		}
	}
	big.AnyAgent = true // it may have been installed since: the machine itself will say
	if got, _, err := Place([]Candidate{big}, PlaceRequest{Now: t0, With: "codex", Prefer: "big"}); err != nil || got.Machine != "big" {
		t.Errorf("%v %v", got.Machine, err)
	}
	if _, _, err := Place([]Candidate{big}, PlaceRequest{Now: t0, With: "codex"}); code(err) != CodeNoMachineFits {
		t.Errorf("auto took a machine without it: %v", err)
	}
	if _, _, err := Place([]Candidate{bare}, PlaceRequest{Now: t0}); code(err) != CodeNoMachineFits {
		t.Errorf("Claude Code placed where it is not installed: %v", err)
	}
}
