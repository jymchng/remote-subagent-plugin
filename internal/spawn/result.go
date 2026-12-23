package spawn

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// The states of a session's work (PRD-24).
const (
	TurnWorking    = "working"     // a turn is running, or the first one has not started
	TurnDone       = "done"        // the last turn ended with an answer
	TurnNeedsInput = "needs_input" // it ended, and Claude Code says the session waits for its user
	TurnFailed     = "failed"      // it ended with an API error
	TurnEnded      = "ended"       // the process is gone and the turn never finished
)

// TurnResult is what a session's transcript says about its work.
type TurnResult struct {
	State string `json:"state"`
	Turn  int    `json:"turn"`  // the turn Text belongs to, from 1; 0: none has finished
	Turns int    `json:"turns"` // finished turns
	// Dialog, with needs_input, is what Claude Code has stopped for in the middle of a turn, such as "permission prompt".
	// Only a person at the session can answer that. "" with needs_input: it asked in words, and a message answers.
	Dialog string `json:"dialog,omitempty"`
	Text   string `json:"text,omitempty"` // the last thing the session said in that turn
}

// maxResultText keeps a reply inside one link frame.
const maxResultText = 256 << 10

// goneGrace is how long a session with an unfinished turn may be without a process before that turn counts as lost:
// a message to a stopped session, or a restart of it, passes through that state.
const goneGrace = 5 * time.Second

// Result reports a turn of a background session of this machine: number `turn`, or the last finished one for 0. It
// waits up to wait for the session to have finished more than `after` turns and to be at rest. A turn asked for by
// number is reported as it is, without waiting.
func (s *Spawner) Result(ctx context.Context, id entity.ID, turn, after int, wait time.Duration) (TurnResult, error) {
	e, short, err := s.lookup(id)
	if err != nil {
		return TurnResult{}, err
	}
	if turn < 0 || after < 0 {
		return TurnResult{}, newErr(CodeBadRequest, "a turn is numbered from 1")
	}
	ctx, cancel := context.WithTimeout(ctx, max(wait, 0)+time.Minute) // the minute bounds `claude agents` below
	defer cancel()
	if e.With() != "" {
		if o := s.other(id); o != nil {
			return s.resultOther(ctx, o, turn, after, wait)
		}
		return TurnResult{}, newErr(CodeUnknownSession, "%s has no record of the session %s", s.cfg.Machine, id)
	}
	deadline := time.Now().Add(wait)
	tl := s.newTailer(e.SessionID)
	var gone time.Time
	polled := false
	for {
		st := tl.poll()
		r := TurnResult{State: TurnWorking, Turns: st.turns, Turn: st.turns}
		if turn > 0 {
			switch r.Turn = turn; {
			case turn <= st.turns:
				if r.State, r.Text = TurnDone, clip(st.reply(turn-1), maxResultText); st.apiError(turn - 1) {
					r.State = TurnFailed
				}
				return r, nil
			case turn > st.turns+1 || !tl.open:
				return r, newErr(CodeBadRequest, "%s has finished %d turn(s), so there is no turn %d", id, st.turns, turn)
			}
			r.Turn = 0
		}
		r.Text = clip(st.reply(r.Turn-1), maxResultText)
		cur, ok := s.reg.Get(id)
		noProc := !ok || cur.Status == entity.StatusStopped || cur.Status == entity.StatusOrphaned
		// A session that was just resumed looks done until its new turn shows in the transcript, some seconds later.
		if !tl.open && st.turns > after && (noProc || st.turns >= s.expected(id)) {
			r.State = TurnDone
			if st.apiError(st.turns - 1) {
				r.State = TurnFailed
			} else if !noProc && s.waitsForUser(ctx, short, polled) {
				r.State = TurnNeedsInput
			}
			return r, nil
		}
		if tl.open && !noProc {
			if r.Dialog = s.dialog(e.SessionID); r.Dialog != "" {
				r.State = TurnNeedsInput
				return r, nil
			}
		}
		if noProc {
			if gone.IsZero() {
				gone = time.Now()
			}
			if (tl.open || st.turns == 0) && (time.Since(gone) >= goneGrace || wait <= 0) {
				r.State = TurnEnded
				return r, nil
			}
		} else {
			gone = time.Time{}
		}
		polled = true
		if turn > 0 || !time.Now().Before(deadline) {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, nil
		case <-s.ctx.Done():
			return r, newErr(CodeClosed, "spawner is closed")
		case <-time.After(s.cfg.PollInterval):
		}
	}
}

// dialog is what Claude Code has stopped for in the middle of a turn, "" when it has not.
func (s *Spawner) dialog(sessionID string) string {
	sf, ok := s.findBySession(sessionID)
	if !ok || sf.Status != "waiting" {
		return ""
	}
	if sf.Waiting == "" {
		return "a dialog"
	}
	return sf.Waiting
}

// waitsForUser asks Claude Code itself: it calls a session that ended its turn with a question "blocked". fresh: the
// turn has only just ended, so an answer from before does not count.
func (s *Spawner) waitsForUser(ctx context.Context, short string, fresh bool) bool {
	if fresh {
		s.agents.invalidate()
	}
	rows, err := s.agents.get(ctx)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.State == "blocked" && r.ID == short {
			return true
		}
	}
	return false
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "\n[cut]"
}

// worktreeDir is where Claude Code itself puts the worktrees it makes, so a trusted repository covers them.
var worktreeDir = filepath.Join(".claude", "worktrees")
