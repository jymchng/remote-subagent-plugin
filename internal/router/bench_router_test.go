package router

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// BenchmarkShardIndex is the shard choice for a destination (FNV-1a over the entity ID).
// Hot path: 0 allocs/op.
func BenchmarkShardIndex(b *testing.B) {
	id := entity.ID("machine-01/0a1b2c3d")
	b.ReportAllocs()
	n := 0
	for i := 0; i < b.N; i++ {
		n += shardIndex(id, 32)
	}
	_ = n
}

// BenchmarkShardDispatch is P19-R1 "router shard dispatch": a rewritten line handed to the
// shard that owns the destination, delivered by the shard goroutine (the dial is replaced by
// a connection that discards) and answered. It is the pipelined Submit path minus parsing:
// one job per message is its only allocation.
func BenchmarkShardDispatch(b *testing.B) {
	e := newEnv(b, func(c *Config) {
		c.Dial = func(context.Context, string) (net.Conn, error) { return nopConn{}, nil }
	})
	var ds []entity.Entity
	for _, s := range []string{"aaaaaaaa", "bbbbbbbb", "cccccccc", "dddddddd"} {
		ds = append(ds, e.add(b, s, nil))
	}
	wire := []byte(`{"msgV":1,"type":"user","from":"uds:/x","message":{"role":"user","content":"hi"}}` + "\n")
	ctx := context.Background()
	var wg sync.WaitGroup
	done := func(Result) { wg.Done() }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wg.Add(1)
		e.r.dispatchNow(ctx, ds[i&3], wire, Result{}, false, done)
		if i&255 == 255 {
			wg.Wait() // keep the shard queues from filling
		}
	}
	wg.Wait()
}
