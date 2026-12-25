// Package meshproto defines what two rsap daemons say to each other (PRD-06, PRD-08, PRD-09,
// PRD-13). It has no behaviour: only frame kinds, classes and the message bodies, so the link,
// spool, router and spawn code can be written in parallel against one definition.
//
// W2 deviation from PRD-06 P06-R4: bodies are JSON, not protobuf. The allowed dependency list
// (PRD-02 P02-R2) has no protobuf library, and JSON keeps every frame inspectable while the
// protocol is still moving. The frame envelope (class, kind, correlation id) is binary and is
// defined by internal/link. Switching bodies to protobuf later changes this package only.
package meshproto

import (
	"encoding/json"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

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
	KindHello         = "hello"          // ClassCtrl, both directions, first frame on a link
	KindPing          = "ping"           // ClassCtrl, request/reply
	KindGossip        = "gossip"         // ClassCtrl, one-way: the sender's address and the members it knows
	KindProbe         = "probe"          // ClassCtrl, request/reply: SWIM direct probe (PRD-05 P05-R1)
	KindProbeReq      = "probe_req"      // ClassCtrl, request/reply: probe Target on the asker's behalf (indirect probe)
	KindSync          = "sync"           // ClassCtrl, request/reply: anti-entropy, both sides' member tables (P05-R9)
	KindRegistry      = "registry"       // ClassReg,  one-way: the sender's full set of its own entities
	KindRegDigest     = "regdigest"      // ClassReg, one-way: one hash per machine the sender holds entities for (anti-entropy)
	KindRegPull       = "regpull"        // ClassReg, one-way: send me your current frames for these machines
	KindRegistryPart  = "registry_part"  // ClassReg, one-way: the buckets of a registry frame that differ from the copy the receiver holds
	KindRegistryRelay = "registry_relay" // ClassReg, one-way: another machine's registry frame, passed on by a common neighbour
	KindDeliver       = "deliver"        // ClassMsg,  request/reply: one message line for an entity on the receiver
	KindDeliverBatch  = "deliver_batch"  // ClassMsg,  request/reply: messages for entities on the receiver, applied in order (P19, S6)
	KindDeliverBin    = "deliver_bin"    // ClassMsg,  request/reply: deliver_batch in binary (deliverbin.go), for peers whose hello has FeatureDeliverBin
	KindSpawn         = "spawn"          // ClassRPC,  request/reply
	KindStop          = "stop"           // ClassRPC,  request/reply
	KindInventory     = "inventory"      // ClassRPC,  request/reply
	KindResult        = "result"         // ClassRPC,  request/reply; since 2.9.0
	KindWorkspace     = "workspace"      // ClassBulk, request/reply: files between machines, moving a session, a look at one; since 2.10.1
	KindAliasReserve  = "alias_reserve"  // ClassReg,  request/reply: ask a member to hold an alias for an entity (PRD-07 P07-R4, D18)
	KindRelayRPC      = "relay_rpc"      // ClassRPC,  request/reply: a spawn, stop or inventory request for a machine the sender has no link to
	KindCertRenew     = "cert_renew"     // ClassRPC,  request/reply: a certificate renewal for the signer (PRD-04 P04-R5)
	KindReachProbe    = "reach_probe"    // ClassRPC,  request/reply: can you dial me? (PRD-32 P32-R2)
	KindJoinOpen      = "join_open"      // ClassRPC,  request/reply: accept joins on my behalf (P32-R6)
	KindJoinUp        = "join_up"        // ClassRPC,  request/reply: bytes from a joiner for the signer
	KindJoinDown      = "join_down"      // ClassRPC,  request/reply: bytes from the signer for the joiner (long poll)
	KindReply         = "reply"
	KindError         = "error"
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
	// Features names what the sender understands beyond ProtoMax's base (since PRD-39). A build that does
	// not know a name ignores it.
	Features []string `json:"features,omitempty"`
}

// FeatureDeliverBin says that the sender of the hello serves KindDeliverBin.
const FeatureDeliverBin = "deliver_bin"

// Registry carries the sender's own entities (PRD-07 P07-R1: a machine writes only its own).
// W2 sends the full set on link up and after every change; deltas come with the mesh in W3.
type Registry struct {
	Machine  string          `json:"machine"`
	Seq      uint64          `json:"seq"`             // increases with every send from one daemon run
	Epoch    int64           `json:"epoch,omitempty"` // unix nanos when the sender's daemon started; (Epoch, Seq) orders its frames across restarts
	Inc      uint64          `json:"inc,omitempty"`   // the sender's entity incarnation (PRD-07 P07-R8); a lower one than already seen is a straggler
	Entities []entity.Entity `json:"entities"`        // every entity the sender owns, Machine == sender
	// Sig and Cert let a machine that receives this frame THROUGH a relay check it came from Machine:
	// Sig is the origin's signature over the frame with Sig and Cert empty, Cert its mesh certificate.
	Sig  []byte `json:"sig,omitempty"`
	Cert []byte `json:"cert,omitempty"`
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
	// Sig and Cert let a machine that receives this frame THROUGH a relay check that Origin sent it
	// (threat review S-4): Sig is the origin's signature over SignedBytes, Cert its mesh certificate.
	// A direct link proves the sender, so a frame sent directly carries neither.
	Sig  []byte `json:"sig,omitempty"`
	Cert []byte `json:"cert,omitempty"`
}

// SignedBytes is what the origin signs: every field a relay must not change. Hops is left out
// (each relay increments it) and so are Sig and Cert.
func (d Deliver) SignedBytes() []byte {
	b, _ := json.Marshal(struct {
		MsgID  string    `json:"msg_id"`
		Seq    uint64    `json:"seq"`
		From   entity.ID `json:"from"`
		To     entity.ID `json:"to"`
		Line   []byte    `json:"line"`
		Origin string    `json:"origin"`
	}{d.MsgID, d.Seq, d.From, d.To, d.Line, d.Origin})
	return append([]byte("rsap-deliver/1\n"), b...)
}

// DeliverReply is the answer to Deliver. Result is a router result code ("delivered",
// "unreachable", "unknown_destination", "busy", ...). A duplicate msg_id is acknowledged as
// "delivered" without redelivery.
type DeliverReply struct {
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	Dup    bool   `json:"dup,omitempty"` // true when the receiver had already delivered this msg_id
}

// DeliverBatchReply answers a deliver_batch: one result per message, in the request's order. The
// receiver stops at the first message that did not finish (neither delivered nor unknown
// destination), so Results may be shorter than the request; the rest were not attempted.
type DeliverBatchReply struct {
	Results []DeliverReply `json:"results"`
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
	// PRD-29. The receiver checks both against its own copy of the caller's registry entry.
	AllowSpawn int  `json:"allow_spawn,omitempty"` // levels the new session may start
	Nested     bool `json:"nested,omitempty"`      // the caller was itself started by RSAP
	// Notify: when the receiver tells Parent what became of the work, "auto", "every" or "off" (PRD-24). "" is a caller
	// from before 2.9.0, and means auto.
	Notify   string `json:"notify,omitempty"`
	Worktree string `json:"worktree,omitempty"` // the base of a Git worktree to make for the session (PRD-36)
	// With is the coding agent, "" for Claude Code (PRD-37). The caller asks only machines that list it in their inventory:
	// an older rsap would start Claude Code instead.
	With string `json:"with,omitempty"`
	// Policy is what ends the session by itself (PRD-26). A machine that does not know it is not asked.
	Policy *entity.Policy `json:"policy,omitempty"`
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
	Branch     string        `json:"branch,omitempty"`    // of the worktree; Entity.Cwd is its directory
	WillTell   bool          `json:"will_tell,omitempty"` // Parent will get a message when the work is done
}

// ResultRequest asks for the answer of a turn of a background session of the receiver (PRD-24); the reply is a
// spawn.TurnResult. The receiver holds the request up to WaitMS for more than After turns to have finished.
type ResultRequest struct {
	ID     entity.ID `json:"id"`
	Turn   int       `json:"turn,omitempty"` // 0: the last finished one
	After  int       `json:"after,omitempty"`
	WaitMS int64     `json:"wait_ms,omitempty"`
}

// StopRequest / StopResponse stop a background session owned by the receiver.
type StopRequest struct {
	ID entity.ID `json:"id"`
}
type StopResponse struct{}

// CertRenew carries a renewal request (pki.Identity.RenewRequest) to the signer. A machine that is
// not the signer passes it on once, marked Relayed. The reply is the signer's answer, unchanged.
type CertRenew struct {
	Req     []byte `json:"req"`
	Relayed bool   `json:"relayed,omitempty"`
}

// ClassOf is the traffic class of an RPC request: files must not hold up spawns.
func ClassOf(kind string) Class {
	if kind == KindWorkspace {
		return ClassBulk
	}
	return ClassRPC
}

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

// Member states carried by gossip (PRD-05 P05-R4, the subset W3 uses).
const (
	MemberAlive = "alive"
	MemberLeft  = "left" // graceful `rsap down`: its sessions stay as unreachable (D14)
	// SWIM states (P05-R4). suspect: it did not answer a direct and k indirect probes. dead: it did
	// not refute within the suspicion timeout.
	MemberSuspect = "suspect"
	MemberDead    = "dead"
)

// Member is one machine as the sender knows it. Addr is the host:port of its mesh listener.
type Member struct {
	Name  string `json:"name"`
	Addr  string `json:"addr,omitempty"`
	State string `json:"state,omitempty"` // "" means alive
	Inc   uint64 `json:"inc,omitempty"`   // incarnation (P05-R4): the higher wins; a machine raises its own to refute
	// NoListen: nobody can dial it (PRD-32 P32-R1); it dials everyone it can. Addr is then "", which builds that do
	// not know the field ignore.
	NoListen bool `json:"no_listen,omitempty"`
	// ReachInc is the machine's incarnation when it stated Addr and NoListen: the newer statement wins. Inc cannot say
	// that, because it also rises for whoever has only seen a probe answered.
	ReachInc uint64 `json:"reach_inc,omitempty"`
	// Sponsor, for an SSH guest, is the member that speaks and signs for it (PRD-35); "" for a member.
	Sponsor string `json:"sponsor,omitempty"`
	// Hosts are the SSH hosts the member can start a guest on, passed on by a machine linked to it (since 2.10.2). Nil:
	// the sender has no link to the member, or does not know the field; an empty list says that there are none.
	Hosts *[]string `json:"hosts,omitempty"`
}

// ReachProbe asks a peer to dial the sender's own advertised address (P32-R2). The answer says only whether the
// sender itself was found there.
type ReachProbe struct {
	Addr string `json:"addr"`
}

// ReachReply answers ReachProbe.
type ReachReply struct {
	OK bool `json:"ok"`
}

// JoinOpen asks a member to accept joins for Signer, which nobody can dial, for TTL seconds (P32-R6).
type JoinOpen struct {
	Signer string `json:"signer"`
	TTL    int    `json:"ttl"`
}

// JoinData is a piece of one forwarded join connection, in either direction. The bytes are the joiner's TLS
// connection with the signer, which the member in between cannot read.
type JoinData struct {
	ID   string `json:"id"`
	Data []byte `json:"data,omitempty"`
	EOF  bool   `json:"eof,omitempty"`
}

// Probe is the body of `probe` and `probe_req`. For `probe_req` Target is the machine to probe.
// Suspect and Inc tell the probed machine that the prober holds it suspect (or dead) at Inc, so it
// can refute by raising its incarnation.
type Probe struct {
	Target  string `json:"target,omitempty"`
	Suspect bool   `json:"suspect,omitempty"`
	Inc     uint64 `json:"inc,omitempty"`
}

// ProbeReply answers Probe. Inc is the probed machine's current incarnation.
type ProbeReply struct {
	OK  bool   `json:"ok"`
	Inc uint64 `json:"inc,omitempty"`
}

// Gossip is sent on link up, whenever the sender learns a new member, and with the slow
// heartbeat. Self is the sender's own entry; its Addr may carry an unspecified host ("0.0.0.0:7777"),
// which the receiver completes with the address the link came from.
type Gossip struct {
	Self    Member   `json:"self"`
	Members []Member `json:"members,omitempty"`
	// Inv is the sender's own inventory record (PRD-15), refreshed with every heartbeat. Receivers
	// stamp it with its arrival time, so a machine whose gossip stops goes stale (P13-R4).
	Inv json.RawMessage `json:"inv,omitempty"`
	// Revoked is the sender's CA-signed revocation list (pki.RevocationList as JSON), PRD-04 P04-R7.
	Revoked json.RawMessage `json:"revoked,omitempty"`
	// Hosts are the SSH hosts the sender can start a guest on, running or not (PRD-35 P35-R2).
	Hosts []string `json:"hosts,omitempty"`
}

// RelayRPC asks the receiver to forward one RPC request to Target over ITS direct link and return
// the answer unchanged. Kind is one of KindSpawn, KindStop, KindInventory; Body is the request
// body exactly as the origin would have sent it, and the relay never edits it. A relay does not
// wrap again (it forwards over a direct link only), so Hops exists to refuse a frame that claims
// to have crossed more machines than the mesh allows.
type RelayRPC struct {
	Origin string `json:"origin"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
	Body   []byte `json:"body,omitempty"`
	// Hops is how many relays the request has already crossed; Path is every machine it has been
	// through, origin first and the machine that sent it to the receiver last. A relay refuses a
	// frame whose Path does not match the link, repeats a machine, or already holds the target.
	Hops int      `json:"hops,omitempty"`
	Path []string `json:"path,omitempty"`
}

// Error codes a relay answers with, so the origin knows whether anything left the relay.
const (
	// CodeRelayUnreachable: the relay has no live link to Target; NOTHING was sent onward.
	CodeRelayUnreachable = "relay_unreachable"
	// CodeRelayAmbiguous: the relay sent the request and lost the answer; it may have run.
	CodeRelayAmbiguous = "relay_ambiguous"
)

// RelayedRegistry carries the registry frame of Reg.Machine through a machine that has a direct
// link to it, to one that has not (PRD-07 P07-R2, W3). The receiver never trusts the wrapper for
// ordering: it applies the frame only if (Reg.Epoch, Reg.Seq) is newer than what it has for that machine.
type RelayedRegistry struct {
	Reg  Registry `json:"reg"`
	Hops int      `json:"hops,omitempty"`
}

// RegDigest is the slow-path registry heartbeat: Digests maps a machine name to the hash of the
// entities the sender holds for it (registry.DigestOf). The sender's own entry covers its own entities.
type RegDigest struct {
	Machine string            `json:"machine"`
	Digests map[string]string `json:"digests"`
	// Links are the machines the sender has a live link to: those it can relay to in one step (PRD-32 P32-R5).
	Links []string `json:"links,omitempty"`
}

// RegPull asks the receiver for its current registry frames for the named machines.
type RegPull struct {
	Machines []string `json:"machines"`
	// Have holds, for a machine whose frame the sender already has, the bucket hashes of that frame
	// (registry.FrameBuckets), so the answer can leave out what is the same (PRD-07 P07-R2).
	Have map[string][]string `json:"have,omitempty"`
}

// RegistryPart is a registry frame that carries only the entities in Buckets. The receiver completes
// it from the older frame it holds; Reg.Sig covers the COMPLETE frame, so a wrong result is noticed.
type RegistryPart struct {
	Reg     Registry `json:"reg"`
	Buckets []int    `json:"buckets"`
}

// AliasReserve asks a member to reserve Alias for entity ID (not stored yet) with a claim stamp from
// the hybrid clock. The member grants unless it holds the alias for another entity with an earlier
// claim, or has granted it to another claimant that has not yet confirmed or expired.
type AliasReserve struct {
	Alias  string    `json:"alias"`
	ID     entity.ID `json:"id"`
	Stamp  int64     `json:"stamp"`            // the claim's hybrid-clock stamp; the lowest (stamp, machine) wins
	Cancel bool      `json:"cancel,omitempty"` // release a grant that was given earlier (the spawn failed or lost)
}

// AliasReserveReply answers AliasReserve. Holder names the entity that blocks the claim when Granted is false.
type AliasReserveReply struct {
	Granted bool      `json:"granted"`
	Holder  entity.ID `json:"holder,omitempty"`
}
