// Command rsap is the RSAP v2 binary: daemon, operator CLI and command-hook client (PRD-16).
// W1 provides: serve, up, down, status, ls, send, hook, version. Mesh commands arrive in W2.
package main

import (
	"fmt"
	"os"

	"github.com/jymchng/remote-subagent-plugin/internal/cli"
	"github.com/jymchng/remote-subagent-plugin/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version.String())
		return
	}
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
