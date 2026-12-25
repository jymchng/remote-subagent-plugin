package spawn

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Moving a session between machines (PRD-25): what the spawner of the old and of the new machine do. A session is its
// transcript; `claude --bg --resume <uuid>` picks it up wherever that file is, with the same ID, as long as no job of
// that ID is known there. If one is, Claude Code starts a copy, so `claude rm` goes first.

// CodeMoved: the session is on another machine now.
const CodeMoved Code = "session_moved"

// CodeStale: an earlier stay of the session on this machine is in the way.
const CodeStale Code = "stale_session"

// lockSession keeps wakes and moves of one session apart.
func (s *Spawner) lockSession(ctx context.Context, id entity.ID) (unlock func(), err error) {
	s.wkMu.Lock()
	if s.busy == nil {
		s.busy = map[entity.ID]chan struct{}{}
	}
	ch := s.busy[id]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.busy[id] = ch
	}
	s.wkMu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Hold makes messages that would start the session again wait until release is called.
func (s *Spawner) Hold(ctx context.Context, id entity.ID) (release func(), err error) {
	return s.lockSession(ctx, id)
}

// Halt stops the session's process and nothing else: unlike Stop, nobody is told. New messages go to Wake from the
// first moment on, which Hold keeps waiting.
func (s *Spawner) Halt(ctx context.Context, id entity.ID) error {
	e, short, err := s.lookup(id)
	if err != nil {
		return err
	}
	if s.currentPID(e) != 0 {
		_ = s.reg.Update(id, func(x *entity.Entity) { x.Status, x.Socket = entity.StatusStopped, "" })
		if err := s.stopAndWait(ctx, e, short); err != nil {
			return err
		}
	}
	s.cancelTrack(id)
	_ = s.reg.Update(id, func(x *entity.Entity) { x.Status, x.Socket, x.PID = entity.StatusStopped, "", 0 })
	return nil
}

// Forget removes the session from Claude Code's list of background sessions. Its transcript stays. Claude Code keeps a
// session whose worktree has changes that are not committed, and nobody but the user may give those up: then left is
// that worktree.
func (s *Spawner) Forget(ctx context.Context, id entity.ID) (left string) {
	_, short, ok := id.Split()
	if !ok {
		return ""
	}
	_, _ = s.run(ctx, "", "rm", short)
	s.agents.invalidate()
	if _, err := os.Stat(filepath.Join(s.cfg.ClaudeHome, "jobs", short, "state.json")); err == nil {
		return firstNonEmpty(s.job(id).Worktree, "an unknown directory")
	}
	return ""
}

// job is the part of ~/.claude/jobs/<id>/state.json this package uses.
type job struct {
	Flags    []string `json:"respawnFlags"`
	Worktree string   `json:"worktreePath"`
}

func (s *Spawner) job(id entity.ID) (j job) {
	_, short, _ := id.Split()
	if b, err := os.ReadFile(filepath.Join(s.cfg.ClaudeHome, "jobs", short, "state.json")); err == nil {
		_ = json.Unmarshal(b, &j)
	}
	return j
}

// Dir is where the session works now: Claude Code has background sessions make a Git worktree before their first edit in
// a repository, and go on there.
func (s *Spawner) Dir(e entity.Entity) string {
	if w := s.job(e.ID).Worktree; w != "" {
		if st, err := os.Stat(w); err == nil && st.IsDir() {
			return w
		}
	}
	return e.Cwd
}

// StaleErr: the session cannot come back because of what it left behind.
func StaleErr(id entity.ID, left string) error {
	_, short, _ := id.Split()
	m, _, _ := id.Split()
	return newErr(CodeStale, "%s has been on %s before, and left changes there that are not committed, in %s: commit or remove them, run `claude rm %s` on %s, and try again", id, m, left, short, m)
}

// Options are what a session was started with, as far as Claude Code recorded it.
type Options struct{ Mode, Model, Agent string }

// OptionsOf reads them from the job's own record, and from the transcript where that has none.
func (s *Spawner) OptionsOf(e entity.Entity) (o Options) {
	st := s.snapshotTranscript(e.SessionID)
	o.Model, o.Agent = st.model, st.agent
	flags := s.job(e.ID).Flags
	for i := 0; i+1 < len(flags); i++ {
		switch flags[i] {
		case "--permission-mode":
			o.Mode = flags[i+1]
		case "--model":
			o.Model = flags[i+1]
		case "--agent":
			o.Agent = flags[i+1]
		}
	}
	if o.Mode == "" {
		o.Mode = "auto"
	}
	return o
}

// Transcript is the file of a session, "" when there is none.
func (s *Spawner) Transcript(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(s.cfg.ClaudeHome, "projects", "*", sessionID+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

var slugRe = lazyre.New(`[^A-Za-z0-9]`)

// TranscriptDir is where the transcript of a session in cwd belongs: beside an older copy of it, if there is one.
func (s *Spawner) TranscriptDir(sessionID, cwd string) string {
	if p := s.Transcript(sessionID); p != "" {
		return filepath.Dir(p)
	}
	return filepath.Join(s.cfg.ClaudeHome, "projects", slugRe.ReplaceAllString(cwd, "-"))
}

// Turns is the number of finished turns, and whether another one has begun.
func (s *Spawner) Turns(sessionID string) (n int, open bool) {
	tl := s.newTailer(sessionID)
	return tl.poll().turns, tl.open
}

// CanStart says whether a session could be started here now.
func (s *Spawner) CanStart(ctx context.Context) error {
	if err := s.checkClaude(ctx); err != nil {
		return err
	}
	if err := s.cfg.Guard(); err != nil {
		if CodeOf(err) == "" {
			err = wrapErr(CodeResourceExhausted, err, "%v", err)
		}
		return err
	}
	return nil
}

// ID is the entity ID that a Claude session has on this machine.
func (s *Spawner) ID(sessionID string) (entity.ID, error) {
	if !sessionRe.MatchString(sessionID) {
		return "", newErr(CodeBadRequest, "%q is not a session ID", sessionID)
	}
	return entity.MakeID(s.cfg.Machine, sessionID[:8])
}

var sessionRe = lazyre.New(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Adopt resumes a session whose transcript has been put in place. e names it: SessionID, Label, Cwd, Parent and its
// place in the spawn tree. alias is only for its display name; the caller claims it once the old machine has let go.
func (s *Spawner) Adopt(ctx context.Context, e entity.Entity, alias string, o Options, prompt string) (entity.Entity, error) {
	id, err := s.ID(e.SessionID)
	if err != nil {
		return e, err
	}
	req, err := s.normalize(Request{Label: e.Label, Alias: firstNonEmpty(alias, e.SessionID[:8]), Prompt: prompt, Mode: o.Mode, Model: o.Model, Agent: o.Agent, Cwd: e.Cwd, Tree: entity.Tree{Grant: e.Grant}})
	if err != nil {
		return e, err
	}
	unlock, err := s.lockSession(ctx, id)
	if err != nil {
		return e, err
	}
	defer unlock()
	if sf, ok := s.findBySession(e.SessionID); ok && pidAlive(sf.PID) {
		return e, newErr(CodeResumeFailed, "session %s is running on %s already", e.SessionID, s.cfg.Machine)
	}
	if err := s.CanStart(ctx); err != nil {
		return e, err
	}
	if err := s.slots.acquire(ctx); err != nil {
		return e, err
	}
	defer s.slots.release()
	room, err := s.room(ctx, id)
	if err != nil {
		return e, err
	}
	defer room.Done()
	ctx, cancel := context.WithTimeout(ctx, s.cfg.SpawnTimeout+30*time.Second)
	defer cancel()
	if left := s.Forget(ctx, id); left != "" { // a job from an earlier stay here would make this a copy
		return e, StaleErr(id, left)
	}
	before, _ := s.Turns(e.SessionID)

	args := s.spawnArgs(req) // --bg first, the prompt last
	args = append([]string{"--bg", "--resume", e.SessionID}, args[1:]...)
	out, runErr := s.run(ctx, req.Cwd, args...)
	at := time.Now()
	s.agents.invalidate()
	short := parseBackgrounded(out)
	copied := short != "" && short != e.SessionID[:8]
	if m := copyRe.FindStringSubmatch(out); m != nil {
		short, copied = m[1], true
	}
	if runErr != nil || short == "" || copied {
		if short != "" {
			for _, verb := range []string{"stop", "rm"} {
				_, _ = s.run(context.WithoutCancel(ctx), "", verb, short)
			}
		}
		switch {
		case copied:
			return e, newErr(CodeResumeFailed, "claude started a copy of %s instead of resuming it (copy %s removed)", e.SessionID, short)
		case CodeOf(runErr) != "":
			return e, runErr
		}
		return e, newErr(CodeResumeFailed, "claude --bg --resume: %s", firstLine(out))
	}
	ref, err := s.resolve(ctx, short, at)
	if err != nil {
		s.bestEffortStop(short)
		return e, err
	}
	e.ID, e.Machine, e.Role, e.Alias, e.AliasAt = id, s.cfg.Machine, entity.RoleBG, "", 0
	e.Name, e.Cwd, e.PID, e.Socket, e.Status = entity.DisplayName(req.Label, req.Alias), req.Cwd, ref.PID, ref.Socket, entity.StatusBusy
	if err := s.reg.Put(e); err != nil {
		s.bestEffortStop(short)
		return e, wrapErr(CodeResumeFailed, err, "%v", err)
	}
	s.track(id, e.SessionID, before+1)
	return e, nil
}

func firstNonEmpty(ss ...string) string {
	for _, x := range ss {
		if x != "" {
			return x
		}
	}
	return ""
}
