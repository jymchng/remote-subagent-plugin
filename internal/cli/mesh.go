package cli

import (
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// cmdMesh is `rsap mesh init|token|join|ls|revoke|unrevoke` (PRD-16, PRD-04). No signer or
// seeds commands yet.
// cmdMeshIO is cmdMesh with the stdin that `mesh revoke` asks on.
func cmdMeshIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	meshStdin = stdin
	return cmdMesh(args, stdout, stderr)
}

// meshStdin is where `mesh revoke` reads its confirmation; set by cmdMeshIO for one command.
var meshStdin io.Reader = os.Stdin

func cmdMesh(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: rsap mesh init|token|join|ls|peer|revoke|unrevoke")
		return ExitUsage
	}
	switch args[0] {
	case "init":
		return meshInit(args[1:], stdout, stderr)
	case "token":
		return meshToken(args[1:], stdout, stderr)
	case "join":
		return meshJoin(args[1:], stdout, stderr)
	case "ls":
		return meshLs(args[1:], stdout, stderr)
	case "peer":
		return meshPeer(args[1:], stdout, stderr)
	case "revoke", "unrevoke":
		return meshRevoke(args[0], args[1:], meshStdin, stdout, stderr)
	}
	fmt.Fprintf(stderr, "rsap mesh: unknown subcommand %q (want init, token, join, ls, peer, revoke or unrevoke)\n", args[0])
	return ExitUsage
}

// meshInit creates a mesh with this machine as its founder and CA.
func meshInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mesh init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "this machine's name (default: the hostname)")
	listen := fs.String("listen", "0.0.0.0:7777", "host:port this machine accepts mesh links on (join uses port+1); none: outbound-only")
	noListen := fs.Bool("no-listen", false, "same as --listen none")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if *noListen {
		*listen = daemon.ListenNone
	}
	machine := *name
	if machine == "" {
		machine = MachineName()
	}
	if _, err := pki.Init(Home(), machine, time.Now()); err != nil {
		fmt.Fprintln(stderr, "rsap mesh init:", err)
		return ExitGeneric
	}
	if err := daemon.SaveMeshConfig(filepath.Join(Home(), "mesh.json"), daemon.MeshConfig{Listen: *listen}); err != nil {
		fmt.Fprintln(stderr, "rsap mesh init:", err)
		return ExitGeneric
	}
	fmt.Fprintf(stdout, "mesh created: this machine is %q and holds the CA key (%s/pki/ca.key).\n", machine, Home())
	if *listen == daemon.ListenNone {
		fmt.Fprintln(stdout, "It accepts no connections. Another machine must join it first, which needs one it can be reached on:")
		fmt.Fprintln(stdout, "use `--listen 127.0.0.1:7777` and `rsap mesh token --join-via ssh://user@host` if others can ssh to this machine.")
		return ExitOK
	}
	fmt.Fprintf(stdout, "It will accept mesh links on %s and joins on port %s.\n", *listen, nextPort(*listen))
	fmt.Fprintln(stdout, "Next: `rsap up`, then `rsap mesh token --host <this machine's address>` and run the printed `rsap mesh join` on another machine.")
	return ExitOK
}

func nextPort(addr string) string {
	a, err := daemon.JoinAddr(addr)
	if err != nil {
		return "?"
	}
	_, p, _ := net.SplitHostPort(a)
	return p
}

// meshToken prints a join token. It is signed with the CA key in this machine's pki dir, so it
// works only on the founder.
func meshToken(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mesh token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ttl := fs.Duration("ttl", 15*time.Minute, "how long the token is valid")
	uses := fs.Int("uses", 1, "how many machines may join with it")
	host := fs.String("host", "", "address other machines use to reach this one (host or host:port); required")
	joinAt := fs.String("join-at", "", "MACHINE accepts the join on this machine's behalf, for when nobody can dial this one (needs the daemon)")
	joinVia := fs.String("join-via", "", "ssh://[user@]host[:port][/mesh-port]: the other machine reaches this one with ssh")
	replace := fs.String("replace", "", "lift the revocation of MACHINE so it can join again with a new certificate (its old one stays rejected)")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	m, err := pki.LoadMesh(Home())
	if err != nil {
		fmt.Fprintln(stderr, "rsap mesh token: this machine does not hold the mesh CA key (run it on the founder):", err)
		return ExitNotFound
	}
	mc, err := daemon.LoadMeshConfig(filepath.Join(Home(), "mesh.json"))
	if err != nil {
		fmt.Fprintln(stderr, "rsap mesh token:", err)
		return ExitGeneric
	}
	h, code := tokenSeed(mc.Listen, *host, *joinAt, *joinVia, *ttl, stderr)
	if code != ExitOK {
		return code
	}
	if *replace != "" { // P04-R8: the revoked machine may come back, with a new certificate
		if _, err := m.Replace(*replace); err != nil {
			fmt.Fprintln(stderr, "rsap mesh token --replace:", err)
			return ExitGeneric
		}
		*uses = 1
	}
	tok, err := m.NewToken(*ttl, *uses, []string{h})
	if err != nil {
		fmt.Fprintln(stderr, "rsap mesh token:", err)
		return ExitGeneric
	}
	fmt.Fprintln(stdout, tok)
	// The token is a bearer secret: print it once, on stdout. A service or script that captures
	// stderr must not keep a copy (threat review S-13).
	fmt.Fprintf(stderr, "token valid for %s, %d use(s). On the other machine run:\n  rsap mesh join <the token above> --name <machine-name>\n", *ttl, *uses)
	return ExitOK
}

// meshJoin joins an existing mesh with a token.
func meshJoin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mesh join", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "this machine's name (default: the hostname)")
	listen := fs.String("listen", "0.0.0.0:7777", "host:port this machine accepts mesh links on")
	noListen := fs.Bool("no-listen", false, "nobody can dial this machine: it dials the others (same as --listen none)")
	joinVia := fs.String("join-via", "", "reach the founder with ssh: ssh://[user@]host[:port][/mesh-port]")
	replace := fs.Bool("replace", false, "take a new identity although this machine holds one (after the founder ran `rsap mesh token --replace`); the old one is kept aside")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: rsap mesh join <token> [--name MACHINE] [--listen HOST:PORT | --no-listen] [--join-via ssh://USER@HOST] [--replace]")
		return ExitUsage
	}
	tok, err := pki.ParseToken(pos[0])
	if err != nil {
		fmt.Fprintln(stderr, "rsap mesh join:", err)
		return ExitUsage
	}
	machine := *name
	if machine == "" {
		machine = MachineName()
	}
	if *noListen {
		*listen = daemon.ListenNone
	}
	if *joinVia != "" {
		via, err := viaSSH(*joinVia, tok.Seeds)
		if err != nil {
			fmt.Fprintln(stderr, "rsap mesh join:", err)
			return ExitUsage
		}
		tok.Seeds = []string{via}
	}
	if len(tok.Seeds) == 0 {
		fmt.Fprintln(stderr, "rsap mesh join: the token names no seed machine")
		return ExitUsage
	}
	if _, err := pki.Load(Home()); err == nil {
		if !*replace {
			fmt.Fprintf(stderr, "rsap mesh join: %s already holds a mesh identity; refusing to overwrite it (--replace keeps the old one aside)\n", Home())
			return ExitGeneric
		}
		if running() {
			fmt.Fprintln(stderr, "rsap mesh join --replace: stop the daemon first (`rsap down`)")
			return ExitGeneric
		}
		aside := filepath.Join(Home(), fmt.Sprintf("pki.replaced-%d", time.Now().Unix()))
		if err := os.Rename(filepath.Join(Home(), "pki"), aside); err != nil {
			fmt.Fprintln(stderr, "rsap mesh join --replace:", err)
			return ExitGeneric
		}
		fmt.Fprintf(stdout, "old identity kept in %s\n", aside)
	}
	var id *pki.Identity
	var last error
	for _, seed := range tok.Seeds {
		joinAddr, err := daemon.JoinAddr(seed)
		if err != nil {
			last = err
			continue
		}
		raw, err := dialJoin(joinAddr)
		if err != nil {
			last = err
			continue
		}
		_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
		c := tls.Client(raw, pki.JoinClientTLS(tok))
		id, err = pki.Join(tok, machine, pki.JoinOverConn(c))
		c.Close()
		if err == nil {
			// remember the founder as a peer to dial; the daemon accepts links from others
			if err := id.Save(Home()); err != nil {
				fmt.Fprintln(stderr, "rsap mesh join:", err)
				return ExitGeneric
			}
			if err := daemon.SaveMeshConfig(filepath.Join(Home(), "mesh.json"), daemon.MeshConfig{
				Listen: *listen, Peers: []mesh.Peer{{Machine: "", Addr: seed}},
			}); err != nil {
				fmt.Fprintln(stderr, "rsap mesh join:", err)
				return ExitGeneric
			}
			break
		}
		last, id = err, nil
	}
	if id == nil {
		fmt.Fprintln(stderr, "rsap mesh join: could not join:", last)
		return ExitGeneric
	}
	fmt.Fprintf(stdout, "joined mesh %s as %q. Run `rsap up`.\n", id.MeshID, machine)
	if *listen == daemon.ListenNone {
		fmt.Fprintln(stdout, "This machine is outbound-only: it dials the others, and those that listen nowhere either reach it through them.")
	}
	return ExitOK
}

func meshLs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mesh ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	var r daemon.MeshReply
	if err := adminRPC(map[string]any{"op": "mesh"}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap mesh ls: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	if !r.InMesh {
		fmt.Fprintln(stdout, "this machine is not in a mesh (see `rsap mesh init` and `rsap mesh join`)")
		return ExitOK
	}
	fmt.Fprintf(stdout, "mesh %s, this machine %s, listening on %s, certificate expires %s\n", r.MeshID, r.Machine, orNone(r.Listen), r.CertEnds)
	if r.Reachable != "" {
		fmt.Fprintf(stdout, "reachable: %s\n", reachableText(r.Reachable))
	}
	if r.CertErr != "" {
		fmt.Fprintf(stdout, "WARNING: the certificate was not renewed: %s\n", r.CertErr)
	}
	for a, why := range r.DialErrors {
		fmt.Fprintf(stdout, "cannot dial %s: %s\n", a, why)
	}
	fmt.Fprintf(stdout, "%-20s %-7s %-9s %-20s %s\n", "MACHINE", "LINK", "QUEUED", "SINCE", "PATH")
	for _, m := range r.Machines {
		state := "down"
		if m.Up {
			state = "up"
		}
		if m.Health != "" { // suspect or dead (SWIM)
			state = m.Health
		}
		if m.Left {
			state = "left"
		}
		if m.Self {
			state = "self"
		}
		since := "-"
		if !m.Since.IsZero() {
			since = m.Since.Format(time.RFC3339)
		}
		path := m.Path
		if path == "" {
			path = "-"
		}
		if m.Sponsor != "" {
			path += " (SSH guest of " + m.Sponsor + ")"
		} else if m.OutboundOnly {
			path += " (outbound-only)"
		}
		fmt.Fprintf(stdout, "%-20s %-7s %-9d %-20s %s\n", m.Name, state, m.Queued, since, path)
	}
	return ExitOK
}

// cmdSpawnRemote is `rsap spawn remote [--machine NAME|auto] ...` (PRD-13).
func cmdSpawnRemote(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("spawn remote", flag.ContinueOnError)
	fs.SetOutput(stderr)
	machine := fs.String("machine", "auto", "machine name, auto to let the daemon choose, or ssh://[user@]host[:port]")
	name := fs.String("name", "", "alias for the session")
	model := fs.String("model", "", "model, saved with the session")
	mode := fs.String("mode", "", "permission mode (default auto; for another agent than Claude Code, the one in its settings)")
	agent := fs.String("agent", "", "agent type")
	with := fs.String("with", "", "the coding agent: claude (default), codex, fdx, onlybash or opencode")
	cwd := fs.String("cwd", "", "absolute working directory that already exists on the remote machine")
	wait := fs.Float64("wait", 20, "seconds to wait for the first reply; 0 returns at once")
	allow := fs.Int("allow-spawn", 0, "let the session start sessions itself, this many levels deep")
	notify := fs.String("notify", "", "when a session runs this command: message it at the end of the first turn (auto), of every turn, or off")
	worktree := fs.String("worktree", "", "make a Git worktree and branch for the session from this branch or commit")
	repo := fs.String("repo", "", "give the session a copy of this Git repository of yours, uncommitted changes included")
	untracked := fs.Bool("repo-untracked", false, "with --repo: send untracked files too")
	policy, fan := policyFlags(fs), fanFlags(fs)
	minRAM := fs.String("min-ram", "", "auto placement: at least this much free RAM, e.g. 16g")
	minDisk := fs.String("min-disk", "", "auto placement: at least this much free disk")
	tag := fs.String("tag", "", "auto placement: only machines with this tag")
	exclude := fs.String("exclude", "", "auto placement: skip this machine")
	asJSON := fs.Bool("json", false, "machine-readable output")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	prompt, err := promptText(pos, stdin)
	if prompt = strings.TrimSpace(prompt); err != nil || prompt == "" {
		fmt.Fprintln(stderr, `usage: rsap spawn remote [--machine NAME|auto] [flags] "<prompt>"`)
		return ExitUsage
	}
	if *repo != "" {
		*repo, _ = filepath.Abs(*repo)
	}
	req := map[string]any{
		"repo": *repo, "repo_untracked": *untracked,
		"op": "spawn", "remote": true, "machine": *machine, "agent_sock": os.Getenv("SSH_AUTH_SOCK"), "prompt": prompt, "alias": *name, "model": *model,
		"mode": *mode, "agent": *agent, "with": *with, "cwd": *cwd, "wait": *wait, "min_ram": *minRAM, "min_disk": *minDisk,
		"allow_spawn": *allow, "notify": *notify, "worktree": *worktree, "caller_session": shellCaller(),
	}
	policy(req)
	if *tag != "" {
		req["tags"] = []string{*tag}
	}
	if *exclude != "" {
		req["exclude"] = []string{*exclude}
	}
	patience, err := fan(req, time.Duration(*wait*float64(time.Second))+180*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "rsap spawn: [bad_request]", err)
		return ExitUsage
	}
	var r daemon.SpawnReply
	if err := adminRPCTimeout(req, &r, patience); err != nil {
		if !running() {
			fmt.Fprintln(stderr, "rsap spawn remote: daemon not running (start it with `rsap up`)")
			return ExitNotRunning
		}
		fmt.Fprintln(stderr, "rsap spawn remote:", err)
		return ExitGeneric
	}
	if len(r.Sessions) > 0 {
		return printFan(r, *asJSON, stdout, stderr)
	}
	if *asJSON {
		printJSON(stdout, r)
	} else if !r.OK {
		fmt.Fprintf(stderr, "rsap spawn: [%s] %s\n", r.Code, r.Error)
	} else {
		fmt.Fprintf(stdout, "spawned [%s] %s on %s\n  id:      %s\n  address: %s\n  also:    %s\n", r.Label, r.Alias, r.Machine, r.ID, r.Address, r.AliasAddress)
		if r.Placement != "" {
			fmt.Fprintf(stdout, "  placed:  %s\n", r.Placement)
		}
		if r.Model != "" {
			fmt.Fprintf(stdout, "  model:   %s\n", r.Model)
		}
		if r.Group != "" {
			fmt.Fprintf(stdout, "  group:   %s\n", r.GroupAddress)
		}
		if r.Branch != "" {
			fmt.Fprintf(stdout, "  branch:  %s\n  cwd:     %s\n", r.Branch, r.Cwd)
		}
		if r.FirstReply != "" {
			fmt.Fprintf(stdout, "first reply:\n%s\n", r.FirstReply)
		}
		if r.Note != "" {
			fmt.Fprintf(stdout, "note: %s\n", r.Note)
		}
	}
	if !r.OK {
		if r.Code == "depth_exceeded" || r.Code == "tree_budget" || r.Code == "fan_out_limit" {
			return ExitAuth
		}
		return ExitGeneric
	}
	return ExitOK
}

// meshRevoke is `rsap mesh revoke|unrevoke <machine>`, run on the founder (PRD-04 P04-R7). The
// signed list is written under RSAP_HOME; the running daemon notices it within a second and
// gossips it, and every daemon then drops its links to the machine and refuses new ones.
func meshRevoke(verb string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mesh "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	yes := fs.Bool("yes", false, "revoke: do not ask for confirmation")
	fs.BoolVar(yes, "y", false, "same as --yes")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintf(stderr, "usage: rsap mesh %s <machine> [--yes]\n", verb)
		return ExitUsage
	}
	m, err := pki.LoadMesh(Home())
	if err != nil {
		fmt.Fprintf(stderr, "rsap mesh %s: this machine does not hold the mesh CA key (run it on the founder): %v\n", verb, err)
		return ExitNotFound
	}
	// Revoking cuts a machine and its sessions off the mesh until it rejoins with a new token: ask
	// first (P16-R10). Unrevoke only lifts a block, so it does not ask.
	if verb == "revoke" {
		q := fmt.Sprintf("Revoke %s? Its links close, its sessions become unreachable, and it needs a new join token to come back.", pos[0])
		if code := confirm(*yes, stdin, stderr, "mesh revoke", "revoking "+pos[0], q); code != ExitOK {
			return code
		}
	}
	if verb == "revoke" {
		_, err = m.Revoke(pos[0])
	} else {
		_, err = m.Unrevoke(pos[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "rsap mesh %s: %v\n", verb, err)
		return ExitGeneric
	}
	fmt.Fprintf(stdout, "%sd %s\n", verb, pos[0])
	return ExitOK
}
