// Package entity defines what the mesh can address: a Claude session (or machine) with a
// stable ID, an optional alias and a status. PRD-03.
package entity

import (
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"strings"
)

type Role string

const (
	RoleFG  Role = "fg"  // interactive session
	RoleBG  Role = "bg"  // `claude --bg` session
	RoleExt Role = "ext" // non-RSAP sender registered so it can be replied to (PRD-08 P08-R2)
)

type Status string

const (
	StatusStarting    Status = "starting"
	StatusIdle        Status = "idle"
	StatusBusy        Status = "busy"
	StatusStopped     Status = "stopped"
	StatusUnreachable Status = "unreachable"
	StatusOrphaned    Status = "orphaned"
)

// Label is the display prefix RSAP puts on sessions it spawns (PRD-11 P11-R1).
type Label string

const (
	LabelNone   Label = ""
	LabelLocal  Label = "LOCAL"
	LabelRemote Label = "REMOTE"
)

// Entity is one registry record. Machines write only their own entities (PRD-07 P07-R1).
type Entity struct {
	ID          ID     // "<machine>/<short>"
	Machine     string // owner machine name
	Alias       string // mesh-unique, may be empty
	Role        Role
	Label       Label
	Parent      ID     // spawning entity, may be empty
	SessionID   string // full Claude session UUID; see OtherSession
	PID         int
	Socket      string // the session's own messaging socket on its machine
	Cwd         string
	Name        string // Claude display name
	Status      Status
	Incarnation uint64
	UpdatedAt   int64 // unix millis
	AliasAt     int64 // hybrid-clock stamp when its owner claimed Alias; decides alias races (PRD-07 P07-R4)
	Ver         int64 // hybrid-clock stamp of the owner's last write; tombstones compare against it (P07-R5, R7)

	// The spawn tree (PRD-29). Set only on sessions of a nested tree, so that the frames of a mesh that does not nest
	// stay byte for byte what older versions sign and verify. Read them through TreeRoot and TreeDepth.
	Root    ID  `json:",omitempty"` // the session at the top
	Depth   int `json:",omitempty"` // steps below Root
	Grant   int `json:",omitempty"` // how many further levels this session may start
	Started int `json:",omitempty"` // how many sessions this one has started, ended ones included
}

// Tree is a session's place in its spawn tree.
type Tree struct {
	Root  ID // "" for a session nobody but the operator started: it becomes the root itself
	Depth int
	Grant int
}

// Spawned reports whether RSAP started this session.
func (e Entity) Spawned() bool { return e.Label != LabelNone }

// OtherSession is the SessionID of a session of another coding agent than Claude Code: "codex:<the agent's own ID>". It
// is not a field of its own for the reason given at movedPrefix.
func OtherSession(agent, own string) string { return agent + ":" + own }

// With is the coding agent that runs the session, "" for Claude Code (PRD-37).
func (e Entity) With() string {
	a, _, ok := strings.Cut(e.SessionID, ":")
	if !ok {
		return ""
	}
	return a
}

// movedPrefix starts the Name of what stays behind when a session moves to another machine: a stopped entity whose only
// use is to lead messages for the old address to the new one. It is in Name, and not in a field of its own, because
// older versions check the signature of a registry frame over the fields they know.
const movedPrefix = "[MOVED] "

// MovedTo is the session's new ID when it has moved away, else "".
func (e Entity) MovedTo() ID {
	if to, ok := strings.CutPrefix(e.Name, movedPrefix); ok && e.Label == LabelNone && e.SessionID == "" {
		if _, _, ok := ID(to).Split(); ok {
			return ID(to)
		}
	}
	return ""
}

// Moved is what stays of e when it has become to.
func (e Entity) Moved(to ID) Entity {
	return Entity{ID: e.ID, Machine: e.Machine, Role: RoleBG, Status: StatusStopped, Name: movedPrefix + string(to)}
}

// TreeRoot is the session at the top of e's tree: e itself when RSAP did not start it.
func (e Entity) TreeRoot() ID {
	switch {
	case !e.Spawned():
		return e.ID
	case e.Root != "":
		return e.Root
	case e.Parent != "":
		return e.Parent
	}
	return e.ID
}

// TreeDepth is 0 for a session RSAP did not start.
func (e Entity) TreeDepth() int {
	if !e.Spawned() {
		return 0
	}
	return max(e.Depth, 1)
}

// ID is "<machine>/<short>" (PRD-03 P03-R1).
type ID string

var (
	machineRe = lazyre.New(`^[a-z0-9][a-z0-9-]{0,31}$`)
	shortRe   = lazyre.New(`^[0-9a-f]{8}$`)
	aliasRe   = lazyre.New(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

// Reserved names cannot be aliases (PRD-03 P03-R4a).
var reserved = map[string]bool{"rsap": true, "all": true}

var (
	ErrBadMachine = errors.New("entity: invalid machine name")
	ErrBadShort   = errors.New("entity: short id must be 8 lowercase hex characters")
	ErrBadAlias   = errors.New("entity: invalid alias")
)

func ValidMachine(s string) bool { return machineRe.MatchString(s) }

func ValidAlias(s string) error {
	if !aliasRe.MatchString(s) || reserved[s] || strings.HasPrefix(s, "machine") && strings.Contains(s, ":") {
		return fmt.Errorf("%w: %q", ErrBadAlias, s)
	}
	return nil
}

func MakeID(machine, short string) (ID, error) {
	if !machineRe.MatchString(machine) {
		return "", fmt.Errorf("%w: %q", ErrBadMachine, machine)
	}
	if !shortRe.MatchString(short) {
		return "", fmt.Errorf("%w: %q", ErrBadShort, short)
	}
	return ID(machine + "/" + short), nil
}

func (id ID) Split() (machine, short string, ok bool) {
	m, s, found := strings.Cut(string(id), "/")
	if !found || !machineRe.MatchString(m) || !shortRe.MatchString(s) {
		return "", "", false
	}
	return m, s, true
}

// FileSafe is the ID with "/" replaced by "-", for socket file names (PRD-03 P03-R3).
func (id ID) FileSafe() string { return strings.ReplaceAll(string(id), "/", "-") }

// StripLabel removes a leading "[LOCAL] " or "[REMOTE] " so user input cannot forge the
// prefix RSAP adds itself (PRD-03 notes).
func StripLabel(s string) string {
	s = strings.TrimSpace(s)
	for {
		l := strings.ToUpper(s)
		switch {
		case strings.HasPrefix(l, "[LOCAL]"):
			s = strings.TrimSpace(s[len("[LOCAL]"):])
		case strings.HasPrefix(l, "[REMOTE]"):
			s = strings.TrimSpace(s[len("[REMOTE]"):])
		default:
			return s
		}
	}
}

// DisplayName is the name passed to `claude --bg --name`.
func DisplayName(l Label, alias string) string {
	if l == LabelNone {
		return alias
	}
	return "[" + string(l) + "] " + alias
}
