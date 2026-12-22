package daemon

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
)

// Joining a mesh whose founder nobody can dial (PRD-32 P32-R6). `rsap mesh token --join-at M` asks member M to accept
// joins on its own join port for as long as the token lives. M passes each connection's bytes to the founder over
// the mesh and the answers back. The joiner's TLS connection ends at the founder, whose CA the token pins: M sees
// neither the token nor the certificate request, and the founder checks and burns the token as always.

const (
	joinForwardTime = 30 * time.Second // one forwarded join, at either end
	joinPoll        = 5 * time.Second  // how long the founder holds a join_down that has nothing to say
	joinChunk       = 16 << 10
	maxJoinTTL      = 24 * time.Hour
)

type joinState struct {
	mu       sync.Mutex
	sessions map[string]*joinSession // founder: forwarded joins in progress, by ID
	ln       net.Listener            // member: accepting joins for signer until
	signer   string
	until    time.Time
}

type joinSession struct {
	c    net.Conn // our end; the other is served by pki.ServeJoin
	stop func()
}

type joinErr struct{ code, msg string }

func (e joinErr) Error() string     { return e.msg }
func (e joinErr) ErrorCode() string { return e.code }

func (d *Daemon) joinRPC(_ context.Context, kind string, body []byte) ([]byte, error) {
	if kind == meshproto.KindJoinOpen {
		var q meshproto.JoinOpen
		if err := json.Unmarshal(body, &q); err != nil || !entity.ValidMachine(q.Signer) || q.TTL <= 0 {
			return nil, joinErr{"bad_request", "join_open: bad request"}
		}
		if err := d.openJoinFor(q.Signer, min(time.Duration(q.TTL)*time.Second, maxJoinTTL)); err != nil {
			return nil, joinErr{"refused", err.Error()}
		}
		return []byte("{}"), nil
	}
	var q meshproto.JoinData
	if err := json.Unmarshal(body, &q); err != nil || len(q.ID) != 32 {
		return nil, joinErr{"bad_request", kind + ": bad request"}
	}
	s, err := d.joinSession(q.ID, kind == meshproto.KindJoinUp)
	if err != nil {
		return nil, err
	}
	var out meshproto.JoinData
	if kind == meshproto.KindJoinUp {
		if len(q.Data) > 0 {
			if _, err := s.c.Write(q.Data); err != nil {
				out.EOF = true
			}
		}
		if q.EOF {
			s.stop()
		}
	} else {
		buf := make([]byte, joinChunk)
		_ = s.c.SetReadDeadline(time.Now().Add(joinPoll))
		n, err := s.c.Read(buf)
		out.Data = buf[:n]
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			out.EOF = true
			s.stop()
		}
	}
	return json.Marshal(out)
}

// joinSession is the founder's end of the forwarded join id, started when create is set.
func (d *Daemon) joinSession(id string, create bool) (*joinSession, error) {
	d.joins.mu.Lock()
	defer d.joins.mu.Unlock()
	if s := d.joins.sessions[id]; s != nil {
		return s, nil
	}
	switch {
	case d.signer == nil:
		return nil, joinErr{"not_signer", "this machine does not hold the mesh CA key"}
	case !create:
		return nil, joinErr{"not_found", "no such join"}
	case len(d.joins.sessions) >= joinConcurrency:
		return nil, joinErr{"busy", "too many joins at once"}
	}
	ours, theirs := net.Pipe()
	s := &joinSession{c: ours}
	s.stop = sync.OnceFunc(func() {
		ours.Close()
		d.joins.mu.Lock()
		delete(d.joins.sessions, id)
		d.joins.mu.Unlock()
	})
	time.AfterFunc(joinForwardTime, s.stop)
	context.AfterFunc(d.ctx, s.stop) // shutdown does not wait for a joiner
	if d.joins.sessions == nil {
		d.joins.sessions = map[string]*joinSession{}
	}
	d.joins.sessions[id] = s
	signer := d.signer
	d.goRun(func() {
		defer theirs.Close()
		_ = theirs.SetDeadline(time.Now().Add(joinForwardTime))
		t := tls.Server(theirs, signer.JoinServerTLS())
		if err := signer.ServeJoin(t); err != nil {
			d.log.Debug("forwarded join", "err", err)
		}
		t.Close()
	})
	return s, nil
}

// openJoinFor accepts joins for signer on this machine's join port for ttl; asked again, it extends that.
func (d *Daemon) openJoinFor(signer string, ttl time.Duration) error {
	if d.signer != nil {
		return errors.New("this machine holds the CA itself")
	}
	if d.Mesh.OutboundOnly() || d.Mesh.ListenAddr() == "" {
		return errors.New("this machine is outbound-only: joiners cannot dial it either")
	}
	d.joins.mu.Lock()
	defer d.joins.mu.Unlock()
	until := time.Now().Add(ttl)
	if d.joins.ln != nil {
		if d.joins.signer != signer {
			return fmt.Errorf("this machine already accepts joins for %s", d.joins.signer)
		}
		if until.After(d.joins.until) {
			d.joins.until = until
		}
		return nil
	}
	addr, err := JoinAddr(d.Mesh.ListenAddr())
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	d.joins.ln, d.joins.signer, d.joins.until = ln, signer, until
	d.log.Info("accepting joins for another machine", "signer", signer, "addr", addr, "until", until.UTC().Format(time.RFC3339))
	d.goRun(func() { d.closeJoinAtDeadline(ln) })
	d.goRun(func() { d.forwardJoins(ln, signer) })
	return nil
}

func (d *Daemon) closeJoinAtDeadline(ln net.Listener) {
	defer ln.Close()
	for {
		d.joins.mu.Lock()
		left := time.Until(d.joins.until)
		if left <= 0 {
			d.joins.ln = nil
			d.joins.mu.Unlock()
			return
		}
		d.joins.mu.Unlock()
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(left):
		}
	}
}

func (d *Daemon) forwardJoins(ln net.Listener, signer string) {
	sem := make(chan struct{}, joinConcurrency)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close() // a token's joiner simply tries again
			continue
		}
		d.goRun(func() {
			defer func() { <-sem }()
			if err := d.forwardJoin(c, signer); err != nil {
				d.log.Info("a join could not be forwarded", "signer", signer, "err", err)
			}
		})
	}
}

// forwardJoin carries one connection. Each direction has one call under way at a time, which keeps its bytes in order.
func (d *Daemon) forwardJoin(c net.Conn, signer string) error {
	ctx, cancel := context.WithTimeout(d.ctx, joinForwardTime)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	defer c.Close()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	id := hex.EncodeToString(raw[:])
	call := func(ctx context.Context, kind string, data []byte, eof bool) (meshproto.JoinData, error) {
		var out meshproto.JoinData
		b, _ := json.Marshal(meshproto.JoinData{ID: id, Data: data, EOF: eof})
		rk, rep, err := d.Mesh.Call(ctx, signer, kind, b)
		if err != nil {
			return out, err
		}
		if rk == meshproto.KindError {
			var e meshproto.ErrorBody
			_ = json.Unmarshal(rep, &e)
			return out, fmt.Errorf("%s: %s", e.Code, e.Message)
		}
		return out, json.Unmarshal(rep, &out)
	}
	buf := make([]byte, joinChunk)
	n, err := c.Read(buf) // nothing is asked of the founder for a client that says nothing
	if err != nil {
		return nil
	}
	if _, err := call(ctx, meshproto.KindJoinUp, buf[:n], false); err != nil {
		return err
	}
	d.goRun(func() {
		for {
			n, err := c.Read(buf)
			if err != nil {
				return // the joiner hung up, or the answer is complete and we closed
			}
			if r, err := call(ctx, meshproto.KindJoinUp, buf[:n], false); err != nil || r.EOF {
				return
			}
		}
	})
	for {
		r, err := call(ctx, meshproto.KindJoinDown, nil, false)
		if err != nil {
			return err
		}
		if len(r.Data) > 0 {
			if _, err := c.Write(r.Data); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				_, _ = call(ctx, meshproto.KindJoinUp, nil, true) // the joiner is gone: free the founder's end
				return nil
			}
		}
		if r.EOF {
			return nil
		}
	}
}

// JoinAtReply answers the "join_at" admin op.
type JoinAtReply struct {
	OpError
	Addr string `json:"addr,omitempty"` // the member's mesh address
}

// joinAt asks member to accept joins on this machine's behalf.
func (d *Daemon) joinAt(ctx context.Context, member string, ttl time.Duration) JoinAtReply {
	fail := func(code, msg string) JoinAtReply { return JoinAtReply{OpError: OpError{Code: code, Error: msg}} }
	if d.Mesh == nil || d.signer == nil {
		return fail("not_signer", "this machine does not hold the mesh CA key")
	}
	b, _ := json.Marshal(meshproto.JoinOpen{Signer: d.cfg.Machine, TTL: int(ttl.Seconds())})
	kind, rep, err := d.Mesh.Call(ctx, member, meshproto.KindJoinOpen, b)
	if err != nil {
		if rpc.IsNotSent(err) {
			return fail("unreachable", "no path to "+member)
		}
		return fail("unreachable", err.Error())
	}
	if kind == meshproto.KindError {
		var e meshproto.ErrorBody
		_ = json.Unmarshal(rep, &e)
		return fail(e.Code, member+": "+e.Message)
	}
	return JoinAtReply{Addr: d.Mesh.AddrOf(member)}
}
