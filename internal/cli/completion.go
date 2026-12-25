package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// commandTree is every command with its subcommands and flags, for `rsap completion` (P16-R9).
// TestCompletionCoversEveryCommand keeps it in step with Run.
var commandTree = map[string]struct {
	subs  []string
	flags []string
}{
	"serve":           {flags: []string{"--foreground"}},
	"up":              {},
	"down":            {},
	"restart":         {},
	"status":          {flags: []string{"--json"}},
	"ls":              {flags: []string{"--tree", "--json"}},
	"machines":        {flags: []string{"--detail", "--json"}},
	"send":            {flags: []string{"--wait"}},
	"result":          {flags: []string{"--turn", "--json"}},
	"wait":            {flags: []string{"--all", "--any", "--timeout", "--json"}},
	"spawn":           {subs: []string{"local", "remote"}, flags: []string{"--name", "--model", "--mode", "--agent", "--with", "--cwd", "--wait", "--machine", "--min-ram", "--min-disk", "--tag", "--exclude", "--allow-spawn", "--notify", "--worktree", "--repo", "--repo-untracked", "--timeout", "--idle-stop", "--max-turns", "--count", "--each", "--each-file", "--group", "--spread", "--json"}},
	"group":           {subs: []string{"ls", "add", "rm"}, flags: []string{"--json"}},
	"attach":          {flags: []string{"--json"}},
	"peek":            {flags: []string{"--json"}},
	"fetch":           {flags: []string{"--into", "--branch", "--json"}},
	"cp":              {flags: []string{"--json"}},
	"move":            {flags: []string{"--cwd", "--json"}},
	"mcp":             {flags: []string{"--all"}},
	"stop":            {flags: []string{"--tree", "--keep-workdir", "--yes", "--json"}},
	"resume":          {flags: []string{"--json"}},
	"tail":            {flags: []string{"-n", "--json"}},
	"policy":          {subs: []string{"show", "set"}, flags: []string{"--timeout", "--idle-stop", "--max-turns", "--json"}},
	"gc":              {flags: []string{"--dry-run", "--ignored", "--older-than", "--json"}},
	"alias":           {subs: []string{"ls", "set", "rm"}, flags: []string{"--json"}},
	"resolve":         {flags: []string{"--json"}},
	"msg":             {flags: []string{"--from", "-n", "--json"}},
	"spool":           {subs: []string{"ls", "stats", "purge"}, flags: []string{"--all", "--yes", "--json"}},
	"config":          {subs: []string{"show", "check", "reload", "example"}, flags: []string{"--json"}},
	"completion":      {subs: []string{"bash", "zsh", "fish"}},
	"doctor":          {flags: []string{"--json", "--wire", "--fix", "--hooks"}},
	"hook":            {subs: []string{"sessionstart", "pretooluse"}},
	"mesh":            {subs: []string{"init", "token", "join", "ls", "peer", "revoke", "unrevoke"}, flags: []string{"--name", "--listen", "--no-listen", "--host", "--join-at", "--join-via", "--rm", "--ttl", "--uses", "--replace", "--yes"}},
	"ssh":             {subs: []string{"add", "ls", "test", "attach", "promote", "rm"}, flags: []string{"--port", "--identity", "--auto", "--forward-settings", "--discover", "--guest-dir", "--claude-path", "--no-probe", "--takeover", "--token", "--purge", "--yes", "--json"}},
	"guest":           {subs: []string{"serve", "attach", "status"}, flags: []string{"--home", "--foreground", "--json"}},
	"trust":           {},
	"ping":            {},
	"upgrade":         {flags: []string{"--check", "--version", "--force", "--no-verify-signature", "--yes"}},
	"uninstall":       {flags: []string{"--purge", "--keep-binary", "--yes"}},
	"install-plugin":  {},
	"install-service": {flags: []string{"--no-enable"}},
	"log-level":       {subs: []string{"debug", "info", "warn", "error"}},
	"trace":           {flags: []string{"--json"}},
	"top":             {flags: []string{"--once", "--interval"}},
	"metrics":         {},
	"debug":           {subs: []string{"pprof"}, flags: []string{"--seconds", "-o"}},
	"version":         {},
	"help":            {},
}

func commandNames() []string {
	out := make([]string, 0, len(commandTree))
	for k := range commandTree {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func cmdCompletion(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: rsap completion bash|zsh|fish")
		return ExitUsage
	}
	switch args[0] {
	case "bash":
		fmt.Fprint(stdout, bashCompletion())
	case "zsh":
		fmt.Fprint(stdout, zshCompletion())
	case "fish":
		fmt.Fprint(stdout, fishCompletion())
	default:
		fmt.Fprintf(stderr, "rsap completion: unknown shell %q (want bash, zsh or fish)\n", args[0])
		return ExitUsage
	}
	return ExitOK
}

// bashCompletion completes the command, then its subcommand, then its flags. Install:
// `rsap completion bash > ~/.local/share/bash-completion/completions/rsap`.
func bashCompletion() string {
	var b strings.Builder
	b.WriteString("# bash completion for rsap (rsap completion bash)\n_rsap() {\n")
	b.WriteString("  local cur=${COMP_WORDS[COMP_CWORD]} cmd=${COMP_WORDS[1]} words=\"\"\n")
	fmt.Fprintf(&b, "  if [ \"$COMP_CWORD\" -eq 1 ]; then\n    COMPREPLY=($(compgen -W %q -- \"$cur\"))\n    return\n  fi\n", strings.Join(commandNames(), " "))
	b.WriteString("  case \"$cmd\" in\n")
	for _, name := range commandNames() {
		c := commandTree[name]
		if len(c.subs) == 0 && len(c.flags) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s)\n", name)
		if len(c.subs) > 0 {
			fmt.Fprintf(&b, "      if [ \"$COMP_CWORD\" -eq 2 ]; then words=%q; else words=%q; fi ;;\n", strings.Join(c.subs, " "), strings.Join(c.flags, " "))
		} else {
			fmt.Fprintf(&b, "      words=%q ;;\n", strings.Join(c.flags, " "))
		}
	}
	b.WriteString("  esac\n  COMPREPLY=($(compgen -W \"$words\" -- \"$cur\"))\n}\ncomplete -F _rsap rsap\n")
	return b.String()
}

// zshCompletion is a #compdef function. Install: `rsap completion zsh > "${fpath[1]}/_rsap"`.
func zshCompletion() string {
	var b strings.Builder
	b.WriteString("#compdef rsap\n# zsh completion for rsap (rsap completion zsh)\n_rsap() {\n  local -a words_\n")
	fmt.Fprintf(&b, "  if (( CURRENT == 2 )); then\n    words_=(%s)\n    compadd -- $words_\n    return\n  fi\n", strings.Join(commandNames(), " "))
	b.WriteString("  case ${words[2]} in\n")
	for _, name := range commandNames() {
		c := commandTree[name]
		if len(c.subs) == 0 && len(c.flags) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s)\n", name)
		if len(c.subs) > 0 {
			fmt.Fprintf(&b, "      if (( CURRENT == 3 )); then words_=(%s); else words_=(%s); fi ;;\n", strings.Join(c.subs, " "), strings.Join(c.flags, " "))
		} else {
			fmt.Fprintf(&b, "      words_=(%s) ;;\n", strings.Join(c.flags, " "))
		}
	}
	b.WriteString("  esac\n  compadd -- $words_\n}\ncompdef _rsap rsap\n")
	return b.String()
}

// fishCompletion uses fish's own helpers. Install:
// `rsap completion fish > ~/.config/fish/completions/rsap.fish`.
func fishCompletion() string {
	var b strings.Builder
	b.WriteString("# fish completion for rsap (rsap completion fish)\ncomplete -c rsap -f\n")
	fmt.Fprintf(&b, "complete -c rsap -n __fish_use_subcommand -a %q\n", strings.Join(commandNames(), " "))
	for _, name := range commandNames() {
		c := commandTree[name]
		if len(c.subs) > 0 {
			fmt.Fprintf(&b, "complete -c rsap -n '__fish_seen_subcommand_from %s; and test (count (commandline -opc)) -eq 2' -a %q\n", name, strings.Join(c.subs, " "))
		}
		for _, f := range c.flags {
			if strings.HasPrefix(f, "--") {
				fmt.Fprintf(&b, "complete -c rsap -n '__fish_seen_subcommand_from %s' -l %s\n", name, strings.TrimPrefix(f, "--"))
			} else {
				fmt.Fprintf(&b, "complete -c rsap -n '__fish_seen_subcommand_from %s' -s %s\n", name, strings.TrimPrefix(f, "-"))
			}
		}
	}
	return b.String()
}
