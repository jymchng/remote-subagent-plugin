package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// cmdLog is `rsap log` (PRD-27 R2, R3): the transcript goes to stdout, everything else to stderr.
func cmdLog(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	n := fs.Int("n", spawn.DefaultLog, "the last N records")
	turn := fs.Int("turn", 0, "the records of this turn")
	raw := fs.Bool("raw", false, "the lines of the transcript file, unchanged")
	var follow bool
	fs.BoolVar(&follow, "f", false, "go on with new records as they are written")
	fs.BoolVar(&follow, "follow", false, "the same")
	pos, err := parseInterspersed(fs, args)
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if err != nil || len(pos) != 1 || *n < 0 || given["turn"] && (*turn < 1 || follow || given["n"]) {
		fmt.Fprintln(stderr, "usage: rsap log <addr> [-n N] [-f] [--raw]\n       rsap log <addr> --turn N [--raw]")
		return ExitUsage
	}
	c, err := adminDial()
	if err != nil {
		return notRunning("log", stderr)
	}
	defer c.Close()
	b, _ := json.Marshal(map[string]any{"op": "log", "to": pos[0], "n": *n, "turn": *turn, "raw": *raw, "follow": follow})
	if _, err := c.Write(append(b, '\n')); err != nil {
		return notRunning("log", stderr)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	stopped := make(chan struct{})
	go func() { <-sig; close(stopped); c.Close() }()

	out := &safeOut{w: stdout, raw: *raw && !isTerminalOut(stdout)}
	defer out.flush()
	in := json.NewDecoder(bufio.NewReaderSize(c, 64<<10))
	for {
		var ev daemon.LogEvent
		if err := in.Decode(&ev); err != nil {
			select {
			case <-stopped:
				return ExitOK
			default:
			}
			fmt.Fprintln(stderr, "rsap log: the daemon has stopped")
			return ExitNotRunning
		}
		if ev.Code != "" {
			return opFail("log", false, stdout, stderr, ev.OpError, ev.OpError)
		}
		if ev.Note != "" {
			fmt.Fprintln(stderr, "rsap log:", spawn.Printable(ev.Note))
		}
		if err := out.write(ev.Data); err != nil {
			return ExitOK // whoever reads has had enough
		}
		if ev.End {
			return ExitOK
		}
	}
}

// safeOut writes a transcript. Unless raw, control characters are made visible, whatever the other machine has sent, and
// so only whole lines are written: a character may be cut in two at the end of a part.
type safeOut struct {
	w    io.Writer
	raw  bool
	rest []byte
}

func (o *safeOut) write(b []byte) error {
	if !o.raw {
		i := bytes.LastIndexByte(b, '\n') + 1
		if i == 0 {
			o.rest = append(o.rest, b...)
			return nil
		}
		whole := append(o.rest, b[:i]...)
		o.rest = bytes.Clone(b[i:])
		b = []byte(spawn.Printable(string(whole)))
	}
	_, err := o.w.Write(b)
	return err
}

func (o *safeOut) flush() {
	if len(o.rest) > 0 {
		_, _ = io.WriteString(o.w, spawn.Printable(string(o.rest)))
		o.rest = nil
	}
}
