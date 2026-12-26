# PRD-16: CLI and operations

## Summary

`rsap` is one binary. It is the daemon (`rsap serve`), the operator CLI and, in fallback
mode, the hook client. This PRD fixes the command set, configuration, lifecycle and
exit codes.

## Motivation

Operators need to build and manage a mesh with a handful of memorable commands, and
scripts need stable, machine-readable output.

## Requirements

- P16-R1. **Commands**

| Command | Purpose |
|---|---|
| `rsap up` / `down` / `restart` | start (background), stop, restart the daemon |
| `rsap serve` | daemon in the foreground (systemd/launchd) |
| `rsap status` | daemon, mesh, cert, spool, claude version health |
| `rsap mesh init|token|join|revoke|unrevoke|ls|seeds|tag|signer` | membership (PRD-04, 05) |
| `rsap machines [--detail]` | inventory (PRD-15) |
| `rsap ls [--machine --role --json --discovered]` | entities (PRD-07, 10) |
| `rsap spawn local|remote …` | spawn from the shell (PRD-12, 13) |
| `rsap stop|resume <addr>` | session lifecycle (PRD-11) |
| `rsap send <addr> <text>` / `rsap tail [<addr>]` | message by hand, watch traffic (PRD-08) |
| `rsap alias set|rm|ls`, `rsap resolve <addr>` | aliases (PRD-03) |
| `rsap spool ls|stats|purge` | spool (PRD-09) |
| `rsap doctor [--hooks|--wire|--fix]` | self-checks and fixes |
| `rsap top` | live view (PRD-18) |
| `rsap install-plugin` | write hooks and plugin files for Claude Code |
| `rsap version` | build, protocol, tested Claude range |

- P16-R2. **Machine-readable output.** Every listing command has `--json` (stable schema,
  versioned). Human output is for terminals only.
- P16-R3. **Control plane.** The CLI talks to the daemon over the admin UDS
  (`~/.rsap/rsapd.sock`, 0600) with a small length-prefixed protobuf or JSON-RPC protocol.
  Commands that need no daemon (`mesh init`, `version`, `doctor`) work without one.
- P16-R4. **Config.** `~/.rsap/config.toml` (override `RSAP_HOME`). Every setting has a
  default, an environment override `RSAP_<SECTION>_<KEY>` and appears in `rsap config
  show`. Unknown keys are an error, so typos are caught. Hot-reload on `SIGHUP` for
  non-structural settings (limits, weights, log level).
- P16-R5. **Exit codes.** 0 ok, 1 generic, 2 usage, 3 already running, 4 daemon not running,
  5 not in a mesh, 6 not found, 7 permission or auth, 8 timeout.
- P16-R6. **Lifecycle.** `up` daemonises (re-executes itself detached) and waits until
  `/v2/healthz` and the admin socket answer, up to 10 s. `down` sends SIGTERM and waits for
  drain, tolerating a daemon that is already gone (existing lesson in AGENTS.md).
  Sessions are not stopped by `down` (PRD-11 P11-R8).
- P16-R7. **Service files.** `rsap install-service` writes a systemd user unit or a launchd
  plist and enables it, so the mesh survives reboot.
- P16-R8. **Upgrade.** `rsap upgrade` downloads and verifies the new release (PRD-17),
  swaps the binary atomically and restarts. A mixed-version mesh works within the same
  `proto_min..proto_max` window (PRD-06 P06-R9).
- P16-R9. **Shell completion** for bash, zsh and fish (`rsap completion <shell>`).
- P16-R10. **Safety prompts.** Destructive commands (`revoke`, `spool purge`, `stop`) ask
  for confirmation on a TTY and need `--yes` otherwise.
- P16-R11. **Startup speed.** `rsap version` and `rsap send` start in < 20 ms.
- P16-R12. **No stdout noise from the daemon** unless `--foreground`. Logs go to
  `~/.rsap/log/rsapd.log` (rotated, PRD-18).

## Design

Cobra-style subcommand tree written on the standard `flag` package (no dependency).
`internal/cli` holds parsing, `internal/daemon` holds the admin handlers, so tests call
handlers without a process.

## Acceptance criteria

- Every command in P16-R1 has `--help`, a golden test and a documented exit code.
- `rsap up && rsap status && rsap down` works from a clean `RSAP_HOME` in a temp dir.
- A typo in `config.toml` makes `serve` exit 2 with the line number.
- `rsap status --json` output validates against its JSON schema.

## W1 implementation notes

Built in `internal/cli` (`cmds.go`, `doctor.go`, `doctor_hooks.go`) and `internal/daemon/admin.go`
(admin ops `spawn` and `stop`). Tested with the real binary and the fake claude
(`internal/cli/cli_test.go`).

- `rsap spawn local [--name ALIAS] [--model M] [--mode MODE] [--agent TYPE] [--cwd DIR]
  [--wait SECONDS] [--json] "<prompt>"`. It goes through the same `spawnerAdapter` as the
  PreToolUse hook. Mode defaults to `auto`, the alias to `<machine>-local-<4hex>`, `--wait`
  to 20 s (0 returns at once). It prints alias, id, label, mode, model and agent read back
  from the transcript (or "pending"), the `uds:` and `@alias` addresses and the first reply.
  `--machine` is refused with the D16 rule. `spawn remote` is refused until W2.
- `rsap stop <addr> [--yes] [--json]` resolves IDs, aliases, `@alias` and `uds:` peer paths.
  A foreground (`fg`) session is refused (exit 7). Without `--yes`, a terminal gets a
  `[y/N]` prompt and anything else is refused (exit 7, P16-R10). Not found exits 6. An
  already stopped session is a no-op. The registry status becomes `stopped`.
- `rsap doctor [--json] [--wire] [--fix] [--hooks FILE...]` checks the daemon, `claude` and its version
  (warn outside 2.1.332-2.1.358), modes of `RSAP_HOME`, `hook.token` and the admin socket,
  the hook port file and `GET /v2/healthz`, the Claude sessions directory, and free RAM and
  disk against the spawn guard minimums. It runs with the daemon down. `--hooks` lints a
  Claude Code `hooks.json`: FAIL on invalid JSON or an http SessionStart hook (P14-R2a),
  WARN on a PreToolUse matcher that misses `Agent` or a `$VAR` header not in
  `allowedEnvVars`. Exit 0 unless a check failed.
  `--wire` (`doctor_wire.go`) needs no daemon or model and never touches `RSAP_HOME`. It reads
  `<ClaudeHome>/sessions/<pid>.json` read only (never `*.key`; files of dead pids are
  skipped) and WARNs per live entry for each missing or mistyped field of pid, sessionId,
  cwd, procStart, kind, messagingSocketPath, version and status, naming the Claude version
  that wrote it. It round-trips a synthetic cross-session line through `internal/wire` (Parse,
  RewriteFrom, Parse; a duplicate top-level `from` must not survive), then sends one through
  the real `internal/router` with an in-memory registry to a throwaway unix socket and checks
  the delivered `from`, `from-name` and body. Those wire failures are FAIL. It also reports
  `claude --version` against 2.1.332-2.1.358 (WARN outside, FAIL when claude is missing).
  `--fix` (`doctor_fix.go`) applies only safe, reversible repairs, prints each one (or
  `--json` `fixed` and `fix_refused`), then re-runs the checks (`before` holds the first
  run): creates `RSAP_HOME` with 0700 or chmods it to 0700; chmod 0600 on top-level files in
  it that group or others can access (hook.token, the admin socket, logs); removes
  `hook.port` and `rsapd.pid` only when the admin socket refuses connections and the pid is
  gone (a live pid is reported and left alone); and, with `--hooks FILE`, rewrites SessionStart
  hooks of type `http` to type `command` running `<absolute rsap> hook sessionstart`, after
  writing `FILE.bak` (refused if it exists). It never starts or stops the daemon, deletes
  nothing else, needs no confirmation (every step is a permission or stale-file fix, or has
  a backup), and a second run does nothing. Invalid JSON is left for the human.
- Exit codes used: 2 usage (including bad alias, `--machine`), 4 daemon down, 6 not found,
  7 refused (foreground session, no confirmation), 8 timeout, 1 anything else. `--json`
  errors carry the stable `code`.

## W6 implementation notes

Built after 2.3.1: admin ops in `internal/daemon/adminops.go`, commands in `internal/cli/opscmds.go` and
`completion.go`, tests in `adminops_test.go` (three real daemons) and `opscmds_test.go` (the real binary).

- `rsap machines [--detail] [--json]`: one row per member: free and total RAM and disk, load, sessions
  busy/idle/other (counted from the shared registry, so they match `rsap ls`), tags. `--detail` adds effective CPUs,
  CPU use, load 1/5/15, OS and arch, Claude version and SWIM round-trip time. A member whose inventory has not
  arrived yet is listed as such.
- `rsap resolve <addr> [--json]`: the session an address leads to (ID, alias, machine, label, role, status, `uds:`
  address, whether it is local), or broadcast and `@machine:` targets. Not found exits 6.
- `rsap alias ls|set <addr> <alias>|rm <addr> [--json]`: only the machine that owns a session changes its alias
  (another exits 7 and names the owner). A new alias is validated like `--name` (exit 2), refused when a registry
  holds it, and reserved through the same mesh-wide quorum as a spawn (P07-R4); the registry change then reaches
  every member. Recorded as `alias_set` in the audit trail. The Claude session's own `--name` is not changed.
- `rsap resume <addr> [message] [--json]`: a stopped background session is sent the message (default: a note that
  it was resumed); the router's waker on its owner runs `claude --bg --resume` (P11-R7). A session that is not
  stopped is left alone (exit 0); a foreground session exits 7.
- `rsap tail [<addr>] [-n N] [--json]`: streams the span events of `Tracer` (ingress, spooled, link_sent,
  owner_recv, delivered, acked, spawn_start, spawn_done) from `Tracer.Subscribe`, a non-blocking watcher list (a
  slow watcher loses events, the emitter never waits). Only metadata: IDs, peers, results and sizes, never a line.
- `rsap spool ls|stats [--json]`, `rsap spool purge (<addr>|--all) [--yes] [--json]`: the durable queue of
  messages for other machines. Outside a mesh there is none (exit 5). Purge first counts (a dry run), then asks
  (P16-R10), then drops; a session that is gone can still be named by its ID. Recorded as `spool_purge`.
- `rsap config show [--json]`: every environment setting the daemon and CLI read, its value and its source
  (env, file or default), plus `claude-settings.json` and `mesh.json`. There is no `config.toml` yet (P16-R4).
- `rsap completion bash|zsh|fish` (P16-R9), generated from one command table that a test keeps equal to `Run`.
- `rsap mesh revoke` asks like `stop` (P16-R10); `unrevoke` only lifts a block and does not ask.
- Exit codes added: 5 not in a mesh (spool); 7 also for `not_owner` and a missing confirmation.

## W6 completion notes

Built after 2.5.1, the PRD-16 items still open: `internal/config` (`config.go`, `toml.go`), `internal/daemon/reload.go`,
`internal/cli/settings.go`, `help.go`, `internal/lazyre`, `docs/schemas/status.schema.json`, `link.SetWeights`.

- P16-R4: `RSAP_HOME/config.toml`, parsed by a standard-library reader of the TOML subset it needs (one-level
  sections, strings, integers, booleans, one-line string arrays). Settings: `machine.name|tags`, `claude.bin|home`,
  `hook.addr`, `limits.max_entities`, `spool.min_free`, `log.level|payloads`, `obs.off`, `metrics.port|addr`,
  `otel.endpoint`, `upgrade.repo`, `link.weight_reg|msg|rpc|bulk`. Precedence: default, `config.json` (observability keys, kept for existing
  installs), `config.toml`, environment (`RSAP_<SECTION>_<KEY>`, then the older names). Unknown keys, types and
  values are errors with the line; `serve` and `up` exit 2, `config check` and `config show` too.
- Hot reload: SIGHUP and `rsap config reload` (admin op `reload`) apply the non-structural settings
  (`limits.max_entities`, `spool.min_free`, `link.weight_reg|msg|rpc|bulk`, `log.level`, `log.payloads`), only when
  the file changed them since the last load (so a reload does not undo `rsap log-level`). Structural changes are
  reported until a restart; an invalid file applies nothing. The weights are the link's weighted round-robin shares
  (P06-R5, default REG 1, MSG 4, RPC 2, BULK 1; `link.SetWeights`), process-wide and effective from the next frame on
  every link; they only matter when several classes have frames queued.
- Acceptance: every command has `--help` with its exit codes and a golden file; `rsap up && rsap status && rsap
  down` from a clean temporary `RSAP_HOME` is what every CLI test does; a typo makes `serve` exit 2 with the line
  (`TestConfigTypoStopsServeWithTheLine`); `rsap status --json` validates against `docs/schemas/status.schema.json`
  (`TestStatusJSONMatchesSchema`, both running and not).
- P16-R11: `TestStartupSpeed` takes the median of 15 runs of `rsap version` and `rsap send` minus a `/bin/true`
  baseline. On the shared development host: 15 to 17 ms median with a 2 ms baseline. Package initialisation was
  about 12 ms, mostly regular expressions with bounded repeats; they now compile on first use (about 6 ms).

## Risks

- Large CLI surface. The e2e covers each command at least once.

## Open questions

- None.
