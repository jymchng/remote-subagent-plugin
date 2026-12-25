package meshproto

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

type traced struct {
	D     Deliver
	Trace string
}

func encodeBin(ds []traced) []byte {
	b := AppendDeliverBinHeader(nil, len(ds))
	for i := range ds {
		b = AppendDeliverBin(b, &ds[i].D, ds[i].Trace)
	}
	return b
}

func parseBin(b []byte) (out []traced, err error) {
	err = ParseDeliverBin(b, func(n int) { out = make([]traced, 0, n) }, func(d Deliver, tr string) { out = append(out, traced{d, tr}) })
	return
}

func TestDeliverBinRoundTrip(t *testing.T) {
	in := []traced{
		{Deliver{MsgID: "m1", Seq: 7, From: "a/1", To: "b/2", Hops: 3, Line: []byte(`{"x":"\u003c"}`)}, "trace"},
		{Deliver{MsgID: "m2", Seq: 1 << 60, From: "a/1", To: "b/3", Line: bytes.Repeat([]byte("y"), 70000)}, ""},
		{Deliver{Line: []byte{}}, ""},
	}
	b := encodeBin(in)
	out, err := parseBin(b)
	if err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("%v\n%.200v", err, out)
	}
	if none, err := parseBin(encodeBin(nil)); err != nil || len(none) != 0 {
		t.Fatal(none, err)
	}
	b = encodeBin(in[:1])
	for i := range b { // every truncation is an error, and so is a byte too many
		if _, err := parseBin(b[:i]); err == nil {
			t.Errorf("the first %d bytes were taken", i)
		}
	}
	if _, err := parseBin(append(b, 0)); err == nil {
		t.Error("a trailing byte was taken")
	}
	b[0]++
	if _, err := parseBin(b); err == nil {
		t.Error("another version was taken")
	}
	// A count far beyond the body must not allocate for it.
	if _, err := parseBin(AppendDeliverBinHeader(nil, 1<<40)); err == nil {
		t.Error("an impossible count was taken")
	}
}

func TestDeliverBinReplyRoundTrip(t *testing.T) {
	in := []DeliverReply{{Result: "delivered"}, {Result: "delivered", Dup: true}, {Result: "unreachable", Detail: "why"},
		{Result: "delivered", Detail: "after wake"}, {Result: "moved", Detail: "c/1", Dup: true}, {Result: strings.Repeat("r", 300)}}
	b := EncodeDeliverBinReply(in)
	out, err := DecodeDeliverBinReply(b)
	if err != nil || !reflect.DeepEqual(in, out) {
		t.Fatal(err, out)
	}
	for i := range b {
		if _, err := DecodeDeliverBinReply(b[:i]); err == nil {
			t.Errorf("the first %d bytes were taken", i)
		}
	}
	for _, bad := range [][]byte{append(b, 0), {deliverBinVersion, 1, 9}, {2, 0}} {
		if _, err := DecodeDeliverBinReply(bad); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
}

// What parses must encode to something that parses to the same; nothing may panic.
func FuzzDeliverBin(f *testing.F) {
	f.Add(encodeBin([]traced{{Deliver{MsgID: "m", From: "a/1", To: "b/2", Line: []byte("l")}, "t"}}))
	f.Add(EncodeDeliverBinReply([]DeliverReply{{Result: "delivered"}, {Result: "x", Detail: "y"}}))
	f.Add([]byte{1, 0xff, 0xff, 0xff, 0xff, 0x0f})
	f.Fuzz(func(t *testing.T, b []byte) {
		if in, err := parseBin(b); err == nil {
			if out, err := parseBin(encodeBin(in)); err != nil || !reflect.DeepEqual(in, out) {
				t.Fatal(err)
			}
		}
		if in, err := DecodeDeliverBinReply(b); err == nil {
			if out, err := DecodeDeliverBinReply(EncodeDeliverBinReply(in)); err != nil || !reflect.DeepEqual(in, out) {
				t.Fatal(err)
			}
		}
	})
}

// BenchmarkDeliverBin is one message there and back: encoded by the origin, parsed by the owner.
func BenchmarkDeliverBin(b *testing.B) {
	d := Deliver{MsgID: "0197f000-0000-7000-8000-000000000001", Seq: 1, From: "m00/00000001", To: "m01/01000001",
		Line: bytes.Repeat([]byte("x"), 400)}
	buf := make([]byte, 0, 1024)
	var got entity.ID
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf = AppendDeliverBin(AppendDeliverBinHeader(buf[:0], 1), &d, "0123456789abcdef")
		if err := ParseDeliverBin(buf, func(int) {}, func(d Deliver, _ string) { got = d.To }); err != nil {
			b.Fatal(err)
		}
	}
	_ = got
}
