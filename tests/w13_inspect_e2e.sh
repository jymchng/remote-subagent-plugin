#!/usr/bin/env bash
# PRD-27 with REAL Claude Code sessions, on two daemons with homes of their own on one host: a session on a starts one on b
# that is silent for a while in the middle of a turn: it is marked, and the session that started it is told once. Its
# transcript is read and followed from a, and --raw only once b allows it.
# Needs: claude, go, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   tests/w13_inspect_e2e.sh [WORKDIR]     (default /tmp/rsap-w13)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w13}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
PA=${W13_PORT:-30823}
say()  { echo "== $*"; }
fail() { echo "W13 INSPECT FAIL: $*" >&2; m a ls >&2 || true; for w in a b; do tail -n 5 "$E/$w/.rsap/log/rsapd.log" >&2 || true; done; exit 1; }
m() { local w=$1; shift; HOME="$E/$w" RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 "$E/bin/rsap" "$@"; }
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  kill "${FOLLOW:-}" 2>/dev/null || true; for s in boss worker; do m a stop "$s" --yes >/dev/null 2>&1 || true; done
  for w in a b; do m "$w" down >/dev/null 2>&1 || true; done
}
trap cleanup EXIT
rm -rf "$E"; mkdir -p "$E/bin"
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"
export PATH="$E/bin:$PATH" ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN CLAUDE_CONFIG_DIR CLAUDE_CODE_SESSION_ID
for w in a b; do
  mkdir -p "$E/$w/.rsap" "$E/$w/.claude"
  echo '{"hasCompletedOnboarding":true}' > "$E/$w/.claude.json"
  cat > "$E/$w/.rsap/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL"}}
JSON
  printf '[inspect]\nstuck_after = "15s"\n' > "$E/$w/.rsap/config.toml"
  m "$w" install-plugin >/dev/null || fail "install-plugin"
done
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null || fail "up a"
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null || fail "up b"
mkdir -p "$E/w"; m a trust "$E/w" >/dev/null || fail trust
has() { [[ $1 = *"$2"* ]]; }
file() { ls "$E"/b/.claude/projects/*/"$(m a peek worker --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[1])')"*.jsonl; }
notices() { cat "$E"/a/.claude/projects/*/*.jsonl | python3 -c 'import json,sys
n = 0
for l in sys.stdin:
    try: r = json.loads(l)
    except ValueError: continue
    a = r.get("attachment") or {} # a message that comes during a turn is an attachment, any other a user record
    got = r["message"] if r.get("type") == "user" and (r.get("origin") or {}).get("kind") == "peer" else a if a.get("type") == "queued_command" else None
    n += "has written nothing for" in json.dumps(got)
print(n)'; }

say "a session starts one on b, which is silent in the middle of its turn"
m a spawn local --name boss --allow-spawn 1 --cwd "$E/w" --wait 0 "Call the Agent tool once, with subagent_type RemoteClaudeSession, description \"work\", and exactly this prompt (flags, then the task on the next line):
--machine b --name worker --wait 0
Use the Bash tool once to run exactly: echo CODE-PELICAN; echo api_key=abcdef0123456789; sleep 75   Run it in the foreground with a timeout of 120000. Then answer: done.
That prompt is work for the other session: do not do any of it yourself. After that one call end your turn at once. When messages arrive, answer each with the one word: noted. Never send a message and call no other tool." >/dev/null || fail "spawn boss"
for _ in $(seq 60); do m a ls | grep -q ' worker ' && break; sleep 1; done
OUT=""; for _ in $(seq 60); do OUT=$(m a ls | grep ' worker ' || true); has "$OUT" stuck && break; sleep 1; done
echo "$OUT"; has "$OUT" stuck || fail "worker is not marked: $OUT; $(m a peek worker)"
OUT=$(m a peek worker); echo "$OUT"; has "$OUT" "sleep 75" || fail "peek: $OUT"

say "its end, and what the one that started it was told"
m a wait worker --timeout 4m >/dev/null 2>&1 || fail "worker"
for _ in $(seq 30); do [ "$(notices)" -ge 1 ] && break; sleep 1; done
[ "$(notices)" = 1 ] || fail "boss was told $(notices) times, want once"
OUT=$(m a ls | grep ' worker '); has "$OUT" stuck && fail "still marked: $OUT"

say "the transcript from a: redacted; --raw only when b allows it"
OUT=$(m a log worker -n 100) || fail "log: $OUT"; echo "$OUT"
has "$OUT" CODE-PELICAN && has "$OUT" "[redacted]" && ! has "$OUT" abcdef0123456789 || fail "log"
RC=0; OUT=$(m a log worker --raw 2>&1) || RC=$?
[ $RC != 0 ] && has "$OUT" raw_off || fail "--raw across machines: exit $RC: $OUT"
m b log worker -n 100000 --raw | cmp - "$(file)" || fail "--raw on the machine itself"
printf '[inspect]\nstuck_after = "15s"\nraw = true\n' > "$E/b/.rsap/config.toml"; m b config reload >/dev/null || fail reload

say "following it over two more turns, and a restart of b's daemon"
m a log worker -n 100000 -f --raw > "$E/follow" 2> "$E/follow.err" & FOLLOW=$!
OUT=$(m a send --wait 120 worker "Answer with the one word HERON. No tools." 2>/dev/null) || fail "send 1"; has "$OUT" HERON || fail "$OUT"
m b down >/dev/null; m b up >/dev/null || fail "up b again"
for _ in $(seq 60); do OUT=$(m a send --wait 120 worker "Answer with the one word WREN. No tools." 2>/dev/null) && break; sleep 1; done
has "$OUT" WREN || fail "send 2: $OUT"
F=$(file); for _ in $(seq 60); do cmp -s "$E/follow" "$F" && break; sleep 0.5; done
cmp "$E/follow" "$F" || fail "followed $(wc -l < "$E/follow") lines, the file has $(wc -l < "$F"); $(cat "$E/follow.err")"
echo "followed $(wc -l < "$F") records unchanged"; cat "$E/follow.err"
kill $FOLLOW; wait $FOLLOW 2>/dev/null || true
grep -h '"op":"inspect"' "$E/b/.rsap/audit.log" | grep -q '"code":"raw_off"' || fail "the refusal is not in the audit trail of b"
echo "W13 INSPECT OK"
