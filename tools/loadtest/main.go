// Command loadtest is the RSAP mesh load test (PRD-19 P19-R3, R4, R7).
//
//	go build -o lt ./tools/loadtest
//	./lt run -machines 5 -sessions 200 -scenarios idle,fanin,chatter,spawn,churn,partition \
//	    -rate 2000 -seconds 30 -rtt 2ms -jitter 1ms -loss 0.01 -out results/
//
// It starts N real daemons (internal/daemon, one process each, `loadtest daemon`), joins them
// into one mesh with the real `rsap mesh init|token|join` code, and gives every machine a
// session host (`claude loadtest-host`) that plays S Claude Code sessions as threads, with a
// messaging socket each. The same binary, run as "claude", is the stub `claude` the daemons
// spawn. Mesh links go through an in-process network shaper (RTT, jitter, loss, bandwidth,
// partitions). Results go to <out>/results.json and a Markdown table on stdout; every daemon
// writes CPU, heap, mutex, block and goroutine profiles to <out>/profiles at the end.
//
// Scenarios (PRD-19): fanin (every host sends to one session), chatter (all pairs, random
// remote destinations), spawn (spawn storm through the admin socket), churn (machines leave
// and rejoin under load), partition (split in two halves under load, then heal), plus idle
// (S10 footprint) and startup (S11 start to ready).
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jymchng/remote-subagent-plugin/internal/cli"
)

func newFlags(name string) *flag.FlagSet {
	return flag.NewFlagSet(name, flag.ContinueOnError)
}

func main() {
	if filepath.Base(os.Args[0]) == "claude" {
		if len(os.Args) > 1 && os.Args[1] == "loadtest-host" {
			err := runHost(os.Args[2:]) // serves until its listener fails
			fmt.Fprintln(os.Stderr, "session host:", err)
			os.Exit(1)
		}
		os.Exit(runStub(os.Args[1:]))
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: loadtest run|daemon|report|benchgate|rsap ... (see the package comment)")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = runOrchestrator(os.Args[2:])
	case "daemon":
		err = runDaemon(os.Args[2:])
	case "report":
		err = runReport(os.Args[2:])
	case "benchgate":
		err = runBenchGate(os.Args[2:])
	case "rsap": // the real CLI, for mesh init/token/join
		os.Exit(cli.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(1)
	}
}
