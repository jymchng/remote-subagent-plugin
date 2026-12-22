package mesh

import (
	"context"
	"encoding/json"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// KindSeen asks the machine that owns a session whether a message shows in its transcript
// (PRD-23 P23-R5). It is asked only when somebody runs `rsap msg`.
const KindSeen = "seen"

type seenRequest struct {
	To    entity.ID `json:"to"`
	MsgID string    `json:"msg_id"`
}

type seenReply struct {
	Seen bool `json:"seen"`
}

func (m *Mesh) handleSeen() link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var q seenRequest
		if err := json.Unmarshal(body, &q); err != nil {
			return nil, coded("bad_request", "seen: "+err.Error())
		}
		return reply(seenReply{Seen: m.cfg.Seen != nil && machineOf(q.To) == m.cfg.Machine && m.cfg.Seen(q.To, q.MsgID)})
	}
}

// AskSeen asks to's machine. ok is false when it could not be asked: no direct link, or an older build.
func (m *Mesh) AskSeen(ctx context.Context, to entity.ID, msgID string) (seen, ok bool) {
	c := m.connTo(machineOf(to))
	if c == nil {
		return false, false
	}
	b, _ := json.Marshal(seenRequest{To: to, MsgID: msgID})
	kind, rep, err := c.Call(ctx, meshproto.ClassRPC, KindSeen, b)
	var r seenReply
	if err != nil || kind == meshproto.KindError || json.Unmarshal(rep, &r) != nil {
		return false, false
	}
	return r.Seen, true
}
