@AGENTS.md

## Claude Code specifics

- Load the plugin from this checkout: `claude --plugin-dir /path/to/remote-subagent-plugin` (needs `rsap` installed).
- To see how a tool call is rendered, run interactive `claude` inside `tmux` and use `tmux capture-pane`.
  `-p` output does not show tool labels.
- Publishing: the public repo is <https://github.com/jymchng/remote-subagent-plugin> (push with `gh`/`git`). The
  README's `curl -fsSL` commands download from the website, which Netlify builds from `main`, so a change to
  `scripts/install.sh` reaches users only after a merge into `main`.
- Never run `claude --bg` with `-p`: Claude Code refuses the combination.

## Go specifics

- Build and test locally: `go vet ./...`, `go build ./...` and `go test` for the packages you changed. The full
  suite (`go test -race ./...`, staticcheck, govulncheck) runs in CI only, never on this machine.
- Install a build into a throwaway home to try it: `HOME=/tmp/h RSAP_HOME=/tmp/h/.rsap bash scripts/install.sh
  --yes --name test --no-service`, then `rsap down` and delete `/tmp/h`.
- The development environment (gateway, model, machines, temporary files) is described in `PRIVATE_RULES.md`. It,
  `REQUIREMENTS.md`, `PROGRESS.md` and `ANSWERS.md` exist only in the development workspace, never in Git: see
  "Workspace files that are not in Git" in `AGENTS.md`.
- Branches: feature branches → `dev` → `main`. Releasing: bump `.claude-plugin/plugin.json` and `website/src/lib/site.ts` on `dev`, merge `dev`
  into `main` by pull request, then `git tag -a vX.Y.Z` on that merge and push the tag. If the workflow fails,
  nothing is published; fix on `dev`, merge again and tag the new commit.
