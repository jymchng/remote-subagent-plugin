package agent

import (
	"context"
	"net"
	"os/exec"
	"reflect"
	"testing"
)

func TestLsofListeners(t *testing.T) {
	out := "p12\nf7\nn127.0.0.1:4096\nf8\nn127.0.0.1:4096\np13\nf3\nn*:5000\nf4\nn[::1]:5001\nf5\nn10.0.0.1:5002\n"
	if got := lsofListeners([]byte(out)); !reflect.DeepEqual(got, []listener{{12, 4096}, {13, 5000}}) {
		t.Errorf("%v", got)
	}
}

// Whoever has the port after an OpenCode of the user has ended gets neither its password nor its messages.
func TestPortOfAnEndedOpenCode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hit := make(chan struct{}, 9)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hit <- struct{}{}
			c.Close()
		}
	}()
	p := exec.Command("true")
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
	o := New("opencode", Host{}, "")
	s := &Session{ID: "x", PID: p.Process.Pid, Began: "Wed Dec 23 10:00:00 2026", Addr: "http://" + ln.Addr().String(), login: [2]string{"", "secret"}}
	if _, err := o.Deliver(context.Background(), s, Message{Text: "x"}); err == nil {
		t.Error("delivered")
	}
	if len(hit) != 0 {
		t.Error("it was called")
	}
}
