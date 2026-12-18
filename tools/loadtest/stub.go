package main

// The stub `claude` (P19-R3): the load test's binary, run under the name "claude". It does
// what internal/spawn needs and nothing more:
//
//	claude --version                 prints a version in the tested range
//	claude --bg [flags] PROMPT       asks the machine's session host for a new session, prints
//	                                 "backgrounded · <8-hex id>" (the host has written the
//	                                 session file before it answers)
//	claude agents --json [--all]     prints [] (the session files are enough)
//	claude stop|rm ID                succeeds (the load test never stops a session)
//
// The session host's control socket comes from LOADTEST_CTL, which the daemon inherits from
// the process that starts it.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"time"
)

func runStub(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-v") {
		fmt.Println("2.1.339 (Claude Code)")
		return 0
	}
	for _, a := range args {
		if a == "--bg" {
			return stubBG()
		}
	}
	if len(args) > 0 {
		switch args[0] {
		case "agents":
			fmt.Println("[]")
			return 0
		case "stop", "rm":
			return 0
		}
	}
	fmt.Fprintln(os.Stderr, "stub claude: unsupported:", args)
	return 2
}

func stubBG() int {
	ctl := os.Getenv("LOADTEST_CTL")
	c, err := net.DialTimeout("unix", ctl, 10*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "stub claude: session host:", err)
		return 1
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write([]byte(`{"op":"spawn"}` + "\n")); err != nil {
		fmt.Fprintln(os.Stderr, "stub claude:", err)
		return 1
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		fmt.Fprintln(os.Stderr, "stub claude:", err)
		return 1
	}
	var r ctlResp
	if err := json.Unmarshal(line, &r); err != nil || r.Error != "" || r.Short == "" {
		fmt.Fprintln(os.Stderr, "stub claude: spawn failed:", r.Error, err)
		return 1
	}
	fmt.Printf("backgrounded \u00b7 %s\n", r.Short)
	return 0
}
