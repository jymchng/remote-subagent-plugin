package meshproto

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestClasses(t *testing.T) {
	want := []string{"ctrl", "reg", "msg", "rpc", "bulk"}
	if int(NumClasses) != len(want) {
		t.Fatalf("%d classes, want %d", NumClasses, len(want))
	}
	for c, name := range want { // the numbers are on the wire, and the names are label values of the metrics
		if got := Class(c).String(); got != name {
			t.Errorf("class %d is %q, want %q", c, got, name)
		}
	}
	if got := NumClasses.String(); got != "unknown" {
		t.Errorf("a class of a newer version is %q", got)
	}
	if ClassOf(KindWorkspace) != ClassBulk || ClassOf("spawn") != ClassRPC || ClassOf("a kind of a newer version") != ClassRPC {
		t.Error("only workspace transfers are bulk: anything else must not wait behind them")
	}
}

// Every field that decides where a message goes, and what it says, is under the signature.
func TestSignedBytes(t *testing.T) {
	d := Deliver{MsgID: "m", Seq: 1, From: "a/1", To: "b/2", Line: []byte("hi"), Origin: "a"}
	base := d.SignedBytes()
	if !bytes.HasPrefix(base, []byte("rsap-deliver/1\n")) {
		t.Errorf("no context prefix: %q", base)
	}
	if !bytes.Equal(base, d.SignedBytes()) {
		t.Error("two calls differ")
	}
	for name, change := range map[string]func(*Deliver){
		"msg_id": func(d *Deliver) { d.MsgID = "n" }, "seq": func(d *Deliver) { d.Seq = 2 }, "from": func(d *Deliver) { d.From = "a/2" },
		"to": func(d *Deliver) { d.To = "b/1" }, "line": func(d *Deliver) { d.Line = []byte("ho") }, "origin": func(d *Deliver) { d.Origin = "c" },
	} {
		x := d
		change(&x)
		if bytes.Equal(x.SignedBytes(), base) {
			t.Errorf("%s can be changed under the same signature", name)
		}
	}
	// the receiver signs what it decoded: the bytes survive the wire
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back Deliver
	if err := json.Unmarshal(b, &back); err != nil || !bytes.Equal(back.SignedBytes(), base) {
		t.Errorf("after the wire: %q %v", back.SignedBytes(), err)
	}
}
