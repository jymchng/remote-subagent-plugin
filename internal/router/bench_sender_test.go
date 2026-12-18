package router

import (
	"fmt"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// BenchmarkSenderFirstMessage10k is the sender lookup for a session's first message on a
// machine whose registry holds 10,000 sessions: every call is for a sender the path cache has
// not seen yet (S4 scale: thousands of sessions, each sending for the first time).
func BenchmarkSenderFirstMessage10k(b *testing.B) {
	e := newEnv(b, nil)
	const n = 10000
	paths := make([]string, n)
	for i := 0; i < n; i++ {
		en := e.add(b, fmt.Sprintf("%08x", i+1), nil)
		paths[i] = "uds:" + en.Socket
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%n == 0 && i > 0 {
			b.StopTimer()
			e.r.idxMu.Lock()
			e.r.idx = map[string]entity.ID{} // every round starts cold
			e.r.idxMu.Unlock()
			b.StartTimer()
		}
		if _, code, _ := e.r.senderFor(paths[(i*7919)%n]); code != "" {
			b.Fatal(code)
		}
	}
}
