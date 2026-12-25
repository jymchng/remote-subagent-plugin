package rpc

import (
	"cmp"
	"fmt"
	"sort"
	"strings"
	"time"
)

// StaleAfter is the age beyond which a machine's inventory is not trusted for
// automatic placement (P13-R4).
const StaleAfter = 20 * time.Second

// Candidate is one machine the caller knows about, as seen from the caller.
type Candidate struct {
	Machine     string
	Alive       bool
	HasClaude   bool
	Agents      []string // other coding agents it can run
	AnyAgent    bool     // it knows of other agents: asked for by name, it says itself whether it has the one
	FreeRAM     uint64
	FreeDisk    uint64
	Load1       float64
	Sessions    int
	Tags        []string
	RTT         time.Duration
	Stale       bool
	InventoryAt time.Time
	Room        *int // sessions that may still start there (session.max_running); nil: no limit, or not known
}

// PlaceRequest describes what the new session needs.
type PlaceRequest struct {
	MinRAM, MinDisk uint64
	Tags, Exclude   []string
	With            string // the coding agent the session needs, "" for Claude Code
	// Prefer is an explicit machine name; when set, scoring is skipped.
	Prefer string
	// Now is the clock used for staleness; zero means time.Now().
	Now time.Time
	// Weights overrides the default scoring weights; the zero value means
	// DefaultWeights.
	Weights Weights
}

// Weights are the scoring weights. They need not sum to 1.
type Weights struct {
	RAM, Disk, Load, Sessions float64
}

// DefaultWeights are the weights from P13-R5.
var DefaultWeights = Weights{RAM: 0.4, Disk: 0.2, Load: 0.3, Sessions: 0.1}

// Reason explains a placement decision in one line.
type Reason string

// Placement error codes.
const (
	CodeMachineUnknown     = "machine_unknown"
	CodeMachineUnreachable = "machine_unreachable"
	CodeNoMachineFits      = "no_machine_fits"
)

// PlaceError is returned by Place. It implements ErrorCode.
type PlaceError struct {
	Code    string
	Message string
}

func (e *PlaceError) Error() string     { return e.Code + ": " + e.Message }
func (e *PlaceError) ErrorCode() string { return e.Code }

// runs reports whether c has the coding agent that is asked for.
func (c *Candidate) runs(with string) bool {
	if with == "" {
		return c.HasClaude
	}
	return contains(c.Agents, with)
}

func agentName(with string) string { return cmp.Or(with, "claude") }

// Place picks the machine for a new session. It is a pure function.
func Place(cands []Candidate, req PlaceRequest) (Candidate, Reason, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	w := req.Weights
	if w == (Weights{}) {
		w = DefaultWeights
	}

	if req.Prefer != "" {
		return placeExplicit(cands, req.Prefer, req.With)
	}

	ok := make([]*Candidate, 0, len(cands)) // pointers: a Candidate is large, and sorting moves them about
	for i := range cands {
		if c := &cands[i]; len(lacks(c, req, now)) == 0 {
			ok = append(ok, c)
		}
	}
	if len(ok) == 0 {
		return Candidate{}, "", noFit(cands, req, now)
	}

	var maxRAM, maxDisk uint64
	var maxLoad float64
	var maxSess int
	for _, c := range ok {
		if c.FreeRAM > maxRAM {
			maxRAM = c.FreeRAM
		}
		if c.FreeDisk > maxDisk {
			maxDisk = c.FreeDisk
		}
		if c.Load1 > maxLoad {
			maxLoad = c.Load1
		}
		if c.Sessions > maxSess {
			maxSess = c.Sessions
		}
	}
	score := func(c *Candidate) float64 {
		s := 0.0
		if maxRAM > 0 {
			s += w.RAM * float64(c.FreeRAM) / float64(maxRAM)
		}
		if maxDisk > 0 {
			s += w.Disk * float64(c.FreeDisk) / float64(maxDisk)
		}
		if maxLoad > 0 {
			s += w.Load * (1 - c.Load1/maxLoad)
		} else {
			s += w.Load
		}
		if maxSess > 0 {
			s += w.Sessions * (1 - float64(c.Sessions)/float64(maxSess))
		} else {
			s += w.Sessions
		}
		return s
	}
	scores := make(map[string]float64, len(ok))
	for _, c := range ok {
		scores[c.Machine] = score(c)
	}
	sort.SliceStable(ok, func(i, j int) bool {
		si, sj := scores[ok[i].Machine], scores[ok[j].Machine]
		if d := si - sj; d > 1e-12 || d < -1e-12 {
			return si > sj
		}
		if ok[i].RTT != ok[j].RTT {
			return ok[i].RTT < ok[j].RTT
		}
		return ok[i].Machine < ok[j].Machine
	})
	best := ok[0]
	reason := fmt.Sprintf("placed on %s: %s free RAM, load %.1f", best.Machine, humanBytes(best.FreeRAM), best.Load1)
	if len(ok) > 1 {
		reason += fmt.Sprintf(" (score %.2f, best of %d)", scores[best.Machine], len(ok))
	}
	return *best, Reason(reason), nil
}

func placeExplicit(cands []Candidate, name, with string) (Candidate, Reason, error) {
	var live []string
	for _, c := range cands {
		if c.Alive {
			live = append(live, c.Machine)
		}
	}
	sort.Strings(live)
	liveList := "none"
	if len(live) > 0 {
		liveList = strings.Join(live, ", ")
	}
	for _, c := range cands {
		if c.Machine != name {
			continue
		}
		if !c.Alive {
			return Candidate{}, "", &PlaceError{CodeMachineUnreachable,
				fmt.Sprintf("machine %q is not reachable; live machines: %s", name, liveList)}
		}
		if !c.runs(with) && (with == "" || !c.AnyAgent) {
			return Candidate{}, "", &PlaceError{CodeNoMachineFits,
				fmt.Sprintf("machine %q has no %s installed%s; live machines: %s", name, agentName(with), older(with), liveList)}
		}
		return c, Reason(fmt.Sprintf("placed on %s: requested explicitly", name)), nil
	}
	return Candidate{}, "", &PlaceError{CodeMachineUnknown,
		fmt.Sprintf("unknown machine %q; live machines: %s", name, liveList)}
}

// lacks lists why c cannot take the session; empty means it fits.
func lacks(c *Candidate, req PlaceRequest, now time.Time) []string {
	var l []string
	if contains(req.Exclude, c.Machine) {
		l = append(l, "excluded")
	}
	if !c.Alive {
		l = append(l, "not alive")
	}
	if !c.runs(req.With) {
		l = append(l, "no "+agentName(req.With))
	}
	if c.Stale || (!c.InventoryAt.IsZero() && now.Sub(c.InventoryAt) > StaleAfter) {
		l = append(l, "stale inventory")
	}
	if c.Room != nil && *c.Room <= 0 {
		l = append(l, "room for one more session (session.max_running)")
	}
	if c.FreeRAM < req.MinRAM {
		l = append(l, fmt.Sprintf("%s more free RAM", humanBytes(req.MinRAM-c.FreeRAM)))
	}
	if c.FreeDisk < req.MinDisk {
		l = append(l, fmt.Sprintf("%s more free disk", humanBytes(req.MinDisk-c.FreeDisk)))
	}
	for _, t := range req.Tags {
		if !contains(c.Tags, t) {
			l = append(l, "tag "+t)
		}
	}
	return l
}

func noFit(cands []Candidate, req PlaceRequest, now time.Time) error {
	if len(cands) == 0 {
		return &PlaceError{CodeNoMachineFits, "no machines are configured"}
	}
	type scored struct {
		c Candidate
		l []string
	}
	all := make([]scored, 0, len(cands))
	for _, c := range cands {
		all = append(all, scored{c, lacks(&c, req, now)})
	}
	sort.SliceStable(all, func(i, j int) bool {
		if len(all[i].l) != len(all[j].l) {
			return len(all[i].l) < len(all[j].l)
		}
		return all[i].c.Machine < all[j].c.Machine
	})
	b := all[0]
	return &PlaceError{CodeNoMachineFits,
		fmt.Sprintf("no machine fits; closest is %s, which lacks: %s", b.c.Machine, strings.Join(b.l, ", "))}
}

func older(with string) string {
	if with == "" {
		return ""
	}
	return " that rsap can use there (it needs rsap 2.11.0 or later; `rsap doctor` there says more)"
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func humanBytes(n uint64) string {
	const gib = 1 << 30
	const mib = 1 << 20
	switch {
	case n >= gib:
		return fmt.Sprintf("%d GiB", n/gib)
	case n >= mib:
		return fmt.Sprintf("%d MiB", n/mib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
