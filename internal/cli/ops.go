package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/version"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

// cmdTrust is `rsap trust DIR...`: mark folders trusted in ~/.claude.json, as accepting Claude
// Code's trust dialog would (REQUIREMENTS #14, parity with v1 `rsap trust`).
func cmdTrust(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: rsap trust DIR...")
		return ExitUsage
	}
	rc := ExitOK
	for _, d := range args {
		if strings.HasPrefix(d, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				d = filepath.Join(home, d[2:])
			}
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			fmt.Fprintln(stderr, "rsap trust:", err)
			rc = ExitGeneric
			continue
		}
		if err := daemon.TrustDir(abs); err != nil {
			fmt.Fprintln(stderr, "rsap trust:", err)
			rc = ExitGeneric
			continue
		}
		fmt.Fprintln(stdout, "trusted:", abs)
	}
	return rc
}

// cmdRestart is `rsap restart`: down, then up (parity with v1 `rsap restart`).
func cmdRestart(args []string, stdout, stderr io.Writer) int {
	serviceKeepsSessions()
	if rc := cmdDown(stdout, stderr); rc != ExitOK {
		return rc
	}
	return cmdUp(args, stdout, stderr)
}

// serviceKeepsSessions adds KillMode=process to a systemd unit that an rsap from before 2.11.0 wrote. Without it, systemd ends
// the sessions of other coding agents, which are children of the daemon, whenever the daemon stops. `rsap upgrade` comes
// through here too: it runs `rsap restart` of the new version.
func serviceKeepsSessions() {
	home, err := os.UserHomeDir()
	if err != nil || runtime.GOOS != "linux" {
		return
	}
	path := filepath.Join(home, ".config", "systemd", "user", "rsap.service")
	b, err := os.ReadFile(path)
	const after = "\nRestartSec=2\n"
	if err != nil || strings.Contains(string(b), "KillMode=") || !strings.Contains(string(b), after) {
		return
	}
	if os.WriteFile(path, []byte(strings.Replace(string(b), after, after+"KillMode=process\n", 1)), 0o644) == nil {
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run() // no systemd here: nothing to tell
	}
}

// cmdPing is `rsap ping`: does every machine in the mesh answer? Exit 0 only if all are up, like
// v1's `rsap ping` (and `rsap mesh ls`, which shows the same state with more columns).
func cmdPing(args []string, stdout, stderr io.Writer) int {
	var r daemon.MeshReply
	if err := adminRPC(map[string]any{"op": "mesh"}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap ping: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if !r.InMesh {
		fmt.Fprintln(stdout, "this machine is not in a mesh: nothing to ping (see `rsap mesh init` and `rsap mesh join`)")
		return ExitOK
	}
	all := true
	for _, m := range r.Machines {
		state := "down"
		switch {
		case m.Self:
			state = "self"
		case m.Up:
			state = "up"
		}
		if state == "down" {
			all = false
		}
		fmt.Fprintf(stdout, "%-20s %s\n", m.Name, state)
	}
	if !all {
		return ExitGeneric
	}
	return ExitOK
}

// pluginDir is where `rsap install-plugin` writes the plugin: <RSAP_HOME>/plugin-go.
func pluginDir() string { return filepath.Join(Home(), "plugin-go") }

// WritePlugin writes the Claude Code plugin that calls THIS binary: SessionStart as a command hook
// (Claude Code ignores http SessionStart hooks, prds/14 P14-R2a) and PreToolUse as a command hook
// too. A command hook is used for PreToolUse here, not http, because it needs no token in the
// environment and no fixed port: `rsap hook pretooluse` finds the daemon through the admin socket.
// (The http form has lower latency; PRD-14 keeps it as an option.)
func WritePlugin(dir, rsapBin, version string) error {
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
		return err
	}
	manifest := map[string]any{
		"name": "rsap", "version": version,
		"description": "RSAP v2: LocalClaudeSession and RemoteClaudeSession, and messaging between sessions on a mesh of machines.",
		"license":     "MIT",
		"author":      map[string]string{"name": "jymchng", "url": "https://github.com/jymchng"},
		"mcpServers":  map[string]any{"rsap": map[string]any{"command": rsapBin, "args": []string{"mcp"}}},
	}
	if err := writeJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), manifest); err != nil {
		return err
	}
	market := map[string]any{
		"name":    "rsap",
		"owner":   map[string]string{"name": "jymchng", "url": "https://github.com/jymchng"},
		"plugins": []map[string]string{{"name": "rsap", "source": "./", "description": "RSAP v2 mesh of Claude Code sessions"}},
	}
	if err := writeJSON(filepath.Join(dir, ".claude-plugin", "marketplace.json"), market); err != nil {
		return err
	}
	cmd := func(event string, timeout int) map[string]any {
		return map[string]any{"type": "command", "command": fmt.Sprintf("%q hook %s", rsapBin, event), "timeout": timeout}
	}
	hooks := map[string]any{
		"description": "RSAP v2. Agent(subagent_type=\"LocalClaudeSession\"|\"RemoteClaudeSession\") is answered by the local rsap daemon. Every other tool call is left alone.",
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{cmd("sessionstart", 45)}}},
			"PreToolUse":   []any{map[string]any{"matcher": "Agent|Task", "hooks": []any{cmd("pretooluse", 1800)}}},
		},
	}
	return writeJSON(filepath.Join(dir, "hooks", "hooks.json"), hooks)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cmdInstallPlugin is `rsap install-plugin`: write the plugin into <RSAP_HOME>/plugin-go and, when
// `claude` is available, register it (the same two commands v1's installer ran). If claude is
// missing or the registration fails, say how to load it by hand; that is not a hard failure.
func cmdInstallPlugin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install-plugin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	noRegister := fs.Bool("no-register", false, "write the plugin files but do not call `claude plugin ...`")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	bin, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "rsap install-plugin:", err)
		return ExitGeneric
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		fmt.Fprintln(stderr, "rsap install-plugin:", err)
		return ExitGeneric
	}
	dir := pluginDir()
	if err := WritePlugin(dir, bin, strings.TrimPrefix(versionString(), "v")); err != nil {
		fmt.Fprintln(stderr, "rsap install-plugin:", err)
		return ExitGeneric
	}
	fmt.Fprintln(stdout, "plugin written to", dir)
	if *noRegister {
		fmt.Fprintf(stdout, "load it with: claude --plugin-dir %s\n", dir)
		return ExitOK
	}
	claude := claudeBin()
	if _, err := exec.LookPath(claude); err != nil {
		fmt.Fprintf(stdout, "claude not found: load the plugin with `claude --plugin-dir %s` once installed.\n", dir)
		return ExitOK
	}
	run := func(a ...string) error {
		c := exec.Command(claude, a...)
		c.Env = os.Environ()
		out, err := c.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	_ = run("plugin", "marketplace", "add", dir) // already added is fine
	if err := run("plugin", "install", "rsap@rsap"); err != nil {
		fmt.Fprintf(stdout, "could not register the plugin (%v).\nLoad it with: claude --plugin-dir %s\n", err, dir)
		return ExitOK
	}
	fmt.Fprintln(stdout, "plugin installed into Claude Code (rsap@rsap)")
	return ExitOK
}

// cmdInstallService is `rsap install-service`: a systemd user unit (linux) or a launchd agent
// (darwin) so the daemon survives a reboot (PRD-16 P16-R7). It writes the unit and tries to enable
// it; on a host without systemd/launchd it says so and the daemon still works under `rsap up`.
func cmdInstallService(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install-service", flag.ContinueOnError)
	fs.SetOutput(stderr)
	noEnable := fs.Bool("no-enable", false, "write the unit file but do not enable or start it")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	bin, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "rsap install-service:", err)
		return ExitGeneric
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		fmt.Fprintln(stderr, "rsap install-service:", err)
		return ExitGeneric
	}
	home, _ := os.UserHomeDir()
	env := fmt.Sprintf("RSAP_HOME=%s", Home())
	if m := os.Getenv("RSAP_MACHINE"); m != "" {
		env += "\nEnvironment=RSAP_MACHINE=" + m
	}
	switch runtime.GOOS {
	case "linux":
		dir := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintln(stderr, "rsap install-service:", err)
			return ExitGeneric
		}
		unit := fmt.Sprintf(`[Unit]
Description=RSAP mesh daemon
After=network-online.target

[Service]
Type=simple
Environment=%s
ExecStart=%s serve
Restart=on-failure
RestartSec=2
KillMode=process
NoNewPrivileges=true

[Install]
WantedBy=default.target
`, env, bin)
		path := filepath.Join(dir, "rsap.service")
		if err := os.WriteFile(path, []byte(unit), 0o644); err != nil {
			fmt.Fprintln(stderr, "rsap install-service:", err)
			return ExitGeneric
		}
		fmt.Fprintln(stdout, "wrote", path)
		if *noEnable {
			return ExitOK
		}
		if _, err := exec.LookPath("systemctl"); err != nil {
			fmt.Fprintln(stdout, "systemctl not found: the unit is written but not enabled. `rsap up` still runs the daemon.")
			return ExitOK
		}
		if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
			fmt.Fprintf(stdout, "systemctl --user is not usable here (%s): enable it later with `systemctl --user enable --now rsap`.\n", strings.TrimSpace(string(out)))
			return ExitOK
		}
		if out, err := exec.Command("systemctl", "--user", "enable", "rsap").CombinedOutput(); err != nil {
			fmt.Fprintf(stdout, "could not enable the unit (%s)\n", strings.TrimSpace(string(out)))
			return ExitOK
		}
		fmt.Fprintln(stdout, "enabled: it starts at login. Start it now with `systemctl --user start rsap` (or `rsap up`).")
	case "darwin":
		dir := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintln(stderr, "rsap install-service:", err)
			return ExitGeneric
		}
		path := filepath.Join(dir, "io.github.jymchng.rsap.plist")
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>io.github.jymchng.rsap</string>
<key>ProgramArguments</key><array><string>%s</string><string>serve</string></array>
<key>EnvironmentVariables</key><dict><key>RSAP_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>%s/log/rsapd.out</string><key>StandardErrorPath</key><string>%s/log/rsapd.out</string>
</dict></plist>
`, bin, Home(), Home(), Home())
		if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
			fmt.Fprintln(stderr, "rsap install-service:", err)
			return ExitGeneric
		}
		fmt.Fprintln(stdout, "wrote", path)
		if !*noEnable {
			if out, err := exec.Command("launchctl", "load", "-w", path).CombinedOutput(); err != nil {
				fmt.Fprintf(stdout, "could not load the agent (%s): `launchctl load -w %s` to enable it.\n", strings.TrimSpace(string(out)), path)
			}
		}
	default:
		fmt.Fprintf(stdout, "no service manager support for %s: use `rsap up`.\n", runtime.GOOS)
	}
	return ExitOK
}

func versionString() string {
	s := strings.Fields(versionLine())
	if len(s) >= 2 {
		return s[1]
	}
	return "0.0.0"
}

func versionLine() string { return version.String() }
