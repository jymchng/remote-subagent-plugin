# Hook capture spike (Wave 0)

`plugin/` registers a `command` hook on 18 events that appends each event's stdin JSON to
`$HOOKCAP_DIR/events.jsonl`. `captured/` holds one redacted payload per event/tool, taken from a
real `claude -p` 2.1.339 run against the gateway (Bash call, general-purpose Agent call, and an
Agent call for an unknown subagent type).

Run: `HOOKCAP_DIR=/tmp/hookcap claude -p --plugin-dir ./plugin --model gpt-6-luna "<prompt>"`.
Events registered but **not observed** in that run (no trigger): `PermissionRequest`,
`PermissionDenied`, `StopFailure`, `Notification`, `PreCompact`, `CwdChanged`, `TaskCreated`,
`TaskCompleted`. The `deny` path of our own PreToolUse hook is in `../httphook/`.
