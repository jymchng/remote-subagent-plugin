package entity

import (
	"testing"
	"time"
)

func TestSpans(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0": 0, "0s": 0, "90s": 90 * time.Second, "1h30m": 90 * time.Minute, "7d": 168 * time.Hour, "2w": 336 * time.Hour,
		"1w2d3h": 219 * time.Hour, " 5m ": 5 * time.Minute,
	} {
		if got, err := ParseSpan(in); err != nil || got != want {
			t.Errorf("ParseSpan(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "30", "-5m", "d", "1.5d", "1d2w", "7days", "99999999d", "1d-2h", "65000w2500000h", "x"} {
		if got, err := ParseSpan(in); err == nil {
			t.Errorf("ParseSpan(%q) = %v, want an error", in, got)
		}
	}
	for d, want := range map[time.Duration]string{
		2 * time.Hour: "2h", 90 * time.Minute: "1h30m", 168 * time.Hour: "7d", 61*time.Second + 400*time.Millisecond: "1m1s", 200 * time.Millisecond: "200ms",
	} {
		if got := Span(d); got != want {
			t.Errorf("Span(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestPolicyValues(t *testing.T) {
	var p Policy
	if err := SetSpan(&p.Timeout, "2h"); err != nil || p.Timeout != 2*time.Hour {
		t.Fatal(p, err)
	}
	if err := SetSpan(&p.IdleStop, "0"); err != nil || p.IdleStop != None {
		t.Fatal("0 is an explicit none", p, err)
	}
	if err := SetTurns(&p.MaxTurns, "0"); err != nil || p.MaxTurns != None {
		t.Fatal(p, err)
	}
	if err := SetTurns(&p.MaxTurns, "3"); err != nil || p.MaxTurns != 3 {
		t.Fatal(p, err)
	}
	if SetSpan(&p.Timeout, "10ms") == nil || SetSpan(&p.Timeout, "x") == nil || SetTurns(&p.MaxTurns, "-1") == nil || SetTurns(&p.MaxTurns, "many") == nil {
		t.Fatal("a bad value was taken")
	}
	if p.Timeout != 2*time.Hour || p.MaxTurns != 3 {
		t.Fatal("a bad value changed the policy", p)
	}
}
