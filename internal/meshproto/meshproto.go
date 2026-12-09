// Package meshproto defines what two rsap daemons say to each other (PRD-06, PRD-08, PRD-09,
// PRD-13). It has no behaviour: only frame kinds, classes and the message bodies, so the link,
// spool, router and spawn code can be written in parallel against one definition.
//
// W2 deviation from PRD-06 P06-R4: bodies are JSON, not protobuf. The allowed dependency list
// (PRD-02 P02-R2) has no protobuf library, and JSON keeps every frame inspectable while the
// protocol is still moving. The frame envelope (class, kind, correlation id) is binary and is
// defined by internal/link. Switching bodies to protobuf later changes this package only.
package meshproto

import "github.com/jymchng/remote-subagent-plugin/internal/entity"

// Class is a traffic class on a link (PRD-06 P06-R3). Lower numbers are served first.
type Class uint8

const (
	ClassCtrl Class = iota // hello, ping, gossip (W3)
	ClassReg               // registry sync
	ClassMsg               // SendMessage lines
	ClassRPC               // spawn, stop, inventory
	ClassBulk              // > 1 MiB; W2 shares the link (see prds/WAVE2.md)
	NumClasses
)

func (c Class) String() string {
	switch c {
	case ClassCtrl:
		return "ctrl"
	case ClassReg:
		return "reg"
	case ClassMsg:
		return "msg"
	case ClassRPC:
		return "rpc"
	case ClassBulk:
		return "bulk"
	}
	return "unknown"
}

// Frame kinds. A request kind is answered by a frame with the same correlation id whose kind is
// KindReply (success) or KindError.
const (
	KindHello     = "hello"     // ClassCtrl, both directions, first frame on a link
	KindPing      = "ping"      // ClassCtrl, request/reply
	KindRegistry  = "registry"  // ClassReg,  one-way: the sender's full set of its own entities
	KindDeliver   = "deliver"   // ClassMsg,  request/reply: one message line for an entity on the receiver
	KindSpawn     = "spawn"     // ClassRPC,  request/reply
	KindStop      = "stop"      // ClassRPC,  request/reply
	KindInventory = "inventory" // ClassRPC,  request/reply
	KindReply     = "reply"
	KindError     = "error"
)

// ProtoMin and ProtoMax bound the protocol this build speaks (PRD-06 P06-R9).
const (
	ProtoMin = 2
	ProtoMax = 2
	ALPN     = "rsap/2"
)

// Hello is the first frame each side sends. The receiver checks Machine and MeshID against the
// peer certificate (PRD-04 P04-R6); a mismatch closes the link.
type Hello struct {
	Machine  string `json:"machine"`
	MeshID   string `json:"mesh_id"`
	Build    string `json:"build"`
	ProtoMin int    `json:"proto_min"`
	ProtoMax int    `json:"proto_max"`
}

// Registry carries the sender's own entities (PRD-07 P07-R1: a machine writes only its own).
// W2 sends the full set on link up and after every change; deltas come with the mesh in W3.
type Registry struct {
	Machine  string          `json:"machine"`
	Seq      uint64          `json:"seq"`      // increases with every send from one daemon run
	Entities []entity.Entity `json:"entities"` // every entity the sender owns, Machine == sender
}

// Deliver asks the receiver to hand one Claude cross-session line to an entity it owns.
// The line is carried verbatim; the receiver rewrites from/from-name for its own machine
// (PRD-08 P08-R4), so intermediate hops never touch the body.
type Deliver struct {
	MsgID  string    `json:"msg_id"`           // dedup key (PRD-09 P09-R4)
	Seq    uint64    `json:"seq"`              // per (sender entity, destination) order, assigned at the origin
	From   entity.ID `json:"from"`             // sending entity, as the ORIGIN machine knows it
	To     entity.ID `json:"to"`               // destination entity, owned by the receiver
	Hops   int       `json:"hops,omitempty"`   // router hop count (PRD-08 P08-R9)
	Line   []byte    `json:"line"`             // the original NDJSON line, without the trailing newline
	Origin string    `json:"origin,omitempty"` // origin machine name
}

// DeliverReply is the answer to Deliver. Result is a router result code ("delivered",
// "unreachable", "unknown_destination", "busy", ...). A duplicate msg_id is acknowledged as
// "delivered" without redelivery.
type DeliverReply struct {
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	Dup    bool   `json:"dup,omitempty"` // true when the receiver had already delivered this msg_id
}

// SpawnRequest asks the receiver to start a session on its machine (PRD-13 P13-R7).
type SpawnRequest struct {
	Alias  string    `json:"alias"` // already validated and reserved by the caller
	Prompt string    `json:"prompt"`
	Model  string    `json:"model,omitempty"`
	Mode   string    `json:"mode,omitempty"`
	Agent  string    `json:"agent,omitempty"`
	Cwd    string    `json:"cwd,omitempty"` // "" = the receiver's default work dir
	WaitMS int64     `json:"wait_ms,omitempty"`
	Parent entity.ID `json:"parent,omitempty"` // the caller's entity, as the caller's machine knows it
	Caller string    `json:"caller,omitempty"` // caller machine name
}

// SpawnResponse mirrors spawn.Result for a session on the receiver. Entity is the registered
// entity (Machine == receiver) so the caller can register it immediately instead of waiting
// for the next Registry frame.
type SpawnResponse struct {
	Entity     entity.Entity `json:"entity"`
	Model      string        `json:"model,omitempty"`
	Agent      string        `json:"agent,omitempty"`
	Mode       string        `json:"mode,omitempty"`
	Verified   bool          `json:"verified,omitempty"`
	FirstReply string        `json:"first_reply,omitempty"`
	ReplyError bool          `json:"reply_error,omitempty"`
	Placement  string        `json:"placement,omitempty"`
}

// StopRequest / StopResponse stop a background session owned by the receiver.
type StopRequest struct {
	ID entity.ID `json:"id"`
}
type StopResponse struct{}

// ErrorBody is the body of a KindError frame. Code is a stable string (the spawn error codes,
// or "unknown_kind", "bad_request", "internal").
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// InventoryReply is the body of a KindInventory reply: the machine's compact line and JSON.
type InventoryReply struct {
	Machine string `json:"machine"`
	Line    string `json:"line"`
	JSON    []byte `json:"json,omitempty"`
}
