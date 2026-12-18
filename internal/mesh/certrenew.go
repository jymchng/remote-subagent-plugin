package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// Certificate renewal over the links (PRD-04 P04-R5). The mesh only carries the request: it proves
// itself (pki/renew.go), so it may pass through a machine that is not the signer. A machine with no
// link to the signer asks its neighbours, and each asks its own neighbours, once.

const renewCallTimeout = 10 * time.Second

// ErrNoSigner is returned by RenewCert when no linked machine could reach the signer.
var ErrNoSigner = errors.New("mesh: no linked machine can reach the machine that signs certificates")

// RenewCert sends a renewal request (pki.Identity.RenewRequest) to the signer, directly or through
// a neighbour, and returns the signer's answer.
func (m *Mesh) RenewCert(ctx context.Context, req []byte) ([]byte, error) {
	return m.renewVia(ctx, req, "", false)
}

func (m *Mesh) renewVia(ctx context.Context, req []byte, except string, relayed bool) ([]byte, error) {
	body, err := json.Marshal(meshproto.CertRenew{Req: req, Relayed: relayed})
	if err != nil {
		return nil, err
	}
	var refused error
	for _, p := range m.Peers() {
		c := m.connTo(p)
		if p == except || c == nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, renewCallTimeout)
		kind, rep, err := c.Call(cctx, meshproto.ClassRPC, meshproto.KindCertRenew, body)
		cancel()
		if err == nil && kind != meshproto.KindError {
			return rep, nil
		}
		var eb meshproto.ErrorBody
		if kind == meshproto.KindError && json.Unmarshal(rep, &eb) == nil && eb.Code == "renew_rejected" {
			refused = errors.New(eb.Message) // the signer itself said no: worth more than "no signer"
		}
	}
	if refused != nil {
		return nil, refused
	}
	return nil, ErrNoSigner
}

func (m *Mesh) handleCertRenew(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var q meshproto.CertRenew
		if err := json.Unmarshal(body, &q); err != nil {
			return nil, coded("bad_request", "cert_renew: "+err.Error())
		}
		if m.cfg.SignRenewal != nil {
			rep, err := m.cfg.SignRenewal(q.Req)
			if err != nil {
				m.log.Warn("certificate renewal refused", "via", peer, "err", err)
				return nil, coded("renew_rejected", err.Error())
			}
			return rep, nil
		}
		if q.Relayed {
			return nil, coded("not_signer", ErrNoSigner.Error())
		}
		rep, err := m.renewVia(ctx, q.Req, peer, true)
		if errors.Is(err, ErrNoSigner) {
			return nil, coded("not_signer", err.Error())
		}
		if err != nil {
			return nil, coded("renew_rejected", err.Error())
		}
		return rep, nil
	}
}

// AnnounceRegistry re-sends this machine's registry frame. After a renewal the copies other machines
// hold for relaying must carry the new certificate: the old one stops verifying when it expires.
func (m *Mesh) AnnounceRegistry() { m.broadcastRegistry() }
