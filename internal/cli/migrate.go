package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/migrate"
)

// cmdMigrate is `rsap migrate [--dry-run] [--rollback] [--name MACHINE] [--yes]`
// (PRD-21 P21-R5 to R7). It never starts or stops a daemon or a session.
func cmdMigrate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dry := fs.Bool("dry-run", false, "print what would be backed up, written and run; change nothing")
	back := fs.Bool("rollback", false, "restore the v1 files from backup-v1/ and remove what migrate created")
	name := fs.String("name", "", "this machine's mesh name (default: RSAP_MACHINE or the hostname)")
	listen := fs.String("listen", "", "host:port the founder accepts mesh links on (default 0.0.0.0:7777)")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	fs.BoolVar(yes, "y", false, "same as --yes")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 0 {
		fmt.Fprintln(stderr, "usage: rsap migrate [--dry-run] [--rollback] [--name MACHINE] [--listen HOST:PORT] [--yes]")
		return ExitUsage
	}
	machine := *name
	if machine == "" {
		machine = MachineName()
	}
	opts := migrate.Options{
		Home: Home(), Machine: machine, Listen: *listen,
		DryRun: *dry, Rollback: *back, Out: stdout,
	}
	if !*dry && !*yes {
		opts.Confirm = func() error {
			if !isTerminal(os.Stdin) {
				return &migrate.Error{Code: ExitAuth, Msg: "this changes files in " + Home() + " and needs confirmation: run it on a terminal, pass --yes, or look first with --dry-run"}
			}
			fmt.Fprint(stderr, "\nProceed? [y/N] ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
				return &migrate.Error{Code: ExitGeneric, Msg: "not confirmed; nothing was changed"}
			}
			return nil
		}
	}
	if err := migrate.Run(context.Background(), opts); err != nil {
		fmt.Fprintln(stderr, "rsap migrate:", err)
		var me *migrate.Error
		if errors.As(err, &me) {
			return me.Code
		}
		return ExitGeneric
	}
	return ExitOK
}
