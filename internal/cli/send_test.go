package cli

import (
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

func TestSendSaysWhy(t *testing.T) {
	for want, r := range map[string]daemon.SendReply{
		"a terminal is attached": {Result: "unreachable", Detail: "a terminal is attached"},
		"no session matches":     {Result: "unknown_destination", Error: "no session matches", Detail: "x"},
		"":                       {Result: "delivered", Detail: "after wake"},
	} {
		if got := whyNotSent(r); got != want {
			t.Errorf("%+v: %q", r, got)
		}
	}
}
