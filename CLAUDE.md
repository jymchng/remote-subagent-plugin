@AGENTS.md

## Claude Code specifics

- Load the plugin from this checkout: `claude --plugin-dir /path/to/remote-subagent-plugin`.
  Installed copies live in `~/.rsap/plugin`. After changing `rsap/`, re-run the setup
  script or copy the files there, then `rsap restart local|remote`.
- Test against the local gateway:
  `ANTHROPIC_BASE_URL=http://localhost:4000 ANTHROPIC_AUTH_TOKEN=dummy claude -p --model gpt-6-luna …`.
- To see how a tool call is rendered, run interactive `claude` inside `tmux` and use
  `tmux capture-pane`. `-p` output does not show tool labels.
