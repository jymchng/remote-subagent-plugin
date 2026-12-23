package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Results of sessions (PRD-24): read a session's answer, wait for it, and tell the session that asked for the work.

// ResultReply answers "result", and is one entry of "wait".
type ResultReply struct {
	OpError
	ID    string `json:"id,omitempty"`
	Alias string `json:"alias,omitempty"`
	spawn.TurnResult
}

// Finished reports whether there is nothing more to wait for.
func (r ResultReply) Finished() bool { return r.Code != "" || r.State != spawn.TurnWorking }

// WaitReply answers "wait": one entry per session, in the order asked.
type WaitReply struct {
	Results []ResultReply `json:"results"`
}

func (d *Daemon) resultOp(ctx context.Context, addr string, turn, after int, wait time.Duration) ResultReply {
	dest, ok := d.resolve(addr)
	var e *entity.Entity
	if ok {
		e, ok = d.Registry.Get(entity.ID(dest))
	}
	if !ok || e == nil {
		return ResultReply{OpError: opErr("not_found", "no session matches %q (see `rsap ls`)", addr)}
	}
	r := ResultReply{ID: string(e.ID), Alias: e.Alias}
	if e.Role != entity.RoleBG {
		r.OpError = opErr("foreground_session", "%s is not a background session: what is said in a terminal is not read by others", e.ID)
		return r
	}
	deadline := time.Now().Add(wait)
	for {
		t0, left := time.Now(), max(time.Until(deadline), 0)
		var err error
		if e.Machine == d.cfg.Machine {
			r.TurnResult, err = d.Spawner.Result(ctx, e.ID, turn, after, left)
		} else if d.RPCClient == nil || d.Mesh == nil {
			err = &codedErr{"not_in_mesh", fmt.Sprintf("%s lives on %s but this machine is not in a mesh", e.ID, e.Machine)}
		} else {
			var tr spawn.TurnResult
			tr, err = d.RPCClient.Result(ctx, e.Machine, meshproto.ResultRequest{ID: e.ID, Turn: turn, After: after, WaitMS: min(left, rpc.MaxResultWait).Milliseconds()})
			if err == nil {
				r.TurnResult = tr
			}
			if err != nil && ctx.Err() != nil { // not wanted any more: another session of a wait finished first
				r.State = spawn.TurnWorking
				return r
			}
			var te *rpc.TransportError
			if (errors.As(err, &te) || errCode(err) == meshproto.CodeRelayAmbiguous) && time.Until(deadline) > time.Second && ctx.Err() == nil {
				_ = sleep(ctx, time.Second) // the link is down: its machine may be back before the time is up
				continue
			}
		}
		if err != nil {
			r.OpError = OpError{Code: firstNonEmpty(errCode(err), "result_failed"), Error: err.Error()}
			if tooOld(err) {
				r.OpError = opErr("unsupported", "rsap on %s is too old to report results: upgrade it to 2.9.0 or later", e.Machine)
			}
			return r
		}
		if r.Finished() || time.Until(deadline) <= 0 || ctx.Err() != nil {
			return r
		}
		if time.Since(t0) < time.Second { // the other machine holds as many requests as it wants to
			_ = sleep(ctx, time.Second)
		}
	}
}

func errCode(err error) string {
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) {
		return ce.ErrorCode()
	}
	return string(spawn.CodeOf(err))
}

// tooOld: the machine, or one that passes the request on, runs an rsap that does not know result requests.
func tooOld(err error) bool {
	return errCode(err) == "unknown_kind" || err != nil && strings.Contains(err.Error(), "cannot relay kind")
}

func sleep(ctx context.Context, t time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(t):
		return nil
	}
}

// waitOp waits until every session (or, with anyOne, one of them) has finished, for at most wait.
func (d *Daemon) waitOp(ctx context.Context, addrs []string, anyOne bool, wait time.Duration) WaitReply {
	out := WaitReply{Results: make([]ResultReply, len(addrs))}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for i, a := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out.Results[i] = d.resultOp(wctx, a, 0, 0, wait)
			if anyOne && out.Results[i].Finished() && out.Results[i].Code == "" {
				cancel()
			}
		}()
	}
	wg.Wait()
	return out
}

func resultLine(r ResultReply) string {
	name := firstNonEmpty(r.Alias, r.ID)
	if r.Code != "" {
		return fmt.Sprintf("%s: [%s] %s", name, r.Code, r.Error)
	}
	head := fmt.Sprintf("%s (%s): %s", name, r.ID, stateText(r.State))
	if r.Dialog != "" {
		head += "; it is at a " + r.Dialog + ", which only a person can answer, with `rsap attach " + firstNonEmpty(r.Alias, r.ID) + "` on its machine"
	}
	if r.Text == "" {
		return head
	}
	if r.State == spawn.TurnWorking {
		head += fmt.Sprintf("; its answer in turn %d was", r.Turn)
	}
	return head + "\n----- answer -----\n" + strings.TrimRight(r.Text, "\n") + "\n----- end -----"
}

func stateText(s string) string {
	switch s {
	case spawn.TurnWorking:
		return "still working"
	case spawn.TurnDone:
		return "finished"
	case spawn.TurnNeedsInput:
		return "waits for an answer"
	case spawn.TurnFailed:
		return "its last turn failed with an API error"
	case spawn.TurnEnded:
		return "ended before it finished"
	}
	return s
}

func (c controlAdapter) Result(ctx context.Context, addr string) string {
	return resultLine(c.d.resultOp(ctx, addr, 0, 0, 0))
}

func (c controlAdapter) Wait(ctx context.Context, addrs []string, anyOne bool, wait time.Duration) string {
	var parts []string
	for _, r := range c.d.waitOp(ctx, addrs, anyOne, wait).Results {
		parts = append(parts, resultLine(r))
	}
	return strings.Join(parts, "\n\n")
}

// --- telling the parent ------------------------------------------------------------------------

// notifier tells the session that started another one what became of the work (P24-R3). The machine that runs the
// session does it. What is still to be told is kept in a file, for a daemon that restarts meanwhile.
type notifier struct {
	d    *Daemon
	path string

	mu    sync.Mutex
	todo  map[entity.ID]watch
	stops map[entity.ID]context.CancelFunc
}

type watch struct {
	Parent entity.ID `json:"parent"`
	After  int       `json:"after"`           // turns the parent knows about
	Every  bool      `json:"every,omitempty"` // tell of every turn, not only of the first
}

func newNotifier(d *Daemon) *notifier {
	return &notifier{d: d, path: filepath.Join(d.cfg.Home, "notify.json"), todo: map[entity.ID]watch{}, stops: map[entity.ID]context.CancelFunc{}}
}

// load takes up what an earlier run left.
func (n *notifier) load() {
	b, err := os.ReadFile(n.path)
	if err != nil {
		return
	}
	todo := map[entity.ID]watch{}
	if err := json.Unmarshal(b, &todo); err != nil {
		n.d.log.Warn("ignoring an unreadable notify.json", "err", err)
		return
	}
	for id := range todo {
		if _, ok := n.d.Registry.Get(id); !ok {
			delete(todo, id)
		}
	}
	n.mu.Lock()
	n.todo = maps.Clone(todo)
	n.mu.Unlock()
	for id, w := range todo {
		n.add(id, w)
	}
}

func (n *notifier) save() { // with mu held
	b, _ := json.Marshal(n.todo)
	tmp := n.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		n.d.log.Warn("cannot save notify.json", "err", err)
		return
	}
	_ = os.Rename(tmp, n.path)
}

func (n *notifier) add(id entity.ID, w watch) {
	ctx, cancel := context.WithCancel(n.d.ctx)
	n.mu.Lock()
	if old := n.stops[id]; old != nil {
		old()
	}
	n.todo[id], n.stops[id] = w, cancel
	n.save()
	n.mu.Unlock()
	n.d.goRun(func() { n.run(ctx, id, w) })
}

// stopped: whoever stopped the session knows, and a session that was stopped itself is not woken for its children's
// answers, which `rsap result` still has.
func (n *notifier) stopped(id entity.ID) {
	n.forget(id)
	n.mu.Lock()
	var children []entity.ID
	for c, w := range n.todo {
		if w.Parent == id {
			children = append(children, c)
		}
	}
	n.mu.Unlock()
	for _, c := range children {
		n.forget(c)
	}
}

// take is forget for a session that moves: it returns what was to be told.
func (n *notifier) take(id entity.ID) *watch {
	n.mu.Lock()
	w, ok := n.todo[id]
	n.mu.Unlock()
	if !ok {
		return nil
	}
	n.forget(id)
	return &w
}

func (n *notifier) forget(id entity.ID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c := n.stops[id]; c != nil {
		c()
		delete(n.stops, id)
		delete(n.todo, id)
		n.save()
	}
}

func (n *notifier) run(ctx context.Context, id entity.ID, w watch) {
	select {
	case <-n.d.settled: // after a restart, the state of the sessions is known only now
	case <-ctx.Done():
		return
	}
	asked := false
	for ctx.Err() == nil {
		r, err := n.d.Spawner.Result(ctx, id, 0, w.After, time.Minute)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if spawn.CodeOf(err) != spawn.CodeClosed {
				n.forget(id) // the session is gone from the registry
			}
			return
		}
		if r.State == spawn.TurnWorking {
			asked = false
			continue
		}
		if r.Dialog != "" { // told once; the turn goes on when somebody has answered it
			if !asked && !n.tell(ctx, id, w.Parent, r) {
				return
			}
			asked = true
			_ = sleep(ctx, dialogPoll)
			continue
		}
		asked = false
		if !n.tell(ctx, id, w.Parent, r) {
			return
		}
		if !w.Every || r.State == spawn.TurnEnded {
			n.forget(id)
			return
		}
		w.After = r.Turns
		n.mu.Lock()
		if _, ok := n.todo[id]; ok && ctx.Err() == nil {
			n.todo[id] = w
			n.save()
		}
		n.mu.Unlock()
	}
}

// noticePrefix marks what RSAP says in the name of a session: the session gets no receipt and no word of a drop.
const noticePrefix = "rsap-notice-"

const maxNoticeText = 4 << 10

var dialogPoll = 3 * time.Second // tests shorten it

// tell sends the notice and tries again while the parent cannot be reached. false: the daemon is stopping.
func (n *notifier) tell(ctx context.Context, id, parent entity.ID, r spawn.TurnResult) bool {
	e, ok := n.d.Registry.Get(id)
	if !ok {
		return true
	}
	name, from := firstNonEmpty(e.Alias, string(id)), "uds:"+n.d.Peers.SocketFor(*e)
	text := fmt.Sprintf("[RSAP] %s (%s), a session you started, %s.", name, id, noticeState(r.State))
	if r.Dialog != "" {
		text += fmt.Sprintf(" It has stopped at a %s, which a message cannot answer: tell your user to run `%s` on %s. You will still get its answer.", r.Dialog, attachHint(e), e.Machine)
	} else if r.State == spawn.TurnNeedsInput {
		text += " Answer it with SendMessage to the from address of this message."
	}
	if r.Text != "" {
		body := r.Text
		if len(body) > maxNoticeText {
			body = strings.ToValidUTF8(body[:maxNoticeText], "") + fmt.Sprintf("\n[cut: `rsap result %s` prints all of it]", name)
		}
		text += " It said:\n" + body
	}
	line := messageLine(noticePrefix+wire.NewMsgID(), from, name, text)
	for pause := time.Second; ; pause = min(2*pause, time.Minute) {
		// It comes from the session itself, so the parent can answer it, and machines with an older rsap accept it.
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		res := n.d.Router.HandleEnv(sctx, string(parent), line, router.Envelope{As: id})
		cancel()
		var out struct {
			Result router.Code `json:"result"`
		}
		_ = json.Unmarshal(res, &out)
		switch out.Result {
		case router.Delivered, router.Queued:
			return true
		case router.UnknownDestination:
			n.d.log.Info("the session that asked for this work is gone", "id", id, "parent", parent)
			return true
		}
		n.d.log.Warn("cannot tell the parent yet", "id", id, "parent", parent, "result", string(res))
		if sleep(ctx, pause) != nil {
			return false
		}
	}
}

func noticeState(s string) string {
	switch s {
	case spawn.TurnNeedsInput:
		return "waits for an answer before it goes on"
	case spawn.TurnDone:
		return "has finished its turn"
	case spawn.TurnFailed:
		return "failed: its turn ended with an API error"
	}
	return "ended before it finished"
}

// watchSpawn arranges for the parent of a new session to hear of its work. replied: the reply to the spawn already
// carries the first answer. It reports whether there will be a message.
func (d *Daemon) watchSpawn(id, parent entity.ID, how string, replied bool) bool {
	if parent == "" || how == hook.NotifyOff || replied && how != hook.NotifyEvery {
		return false
	}
	w := watch{Parent: parent, Every: how == hook.NotifyEvery}
	if replied {
		w.After = 1
	}
	d.notify.add(id, w)
	return true
}
