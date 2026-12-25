package meshproto

import (
	"encoding/binary"
	"errors"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// The binary form of a delivery batch (PRD-39). It says what deliver_batch says, without JSON: a line
// is itself JSON, and as a []byte field of a JSON body it was encoded as base64 and scanned again.
//
//	request: u8 version | uvarint n | n x ( msg_id | from | to | trace | uvarint seq | uvarint hops | line )
//	reply:   u8 version | uvarint n | n x ( u8 code | for codeOther: u8 dup | result | detail )
//
// A string is a uvarint length and its bytes. Origin is not sent: a batch only ever carries messages of
// the machine at the other end of the link.
const deliverBinVersion = 1

// maxDeliverBin bounds the messages of one batch. A sender puts far fewer in one (mesh.batchMax).
const maxDeliverBin = 1 << 16

const (
	codeDelivered = iota
	codeDuplicate // delivered before
	codeOther
)

var errDeliverBin = errors.New("malformed binary delivery batch")

// AppendDeliverBinHeader starts a request for n messages; n AppendDeliverBin calls follow.
func AppendDeliverBinHeader(b []byte, n int) []byte {
	return binary.AppendUvarint(append(b, deliverBinVersion), uint64(n))
}

// AppendDeliverBin appends one message. trace is its trace ID, "" when there is none.
func AppendDeliverBin(b []byte, d *Deliver, trace string) []byte {
	b = appendStr(b, d.MsgID)
	b = appendStr(b, string(d.From))
	b = appendStr(b, string(d.To))
	b = appendStr(b, trace)
	b = binary.AppendUvarint(b, d.Seq)
	b = binary.AppendUvarint(b, uint64(d.Hops))
	b = binary.AppendUvarint(b, uint64(len(d.Line)))
	return append(b, d.Line...)
}

func appendStr(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// binReader reads a body from the front; bad is set by the first field that is not there.
type binReader struct {
	b   []byte
	bad bool
}

func (r *binReader) uvarint() uint64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.bad, r.b = true, nil
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *binReader) byte() byte {
	if len(r.b) == 0 {
		r.bad = true
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

func (r *binReader) bytes() []byte {
	n := r.uvarint()
	if n > uint64(len(r.b)) {
		r.bad, r.b = true, nil
		return nil
	}
	v := r.b[:n:n]
	r.b = r.b[n:]
	return v
}

// count reads the header and returns how many items follow, each of at least min bytes.
func (r *binReader) count(min int) int {
	if r.byte() != deliverBinVersion {
		r.bad = true
	}
	n := r.uvarint()
	if r.bad || n > maxDeliverBin || n > uint64(len(r.b)/min) {
		r.bad = true
		return 0
	}
	return int(n)
}

// ParseDeliverBin calls start with the number of messages and then each for every one. The lines alias
// body, which must not change while they are in use.
func ParseDeliverBin(body []byte, start func(n int), each func(d Deliver, trace string)) error {
	r := binReader{b: body}
	n := r.count(7)
	if r.bad {
		return errDeliverBin
	}
	start(n)
	for i := 0; i < n; i++ {
		// One string for the four names: one allocation, which does not keep the whole body alive.
		id, from, to, trace := r.bytes(), r.bytes(), r.bytes(), r.bytes()
		seq, hops, line := r.uvarint(), r.uvarint(), r.bytes()
		if r.bad || hops > 1<<20 {
			return errDeliverBin
		}
		all := make([]byte, 0, len(id)+len(from)+len(to)+len(trace))
		s := string(append(append(append(append(all, id...), from...), to...), trace...))
		a, b, c := len(id), len(id)+len(from), len(id)+len(from)+len(to)
		each(Deliver{MsgID: s[:a], From: entity.ID(s[a:b]), To: entity.ID(s[b:c]), Seq: seq, Hops: int(hops), Line: line}, s[c:])
	}
	if len(r.b) != 0 {
		return errDeliverBin
	}
	return nil
}

// EncodeDeliverBinReply is the binary DeliverBatchReply.
func EncodeDeliverBinReply(results []DeliverReply) []byte {
	b := binary.AppendUvarint(append(make([]byte, 0, 4+len(results)), deliverBinVersion), uint64(len(results)))
	for _, r := range results {
		if r.Result == "delivered" && r.Detail == "" {
			if r.Dup {
				b = append(b, codeDuplicate)
			} else {
				b = append(b, codeDelivered)
			}
			continue
		}
		dup := byte(0)
		if r.Dup {
			dup = 1
		}
		b = appendStr(appendStr(append(b, codeOther, dup), r.Result), r.Detail)
	}
	return b
}

// DecodeDeliverBinReply reads EncodeDeliverBinReply's result.
func DecodeDeliverBinReply(body []byte) ([]DeliverReply, error) {
	r := binReader{b: body}
	n := r.count(1)
	if r.bad {
		return nil, errDeliverBin
	}
	out := make([]DeliverReply, n)
	for i := range out {
		switch r.byte() {
		case codeDelivered:
			out[i].Result = "delivered"
		case codeDuplicate:
			out[i] = DeliverReply{Result: "delivered", Dup: true}
		case codeOther:
			out[i] = DeliverReply{Dup: r.byte() == 1, Result: string(r.bytes()), Detail: string(r.bytes())}
		default:
			r.bad = true
		}
		if r.bad {
			return nil, errDeliverBin
		}
	}
	if len(r.b) != 0 {
		return nil, errDeliverBin
	}
	return out, nil
}
