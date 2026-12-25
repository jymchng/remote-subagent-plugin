// Package inventory samples this machine's CPU, RAM, disk and session load (PRD-15,
// local sampling only; gossip is a later wave).
//
// Sources: /proc and cgroup v2 files on Linux, read from configurable roots so tests use
// fixtures. Disk comes from statfs. No external binary is executed and `claude agents` is
// never called.
package inventory

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SessionCounts is the number of live sessions by status, supplied by a callback.
type SessionCounts struct {
	Busy  int `json:"busy"`
	Idle  int `json:"idle"`
	Other int `json:"other"` // starting, unreachable, ...
}

func (c SessionCounts) Total() int { return c.Busy + c.Idle + c.Other }

// Agent is an installed coding agent.
type Agent struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// AgentNames lists the other coding agents of the machine.
func (r Record) AgentNames() (out []string) {
	for _, a := range r.Agents {
		out = append(out, a.Name)
	}
	return out
}

// Record is one immutable sample. Treat it as read-only once published.
//
// Fields that could not be measured on this platform are named in Unsupported (Darwin
// stub) and hold their zero value (CPUUtilPct holds -1).
type Record struct {
	Name      string `json:"name"`
	State     string `json:"state"`      // "up" (default), "stale", "down": set by the mesh
	SampledAt int64  `json:"sampled_at"` // unix millis

	CPUs       int     `json:"cpus"`                // logical CPUs visible to the machine
	CPULimit   float64 `json:"cpu_limit,omitempty"` // cgroup cpu.max quota in CPUs, 0 = none
	CPUUtilPct float64 `json:"cpu_util_pct"`        // -1 until two samples exist
	Load1      float64 `json:"load1"`
	Load5      float64 `json:"load5"`
	Load15     float64 `json:"load15"`

	RAMTotal uint64 `json:"ram_total_bytes"` // min(host, cgroup memory.max)
	RAMAvail uint64 `json:"ram_avail_bytes"`
	MemLimit uint64 `json:"mem_limit_bytes,omitempty"` // cgroup limit in force, 0 = none
	SwapUsed uint64 `json:"swap_used_bytes"`

	WorkDir   string `json:"work_dir"`
	DiskTotal uint64 `json:"disk_total_bytes"`
	DiskFree  uint64 `json:"disk_free_bytes"`

	Sessions        SessionCounts `json:"sessions"`
	ClaudeInstalled bool          `json:"claude_installed"`
	ClaudeVersion   string        `json:"claude_version,omitempty"`
	Agents          []Agent       `json:"agents,omitempty"` // other coding agents that RSAP can run here (PRD-37)
	// AnyAgent: this RSAP starts sessions of other agents. One that Agents lacks may have been installed since, or not been
	// looked for yet; older versions would start Claude Code instead.
	AnyAgent bool `json:"any_agent,omitempty"`

	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	UptimeSec int64    `json:"uptime_sec"`
	Tags      []string `json:"tags,omitempty"`
	Room      *int     `json:"room,omitempty"`    // sessions that may still start here (session.max_running); nil: no limit
	NoAuto    bool     `json:"no_auto,omitempty"` // `--machine auto` does not choose it (PRD-35 P35-R5)

	RTTUs       int64    `json:"rtt_us,omitempty"` // set by the mesh (SWIM); 0 = unknown
	Unsupported []string `json:"unsupported,omitempty"`
}

// EffectiveCPUs is the CPU count a workload can actually use.
func (r Record) EffectiveCPUs() float64 {
	if r.CPULimit > 0 && r.CPULimit < float64(r.CPUs) {
		return r.CPULimit
	}
	return float64(r.CPUs)
}

// WithRTT returns a copy carrying a measured round-trip time (0 clears it).
func (r Record) WithRTT(us int64) Record { r.RTTUs = us; return r }

func (r Record) unsupported(field string) bool {
	for _, f := range r.Unsupported {
		if f == field {
			return true
		}
	}
	return false
}

// JSON is the detailed form (served on demand, `rsap machines --json`).
func (r Record) JSON() ([]byte, error) { return json.Marshal(r) }

// MaxLineLen is the default budget for Line. PRD-15 P15-R9 says "<= 60 chars" but its own
// example line is 68 characters, so the two cannot both hold. Line() keeps the example
// format exactly and budgets 68; LineN(60) degrades gracefully (drops tags, then rtt, then
// shortens the name) for callers that need the stricter limit.
const MaxLineLen = 68

// Line is the compact one-line form for model context (P15-R9), for example
//
//	gpu1  up  ram 31/64G  disk 410G  load 0.4  sess 3  rtt 2ms  tags gpu
//
// rtt is omitted when unknown. It never exceeds MaxLineLen. See LineN.
func (r Record) Line() string { return r.LineN(MaxLineLen) }

// LineN is Line with an explicit length budget. Over budget, tags are shortened ("a,+2"),
// then dropped, then rtt is dropped, and only as a last resort is the name cut (with a
// trailing "~").
func (r Record) LineN(max int) string {
	state := r.State
	if state == "" {
		state = "up"
	}
	mid := []string{state, r.ramField(), r.diskField(), r.loadField(), fmt.Sprintf("sess %d", r.Sessions.Total())}
	rtt := ""
	if r.RTTUs > 0 {
		if ms := (r.RTTUs + 500) / 1000; ms > 0 {
			rtt = fmt.Sprintf("rtt %dms", ms)
		} else {
			rtt = "rtt <1ms"
		}
	}
	build := func(name, rtt, tags string) string {
		parts := append([]string{name}, mid...)
		if rtt != "" {
			parts = append(parts, rtt)
		}
		if tags != "" {
			parts = append(parts, tags)
		}
		return strings.Join(parts, "  ")
	}
	name := r.Name
	if name == "" {
		name = "?"
	}
	for n := len(r.Tags); n > 0; n-- { // tags: all, then fewer with "+N"
		t := strings.Join(r.Tags[:n], ",")
		if n < len(r.Tags) {
			t += fmt.Sprintf(",+%d", len(r.Tags)-n)
		}
		if s := build(name, rtt, "tags "+t); len(s) <= max {
			return s
		}
	}
	if s := build(name, rtt, ""); len(s) <= max {
		return s
	}
	if s := build(name, "", ""); len(s) <= max {
		return s
	}
	room := max - len(build("", "", ""))
	if room < 2 {
		room = 2
	}
	if len(name) > room {
		name = name[:room-1] + "~"
	}
	return build(name, "", "")
}

const gib = 1 << 30

func (r Record) ramField() string {
	if r.unsupported("ram") {
		return "ram ?"
	}
	used := uint64(0)
	if r.RAMTotal > r.RAMAvail {
		used = r.RAMTotal - r.RAMAvail
	}
	if r.RAMTotal >= 8*gib {
		return fmt.Sprintf("ram %.0f/%.0fG", float64(used)/gib, float64(r.RAMTotal)/gib)
	}
	return fmt.Sprintf("ram %s/%sG", trim1(float64(used)/gib), trim1(float64(r.RAMTotal)/gib))
}

func (r Record) diskField() string {
	if r.unsupported("disk") {
		return "disk ?"
	}
	f := float64(r.DiskFree)
	switch {
	case r.DiskFree >= 1000*gib:
		return "disk " + trim1(f/(1<<40)) + "T"
	case r.DiskFree >= 10*gib:
		return fmt.Sprintf("disk %.0fG", f/gib)
	case r.DiskFree >= gib:
		return "disk " + trim1(f/gib) + "G"
	default:
		return fmt.Sprintf("disk %.0fM", f/(1<<20))
	}
}

func (r Record) loadField() string {
	if r.unsupported("load") {
		return "load ?"
	}
	return fmt.Sprintf("load %.1f", r.Load1)
}

// trim1 formats with one decimal and drops a trailing ".0".
func trim1(f float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", f), ".0")
}
