package spool

import (
	"fmt"
	"testing"
)

// BenchmarkPending is what a delivery worker reads for one batch.
func BenchmarkPending(b *testing.B) {
	s := open(b, tmpDir(b), opts())
	defer s.Close()
	for i := 0; i < 32; i++ {
		if _, err := s.Append(msg(fmt.Sprint("m", i), fA, dA)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(s.Pending(dA, 256)) != 32 {
			b.Fatal("messages missing")
		}
	}
}

// BenchmarkDelivered asks the duplicate filter about a batch of 32 new messages, with 10,000 recorded.
func BenchmarkDelivered(b *testing.B) {
	d := openDedup(b, tmpDir(b), DedupOptions{})
	defer d.Close()
	old := make([]string, 10000)
	for i := range old {
		old[i] = fmt.Sprint("old", i)
	}
	if err := d.DoneMany("a", old); err != nil {
		b.Fatal(err)
	}
	d.scan(nil) // the filter is there
	ids := make([]string, 32)
	for i := range ids {
		ids[i] = fmt.Sprint("new", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := d.Delivered("a", ids); err != nil {
			b.Fatal(err)
		}
	}
}
