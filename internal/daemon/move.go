package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/workspace"
)

// Moving a session to another machine (PRD-25). Its machine does the work: it sends the files while the session is
// idle, stops it, sends the transcript, and has the other machine resume it. From the stop to the answer, messages wait
// (Spawner.Hold); then they follow the session. What stays here is an entity that only names the new ID
// (entity.MovedTo). If anything fails, the session is still here, stopped, and the next message starts it again.

const codeBusy, codeMoveAmbiguous = "session_busy", "move_ambiguous"

// moveOrder asks a machine to move one of its sessions.
type moveOrder struct {
	Session entity.ID `json:"session"`
	To      string    `json:"to"`
	Cwd     string    `json:"cwd,omitempty"` // a directory there that has the files already; "" = send them
	Asker   string    `json:"asker"`         // the machine whose user or session asked
}

// adoptOrder is a session on its way.
type adoptOrder struct {
	Session string        `json:"session"` // Claude's session ID
	Old     entity.ID     `json:"old"`
	Alias   string        `json:"alias,omitempty"`
	AliasAt int64         `json:"alias_at,omitempty"`
	Label   entity.Label  `json:"label"`
	Parent  entity.ID     `json:"parent,omitempty"`
	Tree    entity.Tree   `json:"tree"`
	Started int           `json:"started,omitempty"`
	Options spawn.Options `json:"options"`
	Cwd     string        `json:"cwd,omitempty"`
	OldCwd  string        `json:"old_cwd,omitempty"`
	Log     string        `json:"log,omitempty"`  // transfer: the transcript
	Side    string        `json:"side,omitempty"` // transfer: the directory beside it
	Watch   *watch        `json:"watch,omitempty"`
	Life    *lifeRec      `json:"life,omitempty"` // its policy (PRD-26)
}

// MoveReply answers "move".
type MoveReply struct {
	OpError
	ID      string `json:"id,omitempty"` // the new one
	OldID   string `json:"old_id,omitempty"`
	Alias   string `json:"alias,omitempty"`
	Machine string `json:"machine,omitempty"`
	From    string `json:"from,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	OldCwd  string `json:"old_cwd,omitempty"`
	Bytes   int64  `json:"bytes"`
	Note    string `json:"note,omitempty"`
}

// moveWait is how long an answer is waited for before the outcome is called unknown. Work goes on after that.
var moveWait = 25 * time.Minute

// moveOp moves the session at addr to machine to ("auto": the best of the others).
func (d *Daemon) moveOp(ctx context.Context, addr, to, cwd string) MoveReply {
	e, oe := d.bgSession(addr)
	if oe.Code != "" {
		return MoveReply{OpError: oe}
	}
	r := MoveReply{OldID: string(e.ID), Alias: e.Alias, From: e.Machine}
	if d.Mesh == nil {
		r.OpError = opErr("not_in_mesh", "this machine is not in a mesh, so there is nowhere to move %s to", e.ID)
		return r
	}
	switch to {
	case "", "auto":
		d.ensureInventory(ctx, "")
		c, _, err := rpc.Place(d.moveCandidates(), rpc.PlaceRequest{Exclude: []string{e.Machine}})
		if err != nil {
			r.OpError = wsFail(err)
			return r
		}
		to = c.Machine
	case e.Machine:
		r.OpError = opErr("bad_request", "%s is on %s already", e.ID, to)
		return r
	default:
		if !d.knownMachine(to) {
			r.OpError = opErr("unknown_machine", "no machine %q in the mesh (see `rsap machines`)", to)
			return r
		}
	}
	if d.Mesh.SponsorOf(to) != "" || d.Mesh.HostSponsor(to) != "" || d.Mesh.SponsorOf(e.Machine) != "" {
		r.OpError = opErr("unsupported", "sessions cannot be moved to or from a machine that is reached over SSH: make it a member first (`rsap ssh promote`)")
		return r
	}
	w, err := wsPeer{d, e.Machine}.call(ctx, wsRequest{Op: wsMove, Key: workspace.Nonce(), Move: &moveOrder{Session: e.ID, To: to, Cwd: cwd, Asker: d.cfg.Machine}}, moveWait+time.Minute)
	if err != nil {
		r.OpError = wsFail(err)
		if lost(err) {
			r.OpError = opErr(codeMoveAmbiguous, "%s cannot be reached any more, so it is not known whether %s has moved: see `rsap ls`", e.Machine, e.ID)
		}
		return r
	}
	if w.Moved == nil {
		r.OpError = opErr("internal", "empty answer from %s", e.Machine)
		return r
	}
	r = *w.Moved
	if r.Code == "" && e.Machine != d.cfg.Machine { // the registry's news may be behind this answer
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && d.nowID(e.ID) != entity.ID(r.ID); {
			_ = sleep(ctx, 50*time.Millisecond)
		}
	}
	return r
}

func (d *Daemon) moveCandidates() (out []rpc.Candidate) {
	for _, c := range d.autoCandidates("", 0) {
		if d.Mesh.SponsorOf(c.Machine) == "" {
			out = append(out, c)
		}
	}
	return out
}

// homeOrAbove: a directory that no session's files are taken from as a whole.
func homeOrAbove(dir string) bool {
	h, err := os.UserHomeDir()
	if err != nil {
		return dir == "/"
	}
	for _, home := range []string{h, resolved(h)} {
		if rel, err := filepath.Rel(resolved(dir), home); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// moveFrom runs on the machine that has the session.
func (d *Daemon) moveFrom(ctx context.Context, o moveOrder) (r MoveReply) {
	e, err := d.ownSession(o.Session)
	r = MoveReply{OldID: string(o.Session), Alias: e.Alias, From: d.cfg.Machine, Machine: o.To, OldCwd: e.Cwd}
	fail := func(err error) MoveReply {
		r.OpError = wsFail(err)
		d.auditMove(ctx, e, o.To, r.Bytes, err)
		return r
	}
	if err != nil {
		return fail(err)
	}
	if d.cfg.Guest != nil || o.To == d.cfg.Machine {
		return fail(&codedErr{"unsupported", fmt.Sprintf("%s cannot be moved from %s to %s", e.ID, d.cfg.Machine, o.To)})
	}
	e.Cwd = d.Spawner.Dir(e)
	r.OldCwd = e.Cwd
	log := d.Spawner.Transcript(e.SessionID)
	if log == "" {
		return fail(&codedErr{"unsupported", fmt.Sprintf("%s has no transcript yet, so there is nothing to resume elsewhere", e.ID)})
	}
	turns, err := d.idleTurns(ctx, e)
	if err != nil {
		return fail(err)
	}

	p := wsPeer{d, o.To}
	a := adoptOrder{Session: e.SessionID, Old: e.ID, Alias: e.Alias, AliasAt: e.AliasAt, Label: entity.LabelRemote,
		Parent: e.Parent, Tree: entity.Tree{Root: e.Root, Depth: e.Depth, Grant: e.Grant}, Started: d.startedBy(e), Options: d.Spawner.OptionsOf(e), Cwd: o.Cwd, OldCwd: e.Cwd}
	from := o.Asker // where whoever started it is
	if e.Parent != "" {
		from, _, _ = d.nowID(e.Parent).Split()
	}
	if from == o.To {
		a.Label = entity.LabelLocal
	}
	if a.Life = d.life.take(e.ID); a.Life != nil && a.Life.Policy != (entity.Policy{}) {
		if err := d.needPolicies(ctx, o.To); err != nil { // it would drop the policy without a word
			return fail(err)
		}
	}
	there, err := p.call(ctx, wsRequest{Op: wsCheck, Adopt: &a}, wsQuick)
	if err != nil {
		return fail(err)
	}
	limit := min(d.maxBytes(), there.MaxBytes)
	if st, err := os.Stat(log); err == nil && st.Size() > limit {
		return fail(workspace.Errorf(workspace.CodeTooLarge, "the transcript is larger than workspace.max_bytes (%s)", workspace.Size(limit)))
	}

	var files *handed
	if o.Cwd == "" {
		if files, r.Bytes, err = d.sendDir(ctx, p, e); err != nil {
			return fail(err)
		}
		a.Cwd, r.Note = files.Cwd, files.Note
	} else {
		a.Cwd = there.Cwd
	}
	abandon := func(err error) MoveReply {
		if files != nil {
			files.discard()
		}
		return fail(err)
	}

	// From here on, nothing new reaches the session, and the rest is finished even if the asker goes away.
	hctx, cancel := context.WithTimeout(ctx, time.Minute)
	release, err := d.Spawner.Hold(hctx, e.ID)
	cancel()
	if err != nil {
		return abandon(&codedErr{codeBusy, fmt.Sprintf("%s is just being started", e.ID)})
	}
	watched := d.notify.take(e.ID)
	undo := func() {
		if watched != nil {
			d.notify.add(e.ID, *watched)
		}
		release()
	}
	if err := d.quiesce(ctx, e, turns); err != nil {
		undo()
		return abandon(err)
	}
	if watched != nil {
		w := *watched
		w.After = max(w.After, turns) + 1 // the turn in which it learns of the move is no news
		a.Watch = &w
	}
	type outcome struct {
		w     wsReply
		bytes int64
		left  string
		err   error
	}
	done := make(chan outcome, 1)
	d.goRun(func() {
		ctx := context.WithoutCancel(ctx)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(d.ctx, cancel)()
		w, n, err := d.sendSession(ctx, p, e, a, log)
		if err != nil {
			if ctx.Err() == nil {
				undo()
			}
			done <- outcome{w, n, "", err}
			return
		}
		left := d.departed(ctx, e, *w.Entity)
		release()
		done <- outcome{w, n, left, nil}
	})
	select {
	case res := <-done:
		r.Bytes += res.bytes
		if res.err != nil {
			return abandon(res.err)
		}
		r.ID, r.Cwd = string(res.w.Entity.ID), res.w.Entity.Cwd
		if res.left != "" {
			r.Note = strings.TrimPrefix(r.Note+"; its worktree on "+d.cfg.Machine+" was kept, because it has changes that are not committed (they were sent along): "+res.left, "; ")
		}
		if e.Alias != "" {
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); _ = sleep(ctx, 50*time.Millisecond) {
				if x, ok := d.Registry.ByAlias(e.Alias); ok && string(x.ID) == r.ID {
					break
				}
			}
		}
		d.auditMove(ctx, e, r.ID, r.Bytes, nil)
		return r
	case <-time.After(moveWait):
	case <-d.ctx.Done():
	}
	return fail(&codedErr{codeMoveAmbiguous, fmt.Sprintf("%s has not said whether it took %s; messages wait until it does (see `rsap ls`)", o.To, e.ID)})
}

func (d *Daemon) auditMove(ctx context.Context, e entity.Entity, to string, bytes int64, err error) {
	a, _ := audit.ActorFrom(ctx)
	ev := audit.Event{Op: audit.OpMove, ActorMachine: firstNonEmpty(a.Machine, d.cfg.Machine), ActorEntity: a.Entity, Target: string(e.ID), Alias: e.Alias, Bytes: bytes, Detail: "to " + to, Result: audit.ResultOK}
	if err != nil {
		ev.Result, ev.Code, ev.Detail = audit.ResultRefused, errCode(err), "to "+to+": "+err.Error()
	}
	_ = d.Audit().Record(ev)
}

// startedBy is the number of sessions e has started: the tree's budget moves with it.
func (d *Daemon) startedBy(e entity.Entity) int {
	d.tree.mu.Lock()
	defer d.tree.mu.Unlock()
	return max(e.Started, d.tree.started[e.ID])
}

func busyErr(e entity.Entity, what string) error {
	return &codedErr{codeBusy, fmt.Sprintf("%s %s, and only an idle session can be moved: wait for it (`rsap wait %s`) or stop it", e.ID, what, firstNonEmpty(e.Alias, string(e.ID)))}
}

// idleTurns is the number of turns the session has finished, or an error when it is in the middle of one.
func (d *Daemon) idleTurns(ctx context.Context, e entity.Entity) (int, error) {
	res, err := d.Spawner.Result(ctx, e.ID, 0, 0, 0)
	if err != nil {
		return 0, err
	}
	switch {
	case res.Dialog != "":
		return 0, busyErr(e, "waits at a "+res.Dialog)
	case res.State == spawn.TurnWorking:
		return 0, busyErr(e, "is working")
	}
	n, _ := d.Spawner.Turns(e.SessionID)
	return n, nil
}

// quiesce stops an idle session, unless it was given work since its files were sent.
func (d *Daemon) quiesce(ctx context.Context, e entity.Entity, turns int) error {
	cur, err := d.ownSession(e.ID)
	if err != nil {
		return err
	}
	if cur.Status != entity.StatusStopped {
		// New messages now wait. One that was written a moment ago shows in the transcript before the check.
		_ = d.Registry.Update(e.ID, func(x *entity.Entity) { x.Status, x.Socket = entity.StatusStopped, "" })
		_ = sleep(ctx, quietTime)
	}
	n, open := d.Spawner.Turns(e.SessionID)
	if n != turns || open && cur.Status != entity.StatusStopped {
		_ = d.Registry.Update(e.ID, func(x *entity.Entity) { x.Status, x.Socket, x.PID = cur.Status, cur.Socket, cur.PID })
		return busyErr(e, "was given new work meanwhile")
	}
	return d.Spawner.Halt(ctx, e.ID)
}

var quietTime = 500 * time.Millisecond

// sendDir sends the files a session works on: its repository with all changes, or the directory as it is.
func (d *Daemon) sendDir(ctx context.Context, p wsPeer, e entity.Entity) (*handed, int64, error) {
	if _, err := d.sessionDir(e.ID); err != nil { // it is e.Cwd too
		return nil, 0, err
	}
	hint := "name a directory on " + p.machine + " that has the files (--cwd)"
	if homeOrAbove(e.Cwd) {
		return nil, 0, workspace.Errorf(workspace.CodeBadPath, "%s works in %s, which is not sent as a whole: %s", e.ID, e.Cwd, hint)
	}
	_, short, _ := e.ID.Split()
	name := firstNonEmpty(e.Alias, short)
	h, n, _, err := d.sendRepo(ctx, p, e.Cwd, name, "=", true)
	if errCode(err) != workspace.CodeNoRepo {
		if err == nil {
			h.Note = strings.TrimPrefix(h.Note+"; files that Git ignores were not sent", "; ")
		}
		return h, n, err
	}
	pk, err := d.packFiles(filepath.Dir(resolved(e.Cwd)), filepath.Base(resolved(e.Cwd)))
	if err != nil {
		return nil, 0, err
	}
	defer d.ws.xfer.Drop(pk.X)
	x, n, err := p.push(ctx, d.ws.xfer.Path(pk.X))
	if err != nil {
		return nil, n, err
	}
	defer p.drop(x)
	w, err := p.call(ctx, wsRequest{Op: wsUnpack, X: x, Key: x, Alias: name, Base: filepath.Base(e.Cwd)}, wsLong)
	if err != nil {
		return nil, n, err
	}
	h = &handed{p: p, Top: w.Top, Cwd: w.Cwd}
	if left := append(pk.Excluded, pk.Skipped...); len(left) > 0 {
		h.Note = "not sent: " + some(left)
	}
	return h, n, nil
}

// sendSession sends the transcript of a stopped session and has the other machine take over.
func (d *Daemon) sendSession(ctx context.Context, p wsPeer, e entity.Entity, a adoptOrder, log string) (w wsReply, bytes int64, err error) {
	send := func(dir, name string) (string, error) {
		pk, err := d.pack(dir, name, nil)
		if err != nil {
			return "", err
		}
		defer d.ws.xfer.Drop(pk.X)
		x, n, err := p.push(ctx, d.ws.xfer.Path(pk.X))
		bytes += n
		return x, err
	}
	dir := filepath.Dir(log)
	if a.Log, err = send(dir, filepath.Base(log)); err != nil {
		return w, bytes, err
	}
	defer p.drop(a.Log)
	if st, err := os.Stat(filepath.Join(dir, e.SessionID)); err == nil && st.IsDir() { // subagents, long tool results
		if a.Side, err = send(dir, e.SessionID); err != nil {
			return w, bytes, err
		}
		defer p.drop(a.Side)
	}
	key := workspace.Nonce()
	for {
		// Only its answer tells whether the session runs there now, so it is asked for until it comes.
		if w, err = p.call(ctx, wsRequest{Op: wsAdopt, Key: key, Adopt: &a}, wsLong); !lost(err) || ctx.Err() != nil {
			break
		}
		d.log.Warn("no answer yet about a session that is being moved", "id", e.ID, "to", p.machine, "err", err)
		_ = sleep(ctx, 5*time.Second)
	}
	if err == nil && w.Entity == nil {
		err = &codedErr{"internal", "empty answer from " + p.machine}
	}
	return w, bytes, err
}

// departed leaves the address behind.
func (d *Daemon) departed(ctx context.Context, old, now entity.Entity) (left string) {
	if err := d.Registry.Put(old.Moved(now.ID)); err != nil {
		d.log.Warn("recording a move", "id", old.ID, "err", err)
	}
	if cur, ok := d.Registry.Get(now.ID); !ok || cur.MovedTo() != "" {
		now.Alias, now.AliasAt = "", 0 // it claims that itself
		if err := d.Registry.Put(now); err != nil && !errors.Is(err, registry.ErrAliasTaken) {
			d.log.Warn("registering a moved session", "id", now.ID, "err", err)
		}
	}
	left = d.Spawner.Forget(ctx, old.ID)
	d.log.Info("session moved", "id", old.ID, "now", now.ID)
	return left
}

// checkAdopt: can this machine take the session?
func (d *Daemon) checkAdopt(ctx context.Context, a adoptOrder) (r wsReply, err error) {
	if d.cfg.Guest != nil {
		return r, &codedErr{"unsupported", d.cfg.Machine + " is reached over SSH and takes no sessions of others"}
	}
	id, err := d.Spawner.ID(a.Session)
	if err != nil {
		return r, err
	}
	if e, ok := d.Registry.Get(id); ok && e.MovedTo() == "" && e.SessionID == a.Session {
		return r, &codedErr{"bad_request", fmt.Sprintf("a session with this ID is on %s already: %s", d.cfg.Machine, id)}
	}
	if left := d.Spawner.Forget(ctx, id); left != "" {
		return r, spawn.StaleErr(id, left)
	}
	if lim := d.cfg.Tree.orDefaults(); a.Tree.Depth+a.Tree.Grant > lim.Depth {
		return r, &codedErr{"depth_exceeded", fmt.Sprintf("sessions can be at most %d levels deep on %s (spawn.max_depth)", lim.Depth, d.cfg.Machine)}
	}
	if err := d.Spawner.CanStart(ctx); err != nil {
		return r, err
	}
	r.MaxBytes = d.maxBytes()
	if a.Cwd != "" {
		dir := expandHome(a.Cwd)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() || !filepath.IsAbs(dir) {
			return r, workspace.Errorf(workspace.CodeBadPath, "%s is not a directory on %s", a.Cwd, d.cfg.Machine)
		}
		r.Cwd = dir
	}
	return r, nil
}

// adopt takes a session over. Its old machine has stopped it and waits for the answer.
func (d *Daemon) adopt(ctx context.Context, a adoptOrder) (r wsReply, err error) {
	id, err := d.Spawner.ID(a.Session)
	if err != nil {
		return r, err
	}
	if e, ok := d.Registry.Get(id); ok && e.MovedTo() == "" && e.SessionID == a.Session {
		return wsReply{Entity: e}, nil // done before; the answer was lost, and this daemon was started again
	}
	defer func() {
		ev := audit.Event{Op: audit.OpMove, Target: string(id), Alias: a.Alias, Detail: "from " + string(a.Old), Result: audit.ResultOK}
		if err != nil {
			ev.Result, ev.Code, ev.Detail = audit.ResultRefused, errCode(err), err.Error()
		}
		act, _ := audit.ActorFrom(ctx)
		ev.ActorMachine = act.Machine
		_ = d.Audit().Record(ev)
	}()
	if _, err := d.checkAdopt(ctx, a); err != nil {
		return r, err
	}
	dir := d.Spawner.TranscriptDir(a.Session, resolved(a.Cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return r, err
	}
	if _, err := d.unpackFiles(a.Log, dir, a.Session+".jsonl"); err != nil {
		return r, err
	}
	if a.Side != "" {
		if _, err := d.unpackFiles(a.Side, dir, a.Session); err != nil {
			return r, err
		}
	}
	oldMachine, _, _ := a.Old.Split()
	e := entity.Entity{SessionID: a.Session, Label: a.Label, Parent: a.Parent, Root: a.Tree.Root, Depth: a.Tree.Depth, Grant: a.Tree.Grant, Started: a.Started, Cwd: a.Cwd}
	if e.Root == a.Old || e.Root == id {
		e.Root = id
	}
	e, err = d.Spawner.Adopt(ctx, e, a.Alias, a.Options, movedPrompt(oldMachine, d.cfg.Machine, a.OldCwd, a.Cwd))
	if err != nil {
		return r, err
	}
	life := lifeRec{}
	if a.Life != nil {
		life = *a.Life
	}
	d.life.add(id, life, e.Cwd, false)
	d.Peers.Ensure(e)
	if a.Watch != nil {
		d.notify.add(id, *a.Watch)
	}
	if a.Alias != "" {
		d.goRun(func() { d.inheritAlias(id, a) })
	}
	return wsReply{Entity: &e}, nil
}

func movedPrompt(from, to, oldCwd, cwd string) string {
	own := ""
	if workspace.IsCopy(cwd) {
		own = "The directory was made for you alone: change files in it directly, without making a worktree. "
	}
	return fmt.Sprintf("[RSAP] You have been moved from machine %s to machine %s. Your working directory is now %s; it was %s, so paths in the "+
		"conversation so far may be different here. "+own+"Files that Git ignores (such as build output and installed packages) may be missing, and "+
		"commands you had running in the background have ended. To write to another session, use the from address of a message you get from "+
		"now on: addresses from before may not exist here. There is nothing to do now: answer \"OK\" and wait for messages.", from, to, cwd, oldCwd)
}

// aliasPatience is how long the old machine is given to let go of the alias.
var aliasPatience = 2 * time.Minute

// inheritAlias takes the alias over once this machine knows that the old entity has let go of it. It is claimed as one
// step older than the old claim, so that it wins on every machine, whichever news arrives first.
func (d *Daemon) inheritAlias(id entity.ID, a adoptOrder) {
	for end := time.Now().Add(aliasPatience); ; {
		old, ok := d.Registry.Get(a.Old)
		if !ok || old.MovedTo() != "" || time.Now().After(end) {
			err := d.Registry.Update(id, func(x *entity.Entity) { x.Alias, x.AliasAt = a.Alias, max(a.AliasAt-1, 0) })
			if err == nil {
				return
			}
			if !errors.Is(err, registry.ErrAliasTaken) || time.Now().After(end) {
				d.log.Warn("a moved session has lost its alias", "id", id, "alias", a.Alias, "err", err)
				return
			}
		}
		if sleep(d.ctx, 50*time.Millisecond) != nil {
			return
		}
	}
}

// MoveText is a move for people and models to read.
func MoveText(r MoveReply) string {
	if r.Code != "" {
		return fmt.Sprintf("Could not move the session: [%s] %s", r.Code, r.Error)
	}
	name := r.ID
	if r.Alias != "" {
		name = r.Alias + " (" + r.ID + ")"
	}
	s := fmt.Sprintf("%s now runs on %s, in %s. Messages to its old address, %s, follow it.", name, r.Machine, r.Cwd, r.OldID)
	if r.Note != "" {
		s += "\nNote: " + r.Note + "."
	}
	return s
}

func (c controlAdapter) Move(ctx context.Context, addr, to string) string {
	return MoveText(c.d.moveOp(ctx, addr, to, ""))
}
