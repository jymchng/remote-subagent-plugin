package lazyre

import (
	"sync"
	"testing"
)

func TestLazyCompilesOnceAndMatches(t *testing.T) {
	r := New(`^a(\d+)$`)
	if r.re != nil {
		t.Fatal("compiled before first use")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.MatchString("a1") }()
	}
	wg.Wait()
	if !r.MatchString("a12") || r.MatchString("b") || r.FindStringSubmatch("a7")[1] != "7" {
		t.Fatal("bad match")
	}
	if r.ReplaceAllString("a5", "x") != "x" || r.FindString("a3") != "a3" {
		t.Fatal("bad replace/find")
	}
}

func TestCompileAllFindsABadPattern(t *testing.T) {
	if err := CompileAll(); err != nil {
		t.Fatal(err)
	}
	New(`(`)
	if CompileAll() == nil {
		t.Fatal("a bad pattern was not reported")
	}
	mu.Lock()
	all = all[:len(all)-1]
	mu.Unlock()
}
