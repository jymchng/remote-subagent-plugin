package rpc

import "github.com/jymchng/remote-subagent-plugin/internal/meshproto"

// spawnWire is meshproto.SpawnRequest plus the spawn's trace ID (PRD-18 P18-R5), so the host's
// spawn events share the requester's trace. A host that predates the field ignores it; a
// requester that does not send it leaves the host to start a trace of its own.
type spawnWire struct {
	meshproto.SpawnRequest
	Trace string `json:"trace,omitempty"`
}
