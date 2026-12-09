package version

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	s := String()
	if !strings.HasPrefix(s, "rsap ") || !strings.Contains(s, "proto 2-2") {
		t.Fatalf("unexpected version string %q", s)
	}
}
