@AGENTS.md

## Claude Code specifics

- Load the plugin from this checkout: `claude --plugin-dir /path/to/remote-subagent-plugin`.
  Installed copies live in `~/.rsap/plugin`. After changing `rsap/`, re-run the setup
  script or copy the files there, then `rsap restart local|remote`.
- Test against the local gateway:
  `ANTHROPIC_BASE_URL=http://localhost:4000 ANTHROPIC_AUTH_TOKEN=dummy claude -p --model gpt-6-luna …`.
- To see how a tool call is rendered, run interactive `claude` inside `tmux` and use
  `tmux capture-pane`. `-p` output does not show tool labels.
- Publishing: the public repo is <https://github.com/jymchng/remote-subagent-plugin>
  (push with `gh`/`git`). The README's `curl -fsSL` commands download from its
  `main` branch, so a change to `scripts/` reaches users only after a push.
- Never run `claude --bg` with `-p`: Claude Code refuses the combination.

## Go (v2) specifics

- Build and test: `go vet ./... && go test -race ./...` (about 5 minutes; `internal/cli` and `internal/daemon`
  run the real binary). Pre-release checks: `staticcheck ./...`, `govulncheck ./...`.
- Install a build into a throwaway home to try it: `HOME=/tmp/h RSAP_HOME=/tmp/h/.rsap bash scripts/install.sh
  --version v2.0.0-rc2 --yes --name test --no-service`, then `rsap down` and delete `/tmp/h`.
- Live scripts against the gateway: `tests/w1_e2e.sh`, `tests/w2_e2e.sh` (model `gpt-6-luna`).
- Do not leave `/tmp/rsap-*` directories behind: `/tmp` is a RAM disk shared with other projects and the
  spawn guard fails tests when it is nearly full.
- Releasing: bump `.claude-plugin/plugin.json`, merge, then `git tag -a vX.Y.Z` and push the tag. If the
  workflow fails, nothing is published; fix, merge and re-push the tag.
