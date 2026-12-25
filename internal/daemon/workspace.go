package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/workspace"
)

// Files between machines (PRD-25): a repository handed to a new session, a session's work brought back, single copies.
// Everything is one request kind with an operation. Packs travel in chunks that name their offset, so a transfer goes
// on after the link was cut. The machine that asks may be this one: then the same steps run without a link.

type wsOp string

const (
	wsHave    wsOp = "have"     // which commits of a repository are cached there
	wsOpen    wsOp = "open"     // announce a pack
	wsPut     wsOp = "put"      // one chunk of it
	wsGet     wsOp = "get"      // one chunk of a pack made there
	wsDrop    wsOp = "drop"     // a pack is not needed any more
	wsUnpack  wsOp = "unpack"   // make a repository of it for a new session
	wsDiscard wsOp = "discard"  // that session did not start
	wsExport  wsOp = "export"   // pack the work of a session
	wsCopyOut wsOp = "copy_out" // pack a file or directory of a session
	wsCopyIn  wsOp = "copy_in"  // unpack into a session's directory
	wsPeek    wsOp = "peek"     // what a session is doing (PRD-27 R1)
	wsMove    wsOp = "move"     // move one of your sessions to another machine (move.go)
	wsCheck   wsOp = "check"    // could you take this session?
	wsAdopt   wsOp = "adopt"    // take it
	wsSaved   wsOp = "saved"    // a commit of a session's repository has arrived in another one
	wsLog     wsOp = "log"      // a part of a session's transcript (inspect.go)
	wsPolicy  wsOp = "policy"   // show or change what ends a session by itself (policy.go)
)

type wsRequest struct {
	Op      wsOp                  `json:"op"`
	X       string                `json:"x,omitempty"` // the transfer
	Off     int64                 `json:"off,omitempty"`
	Size    int64                 `json:"size,omitempty"`
	Sum     string                `json:"sum,omitempty"`
	Data    []byte                `json:"data,omitempty"`
	Root    string                `json:"root,omitempty"`
	Have    []string              `json:"have,omitempty"`
	Alias   string                `json:"alias,omitempty"`
	Handoff *workspace.Handoff    `json:"handoff,omitempty"`
	Session entity.ID             `json:"session,omitempty"`
	Path    string                `json:"path,omitempty"`
	Base    string                `json:"base,omitempty"`
	Key     string                `json:"key,omitempty"` // the same request sent again carries the same key
	Move    *moveOrder            `json:"move,omitempty"`
	Adopt   *adoptOrder           `json:"adopt,omitempty"`
	Tip     string                `json:"tip,omitempty"`
	Policy  *policyOrder          `json:"policy,omitempty"`
	Log     *meshproto.LogRequest `json:"log,omitempty"`
}

type wsReply struct {
	X        string              `json:"x,omitempty"`
	Size     int64               `json:"size,omitempty"`
	Sum      string              `json:"sum,omitempty"`
	Data     []byte              `json:"data,omitempty"`
	Have     []string            `json:"have,omitempty"`
	MaxBytes int64               `json:"max_bytes,omitempty"`
	Top      string              `json:"top,omitempty"`
	Cwd      string              `json:"cwd,omitempty"`
	Ref      string              `json:"ref,omitempty"`
	Tip      string              `json:"tip,omitempty"`
	Base     string              `json:"base,omitempty"`
	Dirty    bool                `json:"dirty,omitempty"`
	Files    int                 `json:"files,omitempty"`
	Excluded []string            `json:"excluded,omitempty"`
	Skipped  []string            `json:"skipped,omitempty"`
	Peek     *spawn.PeekInfo     `json:"peek,omitempty"`
	Log      *meshproto.LogReply `json:"log,omitempty"`
	Moved    *MoveReply          `json:"moved,omitempty"`
	Entity   *entity.Entity      `json:"entity,omitempty"`
	Policies []PolicyInfo        `json:"policies,omitempty"`
}

// wsState is this machine's side.
type wsState struct {
	cache workspace.Cache
	xfer  workspace.Transfers

	mu   sync.Mutex
	done map[string]*wsOnce
	made map[string]bool // directories without a repository, made for a session that is on its way here
}

type wsOnce struct {
	at  time.Time
	fin chan struct{}
	r   wsReply
	err error
}

const onceTTL = 15 * time.Minute

// once runs f for the first request with this key and gives its answer to the repeats, which are sent when the answer
// was lost.
func (s *wsState) once(ctx context.Context, key string, f func(context.Context) (wsReply, error)) (wsReply, error) {
	if key == "" {
		return f(ctx)
	}
	s.mu.Lock()
	for k, o := range s.done {
		select {
		case <-o.fin:
			if time.Since(o.at) > onceTTL {
				delete(s.done, k)
			}
		default:
		}
	}
	o := s.done[key]
	if o == nil {
		if s.done == nil {
			s.done = map[string]*wsOnce{}
		}
		o = &wsOnce{at: time.Now(), fin: make(chan struct{})}
		s.done[key] = o
		s.mu.Unlock()
		o.r, o.err = f(context.WithoutCancel(ctx)) // the link it came over may go down: the answer is then asked for again
		close(o.fin)
		return o.r, o.err
	}
	s.mu.Unlock()
	select {
	case <-o.fin:
		return o.r, o.err
	case <-ctx.Done():
		return wsReply{}, ctx.Err()
	}
}

func (d *Daemon) wsInt(name string) int64 {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	return d.settings.Int(name)
}

func (d *Daemon) wsBool(name string) bool {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	return d.settings.Bool(name)
}

func (d *Daemon) excluder() workspace.Excluder {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	return d.settings.List("workspace.exclude")
}

func (d *Daemon) maxBytes() int64 { return d.wsInt("workspace.max_bytes") }

// handleWorkspace serves the requests of other machines.
func (d *Daemon) handleWorkspace(ctx context.Context, body []byte) ([]byte, error) {
	var q wsRequest
	if err := json.Unmarshal(body, &q); err != nil {
		return nil, &codedErr{"bad_request", "malformed workspace request: " + err.Error()}
	}
	r, err := d.serveWorkspace(ctx, q)
	if err != nil {
		return nil, &codedErr{firstNonEmpty(errCode(err), workspace.CodeFailed), err.Error()}
	}
	return json.Marshal(r)
}

func (d *Daemon) serveWorkspace(ctx context.Context, q wsRequest) (r wsReply, err error) {
	s := &d.ws
	switch q.Op {
	case wsHave:
		if err := workspace.HaveGit(); err != nil {
			return r, err
		}
		return wsReply{Have: s.cache.Have(ctx, q.Root), MaxBytes: d.maxBytes()}, nil
	case wsOpen:
		return r, s.xfer.Open(q.X, q.Size, q.Sum, d.maxBytes())
	case wsPut:
		return r, s.xfer.Put(q.X, q.Off, q.Data)
	case wsGet:
		r.Data, err = s.xfer.Get(q.X, q.Off)
		return r, err
	case wsDrop:
		s.xfer.Drop(q.X)
		return r, nil
	case wsUnpack:
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) { return d.wsUnpack(ctx, q) })
	case wsDiscard:
		return r, d.wsDiscard(q.Path)
	case wsExport:
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) { return d.wsExport(ctx, q) })
	case wsCopyOut:
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) { return d.wsCopyOut(ctx, q) })
	case wsCopyIn:
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) { return d.wsCopyIn(ctx, q) })
	case wsPeek:
		e, err := d.ownSession(q.Session)
		if err != nil {
			return r, err
		}
		p, err := d.Spawner.Peek(e.ID)
		d.inspectAudit(ctx, e, "peek", err)
		p.Stuck = d.stuck.quiet(e.ID) > 0
		return wsReply{Peek: &p, Cwd: d.Spawner.Dir(e)}, err
	case wsLog:
		if q.Log == nil {
			break
		}
		return d.serveLog(ctx, q)
	case wsPolicy:
		return d.servePolicy(ctx, q)
	case wsSaved:
		e, err := d.sessionDir(q.Session)
		if err != nil {
			return r, err
		}
		return r, workspace.MarkSaved(ctx, e.Cwd, q.Tip)
	case wsMove:
		if q.Move == nil {
			break
		}
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) {
			m := d.moveFrom(ctx, *q.Move)
			return wsReply{Moved: &m}, nil
		})
	case wsCheck:
		if q.Adopt == nil {
			break
		}
		return d.checkAdopt(ctx, *q.Adopt)
	case wsAdopt:
		if q.Adopt == nil {
			break
		}
		return s.once(ctx, q.Key, func(ctx context.Context) (wsReply, error) { return d.adopt(ctx, *q.Adopt) })
	}
	return r, &codedErr{"unsupported", fmt.Sprintf("rsap on %s does not know the workspace operation %q: upgrade it", d.cfg.Machine, q.Op)}
}

// ownSession is a background session of this machine. Files of a foreground session are its user's.
func (d *Daemon) ownSession(id entity.ID) (entity.Entity, error) {
	e, ok := d.Registry.Get(id)
	if !ok {
		return entity.Entity{}, &codedErr{"unknown_session", fmt.Sprintf("no session %s on %s", id, d.cfg.Machine)}
	}
	if e.Machine != d.cfg.Machine || e.Role != entity.RoleBG || e.MovedTo() != "" {
		return entity.Entity{}, &codedErr{"forbidden_role", fmt.Sprintf("%s is not a background session of %s", id, d.cfg.Machine)}
	}
	return *e, nil
}

// sessionDir is ownSession with Cwd set to the directory it works in now.
func (d *Daemon) sessionDir(id entity.ID) (entity.Entity, error) {
	e, err := d.ownSession(id)
	if err != nil {
		return e, err
	}
	e.Cwd = d.Spawner.Dir(e)
	if st, err := os.Stat(e.Cwd); e.Cwd == "" || err != nil || !st.IsDir() {
		return e, &codedErr{workspace.CodeBadPath, fmt.Sprintf("the working directory of %s, %s, is gone", e.ID, e.Cwd)}
	}
	return e, nil
}

func (d *Daemon) wsAudit(ctx context.Context, op, target, alias string, bytes int64, excluded []string, err error) {
	a, _ := audit.ActorFrom(ctx)
	ev := audit.Event{Op: op, ActorMachine: firstNonEmpty(a.Machine, d.cfg.Machine), ActorEntity: a.Entity, Target: target, Alias: alias, Bytes: bytes, Count: len(excluded)}
	if err != nil {
		ev.Result, ev.Code, ev.Detail = audit.ResultRefused, errCode(err), err.Error()
	}
	_ = d.Audit().Record(ev)
}

func (d *Daemon) wsUnpack(ctx context.Context, q wsRequest) (r wsReply, err error) {
	defer func() { d.wsAudit(ctx, audit.OpHandoff, r.Top, q.Alias, r.Size, nil, err) }()
	if q.Handoff == nil && q.Base != "" && entity.ValidAlias(q.Alias) == nil {
		return d.wsUnpackDir(q)
	}
	if q.Handoff == nil || entity.ValidAlias(q.Alias) != nil {
		return r, &codedErr{"bad_request", "malformed hand-off"}
	}
	pack, err := d.ws.xfer.Complete(q.X)
	if err != nil {
		return r, err
	}
	if st, err := os.Stat(pack); err == nil {
		r.Size = st.Size()
	}
	out, err := d.ws.cache.Unpack(ctx, pack, filepath.Join(d.cfg.WorkDir, q.Alias), *q.Handoff)
	if err != nil {
		return r, err
	}
	if err := d.trustNew(out.Top, out.Cwd); err != nil {
		_ = workspace.Discard(d.cfg.WorkDir, out.Top)
		return r, err
	}
	d.life.madeDir(out.Top, true)
	d.goRun(func() { d.ws.cache.Trim(d.wsInt("workspace.cache_bytes")) })
	r.Top, r.Cwd = out.Top, out.Cwd
	return r, nil
}

// wsUnpackDir is wsUnpack for files that are in no repository.
func (d *Daemon) wsUnpackDir(q wsRequest) (r wsReply, err error) {
	dir, err := workspace.NewDir(filepath.Join(d.cfg.WorkDir, q.Alias), q.Base)
	if err != nil {
		return r, err
	}
	d.ws.mu.Lock()
	if d.ws.made == nil {
		d.ws.made = map[string]bool{}
	}
	d.ws.made[dir] = true
	d.ws.mu.Unlock()
	r, err = d.unpackFiles(q.X, filepath.Dir(dir), filepath.Base(dir))
	if err == nil {
		err = d.trustNew(dir)
	}
	if err != nil {
		_ = d.wsDiscard(dir)
	} else {
		d.life.madeDir(dir, true)
	}
	r.Top, r.Cwd = dir, dir
	return r, err
}

func (d *Daemon) wsDiscard(dir string) error {
	d.life.discarded(dir)
	d.ws.mu.Lock()
	mine := d.ws.made[dir]
	delete(d.ws.made, dir)
	d.ws.mu.Unlock()
	if mine {
		return os.RemoveAll(dir)
	}
	return workspace.Discard(d.cfg.WorkDir, dir)
}

// trustNew trusts directories that RSAP itself has just made, and no other (P25-R6).
func (d *Daemon) trustNew(dirs ...string) error {
	for _, dir := range dirs {
		if err := d.trustDir(dir); err != nil {
			return &codedErr{string(spawn.CodeNotTrusted), err.Error()}
		}
	}
	if d.Spawner != nil {
		d.Spawner.Made(dirs...)
	}
	return nil
}

// offer fills in the part of a reply that describes a pack made here.
func (d *Daemon) offer(r *wsReply, id string) (err error) {
	r.X = id
	r.Size, r.Sum, err = d.ws.xfer.Offer(id)
	return err
}

func (d *Daemon) wsExport(ctx context.Context, q wsRequest) (r wsReply, err error) {
	e, err := d.sessionDir(q.Session)
	if err != nil {
		return r, err
	}
	defer func() { d.wsAudit(ctx, audit.OpFetch, string(e.ID), e.Alias, r.Size, r.Excluded, err) }()
	name := firstNonEmpty(e.Alias, string(e.ID))
	s, err := workspace.Take(ctx, e.Cwd, workspace.SnapshotOptions{Untracked: true, Exclude: d.excluder(), Message: "WIP: uncommitted changes of " + name})
	if err != nil {
		return r, err
	}
	r = wsReply{Tip: s.Tip, Dirty: s.Dirty(), Excluded: s.Excluded, Top: s.Top}
	id, file, err := d.ws.xfer.New()
	if err != nil {
		return r, err
	}
	ref, related, err := s.Pack(ctx, file, q.Have, d.maxBytes())
	switch {
	case err != nil:
		return r, err
	case !related && len(q.Have) > 0:
		_ = os.Remove(file)
		return r, workspace.Errorf(workspace.CodeUnrelated, "%s works in %s on %s, which has no commit in common with your repository", name, s.Top, d.cfg.Machine)
	case ref == "":
		return r, nil // nothing new
	}
	r.Ref = ref
	return r, d.offer(&r, id)
}

func (d *Daemon) wsCopyOut(ctx context.Context, q wsRequest) (r wsReply, err error) {
	e, err := d.sessionDir(q.Session)
	if err != nil {
		return r, err
	}
	defer func() {
		d.wsAudit(ctx, audit.OpCopy, string(e.ID)+":"+q.Path, e.Alias, r.Size, append(r.Excluded, r.Skipped...), err)
	}()
	p, err := workspace.LocalPath(q.Path)
	if err != nil {
		return r, err
	}
	r, err = d.packFiles(e.Cwd, p)
	r.Base = filepath.Base(p)
	if p == "." {
		r.Base = filepath.Base(e.Cwd)
	}
	return r, err
}

func (d *Daemon) packFiles(dir, name string) (r wsReply, err error) {
	return d.pack(dir, name, d.excluder())
}

func (d *Daemon) pack(dir, name string, x workspace.Excluder) (r wsReply, err error) {
	id, file, err := d.ws.xfer.New()
	if err != nil {
		return r, err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return r, err
	}
	p, err := workspace.PackFiles(dir, name, "x", x, d.maxBytes(), f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	r.Files, r.Excluded, r.Skipped = p.Files, p.Excluded, p.Skipped
	if err != nil {
		_ = os.Remove(file)
		return r, err
	}
	return r, d.offer(&r, id)
}

func (d *Daemon) unpackFiles(x, dir, as string) (r wsReply, err error) {
	file, err := d.ws.xfer.Complete(x)
	if err != nil {
		return r, err
	}
	f, err := os.Open(file)
	if err != nil {
		return r, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil {
		r.Size = st.Size()
	}
	p, err := workspace.UnpackFiles(f, dir, as, d.maxBytes())
	r.Files, r.Skipped = p.Files, p.Skipped
	return r, err
}

func (d *Daemon) wsCopyIn(ctx context.Context, q wsRequest) (r wsReply, err error) {
	e, err := d.sessionDir(q.Session)
	if err != nil {
		return r, err
	}
	defer func() {
		d.wsAudit(ctx, audit.OpCopy, string(e.ID)+":"+q.Path, e.Alias, r.Size, r.Skipped, err)
	}()
	to := q.Path
	if _, err := workspace.LocalPath(to); err != nil {
		return r, err
	}
	if to == "" {
		to = "."
	}
	if !filepath.IsLocal(q.Base) || filepath.Base(q.Base) != q.Base {
		return r, &codedErr{"bad_request", "malformed copy"}
	}
	as, err := workspace.Destination(e.Cwd, to, q.Base)
	if err != nil {
		return r, err
	}
	r, err = d.unpackFiles(q.X, e.Cwd, as)
	r.Base = as
	return r, err
}

// --- the machine that asks -----------------------------------------------------------------------

// wsPeer is the machine whose session is concerned: another one, or this one.
type wsPeer struct {
	d       *Daemon
	machine string
}

const (
	wsQuick = time.Minute      // an operation that does not read much
	wsLong  = 15 * time.Minute // packing or unpacking
)

// wsStall is how long a transfer waits for a link to come back. Tests shorten it.
var wsStall = 5 * time.Minute

// lost: the request or its answer was lost on the way, so it can be sent again.
func lost(err error) bool {
	var te *rpc.TransportError
	c := errCode(err)
	return errors.As(err, &te) || c == meshproto.CodeRelayAmbiguous || c == "busy"
}

func (p wsPeer) call(ctx context.Context, q wsRequest, timeout time.Duration) (r wsReply, err error) {
	if p.machine == p.d.cfg.Machine {
		return p.d.serveWorkspace(ctx, q)
	}
	if p.d.RPCClient == nil || p.d.Mesh == nil {
		return r, &codedErr{"not_in_mesh", "this machine is not in a mesh"}
	}
	for end := time.Now().Add(wsStall); ; {
		r = wsReply{}
		err = p.d.RPCClient.Workspace(ctx, p.machine, q, &r, timeout)
		if err == nil || !lost(err) || ctx.Err() != nil || time.Now().After(end) {
			break
		}
		_ = sleep(ctx, time.Second)
	}
	if tooOld(err) {
		return r, &codedErr{"unsupported", fmt.Sprintf("rsap on %s (or on a machine between) is too old for this: upgrade it to 2.10.1 or later", p.machine)}
	}
	return r, err
}

// push sends a file and returns its transfer.
func (p wsPeer) push(ctx context.Context, file string) (x string, size int64, err error) {
	t := &p.d.ws.xfer
	size, sum, err := t.Offer(filepath.Base(file))
	if err != nil {
		return "", 0, err
	}
	x = workspace.Nonce()
	if _, err := p.call(ctx, wsRequest{Op: wsOpen, X: x, Size: size, Sum: sum}, wsQuick); err != nil {
		return "", 0, err
	}
	for off := int64(0); off < size; off += workspace.Chunk {
		b, err := t.Get(filepath.Base(file), off)
		if err == nil {
			_, err = p.call(ctx, wsRequest{Op: wsPut, X: x, Off: off, Data: b}, wsQuick)
		}
		if err != nil {
			p.drop(x)
			return "", 0, err
		}
	}
	return x, size, nil
}

// pull fetches a pack made there. The caller drops it here.
func (p wsPeer) pull(ctx context.Context, r wsReply) (x string, err error) {
	defer p.drop(r.X)
	t := &p.d.ws.xfer
	x = workspace.Nonce()
	if err := t.Open(x, r.Size, r.Sum, p.d.maxBytes()); err != nil {
		return "", err
	}
	for off := int64(0); off < r.Size; off += workspace.Chunk {
		c, err := p.call(ctx, wsRequest{Op: wsGet, X: r.X, Off: off}, wsQuick)
		if err == nil {
			err = t.Put(x, off, c.Data)
		}
		if err != nil {
			t.Drop(x)
			return "", err
		}
	}
	return x, nil
}

// drop is not waited for: an unused pack expires anyway.
func (p wsPeer) drop(x string) {
	if x == "" {
		return
	}
	p.d.goRun(func() {
		ctx, cancel := context.WithTimeout(p.d.ctx, 10*time.Second)
		defer cancel()
		if p.machine == p.d.cfg.Machine {
			p.d.ws.xfer.Drop(x)
		} else if p.d.RPCClient != nil {
			_ = p.d.RPCClient.Workspace(ctx, p.machine, wsRequest{Op: wsDrop, X: x}, nil, 10*time.Second)
		}
	})
}

// handed is a repository that is ready for a session.
type handed struct {
	p         wsPeer
	Top, Cwd  string
	Branch    string
	Note      string
	Untracked int
}

func (h *handed) discard() {
	ctx, cancel := context.WithTimeout(context.Background(), wsQuick)
	defer cancel()
	if _, err := h.p.call(ctx, wsRequest{Op: wsDiscard, Path: h.Top}, wsQuick); err != nil {
		h.p.d.log.Warn("a hand-off stays behind", "machine", h.p.machine, "dir", h.Top, "err", err)
	}
}

// describe adds the copy to the reply to a spawn. h may be nil.
func (h *handed) describe(r *hook.SpawnResult) {
	if h != nil {
		r.Cwd, r.Branch, r.Copy = h.Cwd, h.Branch, true
		r.Note = strings.TrimPrefix(r.Note+"; "+h.Note, "; ")
		r.Note = strings.TrimSuffix(r.Note, "; ")
	}
}

func handoffErr(err error) error {
	return &codedErr{firstNonEmpty(errCode(err), workspace.CodeFailed), "the repository could not be handed over: " + err.Error()}
}

// handoff sends the repository that dir is in to machine, for the session alias (P25-R1).
func (d *Daemon) handoff(ctx context.Context, machine, dir, alias string, untracked bool) (*handed, error) {
	h, bytes, excluded, err := d.sendRepo(ctx, wsPeer{d, machine}, dir, alias, "rsap/"+alias, untracked)
	if machine != d.cfg.Machine || err != nil {
		d.wsAudit(ctx, audit.OpHandoff, machine, alias, bytes, excluded, err)
	}
	return h, err
}

// sendRepo: branch "=" keeps the branch that is checked out.
func (d *Daemon) sendRepo(ctx context.Context, p wsPeer, dir, alias, branch string, untracked bool) (h *handed, bytes int64, excluded []string, err error) {
	s, err := workspace.Take(ctx, dir, workspace.SnapshotOptions{Untracked: untracked, Exclude: d.excluder(), Always: true, Message: "rsap hand-off " + workspace.Nonce()})
	if err != nil {
		return nil, 0, nil, err
	}
	have, err := p.call(ctx, wsRequest{Op: wsHave, Root: s.Root}, wsQuick)
	if err != nil {
		return nil, 0, nil, err
	}
	id, file, err := d.ws.xfer.New()
	if err != nil {
		return nil, 0, nil, err
	}
	defer d.ws.xfer.Drop(id)
	ref, _, err := s.Pack(ctx, file, have.Have, min(d.maxBytes(), have.MaxBytes))
	if err != nil {
		return nil, 0, nil, err
	}
	x, bytes, err := p.push(ctx, file)
	if err != nil {
		return nil, 0, nil, err
	}
	defer p.drop(x)
	if branch == "=" {
		branch = s.Branch
	}
	r, err := p.call(ctx, wsRequest{Op: wsUnpack, X: x, Key: x, Alias: alias, Handoff: &workspace.Handoff{
		Root: s.Root, Head: s.Head, Tip: s.Tip, Ref: ref, Name: filepath.Base(s.Top), Sub: s.Sub, Branch: branch,
		User: s.User, Email: s.Email, Caller: d.cfg.Machine}}, wsLong)
	if err != nil {
		return nil, bytes, s.Excluded, err
	}
	h = &handed{p: p, Top: r.Top, Cwd: r.Cwd, Branch: branch, Untracked: s.Skipped}
	if len(s.Excluded) > 0 {
		h.Note = "not sent because of workspace.exclude: " + some(s.Excluded)
	}
	if s.Skipped > 0 {
		h.Note = strings.TrimPrefix(h.Note+"; "+fmt.Sprintf("%d untracked file(s) not sent (--repo-untracked true sends them)", s.Skipped), "; ")
	}
	return h, bytes, s.Excluded, nil
}

func some(l []string) string {
	if len(l) > 10 {
		return strings.Join(l[:10], ", ") + fmt.Sprintf(" and %d more", len(l)-10)
	}
	return strings.Join(l, ", ")
}

// bgSession resolves an address to a background session, wherever it runs.
func (d *Daemon) bgSession(addr string) (entity.Entity, OpError) {
	dest, ok := d.resolve(addr)
	var e *entity.Entity
	if ok {
		e, ok = d.Registry.Get(entity.ID(dest))
	}
	switch {
	case !ok || e == nil:
		return entity.Entity{}, opErr("not_found", "no session matches %q (see `rsap ls`)", addr)
	case e.Role != entity.RoleBG:
		return *e, opErr("foreground_session", "%s is not a background session: it is somebody's own", e.ID)
	}
	return *e, OpError{}
}

func wsFail(err error) OpError {
	return OpError{Code: firstNonEmpty(errCode(err), workspace.CodeFailed), Error: err.Error()}
}

// FetchReply answers "fetch".
type FetchReply struct {
	OpError
	ID          string   `json:"id,omitempty"`
	Alias       string   `json:"alias,omitempty"`
	Repo        string   `json:"repo,omitempty"` // where the branch is
	Branch      string   `json:"branch,omitempty"`
	Commit      string   `json:"commit,omitempty"`
	Commits     int      `json:"commits"` // on the branch and not on what is checked out
	Changed     bool     `json:"changed"`
	Uncommitted bool     `json:"uncommitted,omitempty"` // the last commit holds what the session had not committed
	Working     bool     `json:"working,omitempty"`     // the session was in the middle of a turn
	Excluded    []string `json:"excluded,omitempty"`
	Bytes       int64    `json:"bytes"`
}

// fetchOp brings a session's work into the repository that into is in, as a branch (P25-R4).
func (d *Daemon) fetchOp(ctx context.Context, addr, into, branch string) (r FetchReply) {
	e, oe := d.bgSession(addr)
	if oe.Code != "" {
		return FetchReply{OpError: oe}
	}
	r = FetchReply{ID: string(e.ID), Alias: e.Alias, Working: e.Status == entity.StatusBusy}
	_, short, _ := e.ID.Split()
	branch = firstNonEmpty(branch, "rsap/"+firstNonEmpty(e.Alias, short))
	fail := func(err error) FetchReply { r.OpError = wsFail(err); return r }
	if !filepath.IsAbs(into) {
		return fail(&codedErr{"bad_request", "the repository to fetch into must be an absolute path"})
	}
	top, have, err := workspace.FetchHave(ctx, into)
	if err != nil {
		return fail(err)
	}
	if len(have) > 512 {
		have = have[:512]
	}
	p := wsPeer{d, e.Machine}
	w, err := p.call(ctx, wsRequest{Op: wsExport, Session: e.ID, Have: have, Key: workspace.Nonce()}, wsLong)
	if err != nil {
		return fail(err)
	}
	pack := ""
	if w.Ref != "" {
		x, err := p.pull(ctx, w)
		if err != nil {
			return fail(err)
		}
		defer d.ws.xfer.Drop(x)
		if pack, err = d.ws.xfer.Complete(x); err != nil {
			return fail(err)
		}
	}
	f, err := workspace.Import(ctx, top, pack, w.Ref, w.Tip, branch)
	if err != nil {
		return fail(err)
	}
	r.Repo, r.Branch, r.Commit, r.Commits, r.Changed = top, f.Branch, f.Commit, f.Commits, f.Changed
	r.Uncommitted, r.Excluded, r.Bytes = w.Dirty, w.Excluded, w.Size
	if _, err := p.call(ctx, wsRequest{Op: wsSaved, Session: e.ID, Tip: w.Tip}, wsQuick); err != nil && errCode(err) != "unsupported" {
		d.log.Warn("clean-up of the session will not know that its work was fetched", "id", e.ID, "err", err)
	}
	if e.Machine != d.cfg.Machine {
		d.wsAudit(ctx, audit.OpFetch, string(e.ID), e.Alias, w.Size, w.Excluded, nil)
	}
	return r
}

// FetchText is a fetch for people and models to read.
func FetchText(r FetchReply) string {
	if r.Code != "" {
		return fmt.Sprintf("Could not fetch: [%s] %s", r.Code, r.Error)
	}
	var b strings.Builder
	name := firstNonEmpty(r.Alias, r.ID)
	if r.Changed {
		fmt.Fprintf(&b, "The work of %s is on branch %s of %s: %d commit(s) that the checked-out branch does not have.", name, r.Branch, r.Repo, r.Commits)
	} else {
		fmt.Fprintf(&b, "Nothing new: branch %s of %s has the work of %s already.", r.Branch, r.Repo, name)
	}
	if r.Uncommitted {
		b.WriteString(" The last one, WIP, holds what it had not committed.")
	}
	fmt.Fprintf(&b, "\nSee it with: git diff HEAD...%s\nTake it with: git merge %s\n", r.Branch, r.Branch)
	if r.Working {
		b.WriteString("The session is still working, so this may be half of a change.\n")
	}
	if len(r.Excluded) > 0 {
		fmt.Fprintf(&b, "Left there because of workspace.exclude: %s\n", some(r.Excluded))
	}
	return b.String()
}

func (c controlAdapter) Fetch(ctx context.Context, addr, cwd string) string {
	return FetchText(c.d.fetchOp(ctx, addr, cwd, ""))
}

// CopyReply answers "cp".
type CopyReply struct {
	OpError
	ID       string   `json:"id,omitempty"`
	To       string   `json:"to,omitempty"`
	Files    int      `json:"files"`
	Bytes    int64    `json:"bytes"` // sent, compressed
	Excluded []string `json:"excluded,omitempty"`
	Skipped  []string `json:"skipped,omitempty"` // links that lead outside, sockets, devices
}

// copyOp copies between a session's working directory and this machine. local is absolute; a "/" at the end says
// that it must be a directory.
func (d *Daemon) copyOp(ctx context.Context, addr, remote, local string, toSession bool) (r CopyReply) {
	e, oe := d.bgSession(addr)
	if oe.Code != "" {
		return CopyReply{OpError: oe}
	}
	r.ID = string(e.ID)
	fail := func(err error) CopyReply { r.OpError = wsFail(err); return r }
	if !filepath.IsAbs(local) {
		return fail(&codedErr{"bad_request", "the local path must be absolute"})
	}
	if _, err := workspace.LocalPath(remote); err != nil {
		return fail(err)
	}
	p := wsPeer{d, e.Machine}
	if toSession {
		real, err := filepath.EvalSymlinks(local) // a link that the user names is followed
		if err != nil {
			return fail(&codedErr{workspace.CodeBadPath, err.Error()})
		}
		if real == "/" {
			return fail(&codedErr{workspace.CodeBadPath, "refusing to copy /"})
		}
		pk, err := d.packFiles(filepath.Dir(real), filepath.Base(real))
		if err != nil {
			return fail(err)
		}
		defer d.ws.xfer.Drop(pk.X)
		x, n, err := p.push(ctx, d.ws.xfer.Path(pk.X))
		if err != nil {
			return fail(err)
		}
		defer p.drop(x)
		w, err := p.call(ctx, wsRequest{Op: wsCopyIn, Session: e.ID, X: x, Key: x, Path: remote, Base: filepath.Base(filepath.Clean(local))}, wsLong)
		if err != nil {
			return fail(err)
		}
		r.To, r.Files, r.Bytes, r.Excluded, r.Skipped = firstNonEmpty(e.Alias, string(e.ID))+":"+w.Base, w.Files, n, pk.Excluded, pk.Skipped
	} else {
		w, err := p.call(ctx, wsRequest{Op: wsCopyOut, Session: e.ID, Path: remote, Key: workspace.Nonce()}, wsLong)
		if err != nil {
			return fail(err)
		}
		x, err := p.pull(ctx, w)
		if err != nil {
			return fail(err)
		}
		defer d.ws.xfer.Drop(x)
		dir, as := filepath.Dir(filepath.Clean(local)), filepath.Base(local)
		if st, err := os.Stat(local); err == nil && st.IsDir() {
			dir, as = local, w.Base
		} else if strings.HasSuffix(local, "/") {
			return fail(&codedErr{workspace.CodeBadPath, "the directory " + local + " does not exist"})
		}
		u, err := d.unpackFiles(x, dir, as)
		if err != nil {
			return fail(err)
		}
		r.To, r.Files, r.Bytes, r.Excluded, r.Skipped = filepath.Join(dir, as), u.Files, w.Size, w.Excluded, append(w.Skipped, u.Skipped...)
	}
	if e.Machine != d.cfg.Machine {
		d.wsAudit(ctx, audit.OpCopy, string(e.ID)+":"+remote, e.Alias, r.Bytes, append(r.Excluded, r.Skipped...), nil)
	}
	return r
}

// PeekReply answers "peek".
type PeekReply struct {
	OpError
	ID      string `json:"id,omitempty"`
	Alias   string `json:"alias,omitempty"`
	Machine string `json:"machine,omitempty"`
	Status  string `json:"status,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	spawn.PeekInfo
}

func (d *Daemon) peekOp(ctx context.Context, addr string) PeekReply {
	e, oe := d.bgSession(addr)
	if oe.Code != "" {
		return PeekReply{OpError: oe}
	}
	r := PeekReply{ID: string(e.ID), Alias: e.Alias, Machine: e.Machine, Status: string(e.Status), Cwd: e.Cwd}
	w, err := wsPeer{d, e.Machine}.call(ctx, wsRequest{Op: wsPeek, Session: e.ID}, 20*time.Second)
	if err != nil {
		r.OpError = wsFail(err)
	} else if w.Peek != nil {
		r.PeekInfo, r.Cwd = *w.Peek, firstNonEmpty(w.Cwd, r.Cwd)
	}
	return r
}

func (c controlAdapter) Peek(ctx context.Context, addr string) string {
	return PeekText(c.d.peekOp(ctx, addr))
}

// PeekText is a peek for people and models to read.
func PeekText(r PeekReply) string {
	if r.Code != "" {
		return fmt.Sprintf("Could not look at the session: [%s] %s", r.Code, r.Error)
	}
	secs := func(n int64) string { return (time.Duration(n) * time.Second).String() }
	var b strings.Builder
	fmt.Fprintf(&b, "%s on %s: %s, %d turn(s) finished", firstNonEmpty(r.Alias, r.ID), r.Machine, r.State, r.Turns)
	if r.TurnSecs > 0 {
		fmt.Fprintf(&b, ", in the current one for %s", secs(r.TurnSecs))
	}
	if r.QuietSecs > 0 {
		fmt.Fprintf(&b, ", last activity %s ago", secs(r.QuietSecs))
	}
	if r.Context > 0 {
		fmt.Fprintf(&b, ", %d tokens of context", r.Context)
	}
	b.WriteString("\n")
	if r.Dialog != "" {
		fmt.Fprintf(&b, "It waits at a %s.\n", r.Dialog)
	}
	if r.Stuck {
		b.WriteString("It may be stuck, or busy with a long command.\n")
	}
	for _, t := range r.Tools {
		fmt.Fprintf(&b, "  %-8s %s %s\n", t.Result, t.Name, t.Input)
	}
	if r.Text != "" {
		b.WriteString("Last words: " + r.Text + "\n")
	}
	return spawn.Printable(b.String()) // an older rsap there leaves control characters in
}
