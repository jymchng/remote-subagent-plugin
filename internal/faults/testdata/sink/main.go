// Command sink stands in for a Claude Code session in the fault-injection tests: it writes a
// session file the way Claude Code 2.1.352 does, listens on the messaging socket it names, and
// appends every line it receives to an output file. It is started with argv[0] "claude" so that
// discovery takes it for a Claude Code process.
//
//	sink -home CLAUDE_HOME -session UUID -name NAME -sock PATH -out FILE [-pause D] [-delay D]
//
// -pause waits before reading anything (a receiver that is not reading); -delay waits after each
// line (a slow reader).
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	home := flag.String("home", "", "Claude home (sessions/ is written there)")
	session := flag.String("session", "", "session UUID")
	name := flag.String("name", "sink", "session name")
	sock := flag.String("sock", "", "messaging socket path")
	out := flag.String("out", "", "file the received lines are appended to")
	pause := flag.Duration("pause", 0, "wait this long before reading")
	delay := flag.Duration("delay", 0, "wait this long after each line")
	flag.Parse()
	if *home == "" || *session == "" || *sock == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "sink: -home, -session, -sock and -out are required")
		os.Exit(2)
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sink:", err)
		os.Exit(1)
	}
	os.Remove(*sock)
	ln, err := net.Listen("unix", *sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sink:", err)
		os.Exit(1)
	}
	pid := os.Getpid()
	now := time.Now().UnixMilli()
	sf := map[string]any{"pid": pid, "sessionId": *session, "cwd": filepath.Dir(*out), "startedAt": now,
		"procStart": procStart(pid), "version": "2.1.352", "peerProtocol": 1, "kind": "bg", "entrypoint": "cli",
		"messagingSocketPath": *sock, "name": *name, "jobId": (*session)[:8], "status": "idle",
		"updatedAt": now, "statusUpdatedAt": now}
	b, _ := json.Marshal(sf)
	dir := filepath.Join(*home, "sessions")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, strconv.Itoa(pid)+".json")
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil || os.Rename(path+".tmp", path) != nil {
		fmt.Fprintln(os.Stderr, "sink: cannot write the session file")
		os.Exit(1)
	}
	fmt.Println("READY")

	// Connections are read one at a time, in the order they were accepted: the router writes each
	// line on its own connection and closes it before the next, so this keeps the order it sent.
	start := time.Now()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		if wait := *pause - time.Since(start); wait > 0 {
			time.Sleep(wait)
		}
		br := bufio.NewReaderSize(c, 1<<16)
		for {
			line, err := br.ReadString('\n')
			if line = strings.TrimRight(line, "\n"); line != "" {
				_, _ = f.WriteString(line + "\n")
				if *delay > 0 {
					time.Sleep(*delay)
				}
			}
			if err != nil {
				break
			}
		}
		c.Close()
	}
}

// procStart is field 22 of /proc/<pid>/stat (start time in clock ticks), as Claude Code writes it.
func procStart(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return ""
	}
	return f[19]
}
