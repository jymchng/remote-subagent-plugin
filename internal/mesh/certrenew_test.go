package mesh

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// gamma has no link to the signer (alpha), only to beta, which passes its request on.
func TestRenewalThroughANeighbour(t *testing.T) {
	a, b, g := chain(t)
	a.m.cfg.SignRenewal = func(req []byte) ([]byte, error) {
		if string(req) == "bad" {
			return nil, errors.New("not due yet")
		}
		return append([]byte("signed:"), req...), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, n := range []*node{b, g} {
		got, err := n.m.RenewCert(ctx, []byte("req-"+n.name))
		if err != nil || string(got) != "signed:req-"+n.name {
			t.Fatalf("%s: %q %v", n.name, got, err)
		}
		if _, err := n.m.RenewCert(ctx, []byte("bad")); err == nil || !strings.Contains(err.Error(), "not due yet") {
			t.Fatalf("%s: the signer's reason must reach the machine: %v", n.name, err)
		}
	}
}

func TestRenewalWithoutASigner(t *testing.T) {
	_, _, b := pair(t)
	if _, err := b.m.RenewCert(context.Background(), []byte("x")); !errors.Is(err, ErrNoSigner) {
		t.Fatalf("got %v", err)
	}
}
