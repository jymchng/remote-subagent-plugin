package spool

import (
	"bytes"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// FuzzDecodeRecord: the spool's stored record (what a truncated or corrupted segment hands back on
// replay) never panics the decoder, and whatever decodes re-encodes to the same bytes.
func FuzzDecodeRecord(f *testing.F) {
	m := Message{MsgID: "0190a1b2-0000-7000-8000-000000000001", From: "m1/aaaaaaaa", Seq: 7, Hops: 1,
		Line: []byte(`{"msgV":1,"type":"user"}`), Enqueued: time.Unix(1700000000, 5)}
	good := encode(&m)
	f.Add(good)
	f.Add(good[:25])
	f.Add(good[:30])
	f.Add([]byte{})
	f.Add([]byte{1})
	f.Add(append([]byte{2}, good[1:]...))
	f.Add(append(append([]byte{}, good[:21]...), 0xff, 0xff, 0xff, 0xff))
	f.Fuzz(func(t *testing.T, v []byte) {
		got, err := decode("m2/bbbbbbbb", v)
		if err != nil {
			return
		}
		if got.Dest != "m2/bbbbbbbb" {
			t.Fatalf("dest %q", got.Dest)
		}
		if back := encode(&got); !bytes.Equal(back, v) {
			t.Fatalf("re-encode differs:\n %x\n %x", v, back)
		}
	})
}

// FuzzEncodeRecord: every message Append accepts round-trips through the stored form.
func FuzzEncodeRecord(f *testing.F) {
	f.Add("id-1", "m1/aaaaaaaa", []byte("line"), uint64(1), 0, int64(0))
	f.Add("", "", []byte{}, uint64(0), -1, int64(-1))
	f.Add("\x00", "m1/\x00", []byte("\n"), ^uint64(0), 1<<31, int64(1)<<62)
	f.Fuzz(func(t *testing.T, id, from string, line []byte, seq uint64, hops int, ns int64) {
		if id == "" || from == "" || len(id) > 0xffff || len(from) > 0xffff || hops < 0 || hops > 1<<31-1 {
			return // Append refuses these (ErrBadMessage) or never produces them
		}
		m := Message{MsgID: id, From: entity.ID(from), Seq: seq, Hops: hops, Line: line, Enqueued: time.Unix(0, ns)}
		got, err := decode("d", encode(&m))
		if err != nil {
			t.Fatal(err)
		}
		if got.MsgID != id || got.From != m.From || got.Seq != seq || got.Hops != hops || !bytes.Equal(got.Line, line) || !got.Enqueued.Equal(m.Enqueued) {
			t.Fatalf("round trip: %+v -> %+v", m, got)
		}
	})
}
