package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// Reachability in the commands (PRD-32): outbound-only machines, joins over ssh and joins through another member.

func reachableText(s string) string {
	switch s {
	case "no":
		return "no (outbound-only)"
	case "unknown":
		return "not known yet"
	}
	return s
}

func orNone(addr string) string {
	if addr == "" {
		return "nothing"
	}
	return addr
}

// tokenSeed is the address a join token tells the joiner to use.
func tokenSeed(listen, host, joinAt, joinVia string, ttl time.Duration, stderr io.Writer) (string, int) {
	fail := func(code int, format string, a ...any) (string, int) {
		fmt.Fprintf(stderr, "rsap mesh token: "+format+"\n", a...)
		return "", code
	}
	if joinVia != "" && (joinAt != "" || host != "") {
		return fail(ExitUsage, "--join-via stands alone: it already says where to join")
	}
	if listen == daemon.ListenNone && joinAt == "" {
		if joinVia != "" {
			return fail(ExitUsage, "this machine listens nowhere, so ssh has nothing to forward to: set \"listen\" to \"127.0.0.1:7777\" in mesh.json and restart the daemon")
		}
		return fail(ExitUsage, "this machine is outbound-only, nobody can join at it: use --join-at MACHINE (a member that listens)")
	}
	_, port, _ := net.SplitHostPort(listen)
	switch {
	case joinVia != "":
		via, err := viaSSH(joinVia, []string{listen})
		if err != nil {
			return fail(ExitUsage, "%v", err)
		}
		return via, ExitOK
	case joinAt != "":
		var r daemon.JoinAtReply
		if err := adminRPCTimeout(map[string]any{"op": "join_at", "machine": joinAt, "ttl": int(ttl.Seconds())}, &r, 40*time.Second); err != nil {
			fmt.Fprintln(stderr, "rsap mesh token --join-at: daemon not running (start it with `rsap up`)")
			return "", ExitNotRunning
		}
		if r.Code != "" {
			return fail(ExitGeneric, "[%s] %s", r.Code, r.Error)
		}
		if r.Addr == "" && host == "" {
			return fail(ExitGeneric, "%s accepts the join, but its address is not known here: add --host ADDRESS", joinAt)
		}
		if r.Addr != "" {
			_, port, _ = net.SplitHostPort(r.Addr)
		}
		if host == "" {
			host = r.Addr
		}
	case host == "":
		return fail(ExitUsage, "--host is required (the address other machines can reach this one on)")
	default:
		var r daemon.MeshReply
		if adminRPC(map[string]any{"op": "mesh"}, &r) == nil && r.Reachable == "no" {
			fmt.Fprintln(stderr, "warning: other machines could not dial this one. If the join fails, use --join-at MACHINE or --join-via ssh://user@host.")
		}
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		if port == "" {
			port = strconv.Itoa(sshconn.DefaultMeshPort)
		}
		host = net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return host, ExitOK
}

// viaSSH reads --join-via. Without a mesh port of its own it takes the one of the address it replaces.
func viaSSH(via string, seeds []string) (string, error) {
	t, err := sshconn.Parse(via)
	if err != nil {
		return "", err
	}
	if t.MeshPort == sshconn.DefaultMeshPort && len(seeds) > 0 {
		if _, p, err := net.SplitHostPort(seeds[0]); err == nil {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				t.MeshPort = n
			}
		}
	}
	return t.String(), nil
}

func dialJoin(addr string) (net.Conn, error) {
	if sshconn.Is(addr) {
		return sshconn.Dial(context.Background(), addr)
	}
	return net.DialTimeout("tcp", addr, 10*time.Second)
}

// meshPeer is `rsap mesh peer [<machine> <address> | <machine> --rm]`: the machines this one dials by configuration.
func meshPeer(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("mesh peer", stderr)
	rm := fs.Bool("rm", false, "forget the machine's address")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 2 || (*rm && len(pos) != 1) || (!*rm && len(pos) == 1) {
		fmt.Fprintln(stderr, "usage: rsap mesh peer [<machine> <host:port | ssh://[user@]host[:port][/mesh-port]> | <machine> --rm] [--json]")
		return ExitUsage
	}
	file := filepath.Join(Home(), "mesh.json")
	mc, err := daemon.LoadMeshConfig(file)
	if err != nil {
		fmt.Fprintln(stderr, "rsap mesh peer:", err)
		return ExitGeneric
	}
	if len(pos) == 0 {
		if *asJSON {
			printJSON(stdout, map[string]any{"peers": mc.Peers})
			return ExitOK
		}
		for _, p := range mc.Peers {
			name := p.Machine
			if name == "" {
				name = "(joined at)"
			}
			fmt.Fprintf(stdout, "%-20s %s\n", name, p.Addr)
		}
		return ExitOK
	}
	kept := mc.Peers[:0:0]
	for _, p := range mc.Peers {
		if p.Machine != pos[0] {
			kept = append(kept, p)
		}
	}
	if *rm {
		if len(kept) == len(mc.Peers) {
			fmt.Fprintf(stderr, "rsap mesh peer: no address is set for %s\n", pos[0])
			return ExitNotFound
		}
	} else {
		if !entity.ValidMachine(pos[0]) || pos[0] == MachineName() {
			fmt.Fprintf(stderr, "rsap mesh peer: bad machine name %q\n", pos[0])
			return ExitUsage
		}
		if sshconn.Is(pos[1]) {
			_, err = sshconn.Parse(pos[1])
		} else {
			_, _, err = net.SplitHostPort(pos[1])
		}
		if err != nil {
			fmt.Fprintln(stderr, "rsap mesh peer:", err)
			return ExitUsage
		}
		kept = append(kept, mesh.Peer{Machine: pos[0], Addr: pos[1]})
	}
	mc.Peers = kept
	if err := daemon.SaveMeshConfig(file, mc); err != nil {
		fmt.Fprintln(stderr, "rsap mesh peer:", err)
		return ExitGeneric
	}
	fmt.Fprintln(stdout, "saved; `rsap down` and `rsap up` apply it")
	return ExitOK
}
