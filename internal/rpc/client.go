package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// DefaultSpawnTimeout is the spawn timeout the RPC timeout is derived from (P13-R9).
const DefaultSpawnTimeout = 60 * time.Second

// RPCSlack is added to the spawn timeout and the requested wait to get the RPC timeout.
const RPCSlack = 10 * time.Second

// Call is the injected transport: it sends one request frame of the given kind to machine and
// returns the reply frame's kind and body. The link provides it. A failure to send (no link,
// link down) must be returned wrapped with NotSent; every other
// error is treated as happening after the request left, so the outcome is unknown.
type Call func(ctx context.Context, machine string, kind string, body []byte) (replyKind string, reply []byte, err error)

// NotSent marks err as "the request was never sent" for Client.Spawn's ambiguity rule.
func NotSent(err error) error {
	if err == nil {
		return nil
	}
	return &notSent{err}
}

type notSent struct{ err error }

func (e *notSent) Error() string { return e.err.Error() }
func (e *notSent) Unwrap() error { return e.err }

// IsNotSent reports whether err was marked with NotSent.
func IsNotSent(err error) bool {
	var n *notSent
	return errors.As(err, &n)
}

// RemoteError is a KindError reply: the remote machine understood the request and refused it.
type RemoteError struct {
	Code    string
	Message string
	Machine string
}

func (e *RemoteError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}
func (e *RemoteError) ErrorCode() string { return e.Code }

// TransportError wraps a failure of the Call itself. Sent says whether the request had left.
type TransportError struct {
	Machine string
	Kind    string
	Sent    bool
	Err     error
}

func (e *TransportError) Error() string {
	when := "before the request was sent"
	if e.Sent {
		when = "after the request was sent"
	}
	return fmt.Sprintf("rpc %s to %s failed %s: %v", e.Kind, e.Machine, when, e.Err)
}
func (e *TransportError) Unwrap() error { return e.Err }

// AmbiguousError is returned by Spawn when the transport failed after the request was sent. The
// session may exist on the remote machine: look at the registry before retrying (P13-R9).
type AmbiguousError struct {
	Machine string
	Alias   string
	Err     error
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("spawn of %q on %s is ambiguous: the request was sent but no answer arrived (%v); the session may exist, check the registry before retrying", e.Alias, e.Machine, e.Err)
}
func (e *AmbiguousError) Unwrap() []error { return []error{ErrAmbiguous, e.Err} }
func (e *AmbiguousError) ErrorCode() string {
	return "spawn_ambiguous"
}

// ErrAmbiguous is matched with errors.Is for an *AmbiguousError.
var ErrAmbiguous = errors.New("rpc: spawn outcome ambiguous")

// Client issues the RPC kinds to other machines.
type Client struct {
	call Call
	// SpawnTimeout is the spawn timeout used to derive the RPC timeout: spawn timeout + the
	// requested wait + RPCSlack. Zero means DefaultSpawnTimeout.
	SpawnTimeout time.Duration
	// Timeout bounds Stop and Inventory. Zero means 30 s.
	Timeout time.Duration
}

// NewClient builds a Client over a transport.
func NewClient(call Call) *Client { return &Client{call: call} }

func (c *Client) do(ctx context.Context, machine, kind string, req any, timeout time.Duration) ([]byte, *TransportError, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("rpc: encoding %s request: %w", kind, err)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rk, rb, err := c.call(ctx, machine, kind, body)
	if err != nil {
		return nil, &TransportError{Machine: machine, Kind: kind, Sent: !IsNotSent(err), Err: err}, nil
	}
	switch rk {
	case meshproto.KindError:
		var eb meshproto.ErrorBody
		if err := json.Unmarshal(rb, &eb); err != nil {
			return nil, nil, &RemoteError{Code: CodeInternal, Message: "undecodable error reply: " + err.Error(), Machine: machine}
		}
		return nil, nil, &RemoteError{Code: eb.Code, Message: eb.Message, Machine: machine}
	case meshproto.KindReply, kind:
		return rb, nil, nil
	}
	return nil, nil, &RemoteError{Code: CodeInternal, Message: fmt.Sprintf("unexpected reply kind %q", rk), Machine: machine}
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 30 * time.Second
}

// Spawn starts a session on machine. A transport failure after the request was sent returns an
// *AmbiguousError (errors.Is(err, ErrAmbiguous)); a failure to send returns a *TransportError.
func (c *Client) Spawn(ctx context.Context, machine string, req meshproto.SpawnRequest) (meshproto.SpawnResponse, error) {
	st := c.SpawnTimeout
	if st <= 0 {
		st = DefaultSpawnTimeout
	}
	wait := time.Duration(req.WaitMS) * time.Millisecond
	if wait > MaxWait {
		wait = MaxWait
	}
	rb, terr, err := c.do(ctx, machine, meshproto.KindSpawn, spawnWire{SpawnRequest: req, Trace: obs.TraceFrom(ctx)}, st+wait+RPCSlack)
	if terr != nil {
		if terr.Sent {
			return meshproto.SpawnResponse{}, &AmbiguousError{Machine: machine, Alias: req.Alias, Err: terr}
		}
		return meshproto.SpawnResponse{}, terr
	}
	if err != nil {
		return meshproto.SpawnResponse{}, err
	}
	var out meshproto.SpawnResponse
	if err := json.Unmarshal(rb, &out); err != nil {
		// The machine answered, so the session exists or not; we cannot tell.
		return meshproto.SpawnResponse{}, &AmbiguousError{Machine: machine, Alias: req.Alias, Err: fmt.Errorf("undecodable reply: %w", err)}
	}
	return out, nil
}

// Stop stops a background session on machine.
func (c *Client) Stop(ctx context.Context, machine string, req meshproto.StopRequest) error {
	_, terr, err := c.do(ctx, machine, meshproto.KindStop, req, c.timeout())
	if terr != nil {
		return terr
	}
	return err
}

// Result asks machine for a turn of one of its sessions.
func (c *Client) Result(ctx context.Context, machine string, req meshproto.ResultRequest) (out spawn.TurnResult, err error) {
	rb, terr, err := c.do(ctx, machine, meshproto.KindResult, req, time.Duration(req.WaitMS)*time.Millisecond+c.timeout())
	if terr != nil {
		return out, terr
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return out, fmt.Errorf("rpc: decoding result reply: %w", err)
	}
	return out, nil
}

// Workspace sends one workspace request. out may be nil.
func (c *Client) Workspace(ctx context.Context, machine string, req, out any, timeout time.Duration) error {
	rb, terr, err := c.do(ctx, machine, meshproto.KindWorkspace, req, timeout)
	if terr != nil {
		return terr
	}
	if err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal(rb, out); err != nil {
		return fmt.Errorf("rpc: decoding workspace reply: %w", err)
	}
	return nil
}

// Inventory fetches machine's inventory.
func (c *Client) Inventory(ctx context.Context, machine string) (meshproto.InventoryReply, error) {
	rb, terr, err := c.do(ctx, machine, meshproto.KindInventory, struct{}{}, c.timeout())
	if terr != nil {
		return meshproto.InventoryReply{}, terr
	}
	if err != nil {
		return meshproto.InventoryReply{}, err
	}
	var out meshproto.InventoryReply
	if err := json.Unmarshal(rb, &out); err != nil {
		return meshproto.InventoryReply{}, fmt.Errorf("rpc: decoding inventory reply: %w", err)
	}
	return out, nil
}

// Dispatch adapts a Server to a Call-like function for in-process use (tests, a machine
// calling itself): it routes a request kind to the matching handler and encodes failures as
// KindError replies, the way the link does.
func (s *Server) Dispatch(ctx context.Context, kind string, body []byte) (string, []byte, error) {
	var h func(context.Context, []byte) ([]byte, error)
	switch kind {
	case meshproto.KindSpawn:
		h = s.HandleSpawn
	case meshproto.KindStop:
		h = s.HandleStop
	case meshproto.KindInventory:
		h = s.HandleInventory
	case meshproto.KindResult:
		h = s.HandleResult
	case meshproto.KindWorkspace:
		h = s.HandleWorkspace
	default:
		eb, _ := json.Marshal(meshproto.ErrorBody{Code: "unknown_kind", Message: kind})
		return meshproto.KindError, eb, nil
	}
	out, err := h(ctx, body)
	if err != nil {
		code, msg := CodeInternal, err.Error()
		var ce interface{ ErrorCode() string }
		if errors.As(err, &ce) {
			code = ce.ErrorCode()
		}
		eb, _ := json.Marshal(meshproto.ErrorBody{Code: code, Message: msg})
		return meshproto.KindError, eb, nil
	}
	return meshproto.KindReply, out, nil
}
