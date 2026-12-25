// Package audit writes RSAP's audit trail (PRD-22 P22-R3): one JSON line for every spawn, stop,
// revoke, join and alias change, naming the actor machine and entity and never the payload.
//
// The trail lives in <RSAP_HOME>/audit.log, mode 0600. Once a day it is rotated to
// audit-YYYYMMDD.log (the day of its last record, UTC) and archives older than MaxAge (90 days)
// are deleted. Several processes append to the same file (the daemon, and `rsap mesh revoke` or
// `rsap mesh token` on the founder), so every record is one O_APPEND write of one line, and the
// file is opened for each record: a rename by one process never leaves another writing into an
// archive for long.
//
// What a record may hold: operation, result, machine and entity names, aliases, permission mode,
// model and agent names, certificate serials, counts. What it never holds: prompts, message lines,
// token secrets, keys. Detail strings are cut to MaxDetail bytes and lose their control characters.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FileName is the active audit file inside RSAP_HOME.
const FileName = "audit.log"

// MaxAge is how long rotated audit files are kept (P22-R3).
const MaxAge = 90 * 24 * time.Hour

// MaxDetail caps Event.Detail so an error string cannot carry a payload into the trail.
const MaxDetail = 200

// Operations. The set is closed so a reader can filter on it.
const (
	OpSpawn         = "spawn"          // a session was started (or refused) on this machine
	OpStop          = "stop"           // a session was stopped on this machine
	OpMeshInit      = "mesh_init"      // this machine founded a mesh
	OpToken         = "token"          // the founder minted a join token (never the secret)
	OpJoin          = "join"           // a machine joined (on the founder: signed; on the joiner: joined)
	OpRenew         = "renew"          // the founder renewed a machine's certificate
	OpRevoke        = "revoke"         // a machine was revoked
	OpUnrevoke      = "unrevoke"       // a machine's name block was lifted
	OpReplace       = "replace"        // unrevoke for `rsap mesh token --replace`
	OpRevocations   = "revocations"    // a newer signed revocation list was stored on this machine
	OpAliasGrant    = "alias_grant"    // this machine answered another's alias reservation
	OpAliasCancel   = "alias_cancel"   // a reservation this machine granted was cancelled
	OpAliasRename   = "alias_rename"   // a session's alias was changed to settle a clash
	OpAliasSet      = "alias_set"      // an operator set or removed a session's alias (`rsap alias`)
	OpGuestStart    = "guest_start"    // a guest was started (or not) on an SSH host (PRD-35); Target is the host's name
	OpGuestAttach   = "guest_attach"   // a running guest was attached to
	OpGuestTakeover = "guest_takeover" // a guest of another member was taken over
	OpGuestPromote  = "guest_promote"  // a guest became a member
	OpGuestPurge    = "guest_purge"    // a guest was deleted from its host
	OpHandoff       = "handoff"        // a repository was sent for a session (or received); Bytes, and Files left out in Detail
	OpFetch         = "fetch"          // a session's work was brought back, or handed out
	OpCopy          = "copy"           // files were copied from or to a session's directory
	OpMove          = "move"           // a session was moved to another machine
	OpPolicy        = "policy"         // what ends a session by itself was changed (`rsap policy set`)
	OpInspect       = "inspect"        // a session's transcript was read (`rsap peek`, `rsap log`), or one was attached to
	OpGC            = "gc"             // what a stopped session left was removed, or kept (`rsap gc`)
	OpSpoolPurge    = "spool_purge"    // an operator dropped queued messages (`rsap spool purge`)
)

// Results.
const (
	ResultOK      = "ok"
	ResultRefused = "refused"
	ResultError   = "error"
)

// Event is one audit record. Time and Machine are filled in by Record when empty.
type Event struct {
	Time         time.Time `json:"ts"`
	Op           string    `json:"op"`
	Result       string    `json:"result"`
	Machine      string    `json:"machine,omitempty"`       // the machine that wrote the record
	ActorMachine string    `json:"actor_machine,omitempty"` // who asked: the machine
	ActorEntity  string    `json:"actor_entity,omitempty"`  // who asked: the entity (session), if known
	Target       string    `json:"target,omitempty"`        // the entity ID or machine name acted on
	Alias        string    `json:"alias,omitempty"`
	OldAlias     string    `json:"old_alias,omitempty"`
	Mode         string    `json:"mode,omitempty"` // permission mode of a spawn
	Model        string    `json:"model,omitempty"`
	Agent        string    `json:"agent,omitempty"`
	With         string    `json:"with,omitempty"`      // the coding agent, when it is not Claude Code
	Transport    string    `json:"transport,omitempty"` // "ssh": a spawn on an SSH guest
	Root         string    `json:"root,omitempty"`      // spawn: the session at the top of a nested tree (PRD-29)
	Depth        int       `json:"depth,omitempty"`     // spawn: steps below it
	Serials      []string  `json:"serials,omitempty"`   // certificate serials (revoke, join, renew)
	Count        int       `json:"count,omitempty"`     // token uses, list sizes
	Version      int64     `json:"version,omitempty"`   // revocation list version
	Code         string    `json:"code,omitempty"`      // stable error code of a refusal
	Bytes        int64     `json:"bytes,omitempty"`     // of files sent or received
	Detail       string    `json:"detail,omitempty"`    // short reason, never payload
}

// Log appends Events to one audit file. Use For to share one Log per directory in a process.
// A nil *Log discards everything, so callers need no nil checks.
type Log struct {
	path    string
	machine string
	now     func() time.Time
	maxAge  time.Duration

	mu        sync.Mutex
	lastPrune time.Time
}

var (
	shared   sync.Map // dir -> *Log
	errEmpty = errors.New("audit: empty operation")
)

// For returns the process-wide Log for <dir>/audit.log. dir "" returns nil (a Log that discards).
func For(dir string) *Log {
	if dir == "" {
		return nil
	}
	dir = filepath.Clean(dir)
	if l, ok := shared.Load(dir); ok {
		return l.(*Log)
	}
	l, _ := shared.LoadOrStore(dir, Open(filepath.Join(dir, FileName)))
	return l.(*Log)
}

// Open returns a Log for path. It performs no I/O.
func Open(path string) *Log {
	return &Log{path: path, now: time.Now, maxAge: MaxAge}
}

// Path is the active audit file.
func (l *Log) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// SetMachine names the machine that writes the records, for events that leave Machine empty.
func (l *Log) SetMachine(name string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.machine = name
	l.mu.Unlock()
}

// SetClock replaces the clock (tests).
func (l *Log) SetClock(now func() time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.now = now
	l.mu.Unlock()
}

// Record appends ev as one JSON line. It never fails the operation it records: callers may
// ignore the error, which is returned for tests and logs.
func (l *Log) Record(ev Event) error {
	if l == nil {
		return nil
	}
	if ev.Op == "" {
		return errEmpty
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if ev.Time.IsZero() {
		ev.Time = now
	}
	ev.Time = ev.Time.UTC()
	if ev.Machine == "" {
		ev.Machine = l.machine
	}
	if ev.Result == "" {
		ev.Result = ResultOK
	}
	ev.Detail = clean(ev.Detail, MaxDetail)
	ev.Code = clean(ev.Code, 64)
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := l.rotate(now); err != nil {
		return err
	}
	f, err := openAppend(l.path)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// clean drops control characters (a record is one line) and cuts s to max bytes on a rune boundary.
func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}

// openAppend opens path for appending, creating it 0600. It refuses a symlink or a non-regular
// file, and tightens a file that group or others can read (the trail names every machine).
func openAppend(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|oNoFollow, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("audit: %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return nil, err
		}
	}
	return f, nil
}

const dayLayout = "20060102"

// rotate moves the active file aside when its last write was on an earlier UTC day than now, and
// prunes archives at most once an hour. Called with l.mu held.
func (l *Log) rotate(now time.Time) error {
	if st, err := os.Lstat(l.path); err == nil && st.Mode().IsRegular() {
		day := st.ModTime().UTC().Format(dayLayout)
		if day < now.UTC().Format(dayLayout) {
			if err := os.Rename(l.path, l.archiveName(day)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			l.lastPrune = time.Time{} // a new archive: prune now
		}
	}
	if now.Sub(l.lastPrune) >= time.Hour || now.Before(l.lastPrune) {
		l.lastPrune = now
		l.prune(now)
	}
	return nil
}

// archiveName is audit-<day>.log, or audit-<day>.<n>.log when another process already rotated a
// file of that day (both rename the file they saw; nothing is overwritten).
func (l *Log) archiveName(day string) string {
	dir := filepath.Dir(l.path)
	base := filepath.Join(dir, "audit-"+day+".log")
	if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
		return base
	}
	for n := 1; ; n++ {
		p := filepath.Join(dir, fmt.Sprintf("audit-%s.%d.log", day, n))
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			return p
		}
	}
}

// Prune deletes archives older than MaxAge. Record calls it once an hour; a daemon that records
// nothing for days calls it from a timer.
func (l *Log) Prune() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.lastPrune = now
	l.prune(now)
}

func (l *Log) prune(now time.Time) {
	for _, p := range l.Archives() {
		day, ok := archiveDay(filepath.Base(p))
		if !ok {
			continue
		}
		// the archive's last record is from the END of its day
		if now.Sub(day.Add(24*time.Hour)) > l.maxAge {
			_ = os.Remove(p)
		}
	}
}

// Archives lists the rotated files, oldest first.
func (l *Log) Archives() []string {
	if l == nil {
		return nil
	}
	ps, _ := filepath.Glob(filepath.Join(filepath.Dir(l.path), "audit-*.log"))
	var out []string
	for _, p := range ps {
		if _, ok := archiveDay(filepath.Base(p)); ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// archiveDay parses audit-YYYYMMDD.log and audit-YYYYMMDD.N.log.
func archiveDay(name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, "audit-")
	if !ok || !strings.HasSuffix(rest, ".log") || len(rest) < len(dayLayout)+len(".log") {
		return time.Time{}, false
	}
	t, err := time.Parse(dayLayout, rest[:len(dayLayout)])
	if err != nil {
		return time.Time{}, false
	}
	tail := strings.TrimSuffix(rest[len(dayLayout):], ".log")
	if tail != "" {
		if tail[0] != '.' || len(tail) < 2 || strings.Trim(tail[1:], "0123456789") != "" {
			return time.Time{}, false
		}
	}
	return t, true
}

// ReadAll returns the records of the active file (for `rsap doctor` and tests). Lines that do not
// parse are skipped.
func ReadAll(path string) ([]Event, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var ev Event
		if json.Unmarshal([]byte(ln), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, nil
}

// Actor is who asked for an operation: the machine (proved by the mTLS link, or this machine for
// a local request) and, when known, the entity.
type Actor struct {
	Machine string
	Entity  string
}

type actorKey struct{}

// WithActor returns ctx carrying the actor of the request, for the code that records the event
// further down (the spawner, which receives only a context from the RPC server).
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFrom returns the actor WithActor stored, if any.
func ActorFrom(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok
}
