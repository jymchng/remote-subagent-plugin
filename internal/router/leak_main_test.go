package router

import (
	"os"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/leakcheck"
)

// Every test of the package runs, then no goroutine any of them started may still be running
// (P19-R8).
func TestMain(m *testing.M) { os.Exit(leakcheck.Main(m)) }
