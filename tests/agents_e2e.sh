#!/usr/bin/env bash
# PRD-37 on ONE host: sessions of Codex, fdx, onlybash and OpenCode, on two real daemons with fakes of these programs
# (internal/agent/testdata/fakeagent) and of claude. No model or gateway needed.
#   tests/agents_e2e.sh [WORKDIR]     (default /tmp/rsap-agents; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-agents}
PA=${AGENTS_PORT:-30797}
ALL="codex fdx onlybash opencode"
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "AGENTS FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 8 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
# a machine without the variables of the agents that the developer's shell may have
m() { local w=$1; shift; env -u CLAUDE_CODE_SESSION_ID -u XDG_RUNTIME_DIR -u CODEX_HOME -u FDX_SETTINGS -u OPENCODE_CONFIG_CONTENT ${SID:+CLAUDE_CODE_SESSION_ID=$SID} \
  PATH="$E/$w/bin:/usr/bin:/bin" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" FDX_RUNTIME_DIR="$E/$w/f" ONLYBASH_SOCKET_DIR="$E/$w/o" \
  RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 timeout 100 "$E/bin/rsap" "$@"; }
SID=""
stopall() { for s in $(m "$1" ls --json 2>/dev/null | python3 -c 'import json,sys
for e in json.load(sys.stdin)["entities"]:
    if e["id"].startswith(sys.argv[1]+"/") and e["status"] in ("busy","idle"): print(e["id"])' "$1" 2>/dev/null); do m "$1" stop "$s" --yes >/dev/null 2>&1 || true; done; }
cleanup() { SID=""; [ -x "$E/bin/rsap" ] || return 0; for w in a b; do stopall $w; m $w down >/dev/null 2>&1 || true; done; }
trap 'cleanup; pkill -f "^$E/.*(codex|fdx|onlybash|opencode)" || true; rm -rf "$E"' EXIT # sessions of the fakes outlive the daemons
rm -rf "$E"; mkdir -p "$E"/{a,b}/{state,.claude,bin,w} "$E/bin"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude &&
  go build -o "$E/bin/fakeagent" ./internal/agent/testdata/fakeagent) || fail "build"
ln -s ../../bin/claude "$E/a/bin/claude"          # b has no Claude Code
for n in $ALL fdx-session; do cp "$E/bin/fakeagent" "$E/b/bin/$n"; done
for n in codex onlybash; do cp "$E/bin/fakeagent" "$E/a/bin/$n"; done

agent() { # machine, calling session, type, prompt: what the model reads
  python3 -c 'import json,sys
print(json.dumps({"session_id":sys.argv[1],"cwd":"/","hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":sys.argv[2],"description":"t","prompt":sys.argv[3]}}))' "$2" "$3" "$4" | m "$1" hook pretooluse; }
until_() { local what=$1; shift; for _ in $(seq 100); do ! "$@" || return 0; sleep 0.2; done; fail "$what"; }
answers() { has "$(m a result "$1" 2>/dev/null || true)" "$2"; }
status() { m a ls --json | python3 -c 'import json,sys; print(next(e["status"] for e in json.load(sys.stdin)["entities"] if e.get("alias")==sys.argv[1]))' "$1"; }
is() { [ "$(status "$1")" = "$2" ]; }

say "a mesh of two: a has Claude Code, Codex and onlybash; b only the four others"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null
known() { has "$(m a machines --detail)" "opencode 1.19.6"; }
until_ "a does not learn which agents b has: $(m a machines --detail)" known

say "one session of each on b, started from a"
for n in $ALL; do (m a spawn remote --machine b --with "$n" --name "r-$n" --cwd "$E/b/w" --wait 30 "SAY hello from $n" >"$E/out.$n" 2>&1 || echo "failed" >>"$E/out.$n") & done; wait
for n in $ALL; do has "$(cat "$E/out.$n")" "hello from $n" || fail "spawn of $n: $(cat "$E/out.$n")"; done
m a ls | grep 'r-fdx ' | grep -q ' fdx$' || fail "ls does not name the agent: $(m a ls)"
RC=0; OUT=$(m a spawn local --with fdx --wait 0 x 2>&1) || RC=$?; [ $RC != 0 ] && has "$OUT" agent_missing || fail "fdx on a, which has none: $OUT"
RC=0; OUT=$(m a spawn remote --machine b --wait 0 x 2>&1) || RC=$?; [ $RC != 0 ] && has "$OUT" "no claude" || fail "Claude Code on b, which has none: $OUT"
RC=0; OUT=$(m a spawn local --with codex --mode bypassPermissions --wait 0 x 2>&1) || RC=$?; [ $RC != 0 ] || fail "approvals can be switched off: $OUT"

say "stop, and a message starts it again with its history"
for n in $ALL; do (m a stop "r-$n" --yes >/dev/null 2>&1; m a send --wait 40 "r-$n" "SAY back, $n" >"$E/out.$n" 2>&1 || true) & done; wait
for n in $ALL; do has "$(cat "$E/out.$n")" "back, $n" || fail "$n does not come back: $(cat "$E/out.$n")"
  has "$(m a result "r-$n" --turn 1)" "hello from $n" || fail "$n lost its first turn"; done

say "they write to each other, across machines"
m a spawn local --with codex --name l-codex --cwd "$E/a/w" --wait 20 "SAY here" >/dev/null || fail "spawn l-codex"
for n in codex fdx opencode; do
  m a send "r-$n" "CALL session_send {\"to\":\"l-codex\",\"message\":\"SAY greetings from r-$n\"}" >/dev/null 2>&1
  until_ "l-codex hears nothing from r-$n: $(m a result "r-$n" 2>&1)" answers l-codex "greetings from r-$n"
done
m a send r-onlybash "CALL send_message {\"to\":\"uds:$E/b/.rsap/peers/@l-codex.sock\",\"message\":\"SAY greetings from r-onlybash\"}" >/dev/null 2>&1
until_ "l-codex hears nothing from r-onlybash: $(m a result r-onlybash 2>&1)" answers l-codex "greetings from r-onlybash"

say "who may start sessions"
OUT=$(m a send --wait 30 r-codex 'CALL session_spawn {"prompt":"x","with":"codex"}'); has "$OUT" depth_exceeded || fail "a session without the right started one: $OUT"
for n in codex fdx opencode; do
  OUT=$(m a send --wait 30 "r-$n" "RUN RSAP_HOME=$E/b/.rsap $E/bin/rsap spawn local --with codex --wait 0 x" 2>/dev/null || true)
  has "$OUT" depth_exceeded || has "$OUT" "with the tool session_spawn" || fail "the shell of r-$n may start a session: $OUT"
done
OUT=$(m a spawn local --with codex --name boss --allow-spawn 1 --cwd "$E/a/w" --wait 40 'CALL session_spawn {"prompt":"SAY I am the child","with":"onlybash","name":"kid","seconds":20}') || fail "boss: $OUT"
has "$OUT" "I am the child" || fail "boss got no answer of its child: $OUT"
m a ls --tree | grep -A1 ' boss' | grep -q kid || fail "kid is not under boss: $(m a ls --tree)"
say "a repository: RSAP trusts the copy that it makes for onlybash, not the user's own"
mkdir "$E/repo"; git -C "$E/repo" init -q -b main; echo x >"$E/repo/f"; git -C "$E/repo" add f
git -C "$E/repo" -c user.name=t -c user.email=t@users.noreply.github.com commit -qm one
OUT=$(m a spawn remote --machine b --with onlybash --repo "$E/repo" --name copy --wait 30 "SAY in the copy") && has "$OUT" "in the copy" || fail "onlybash with --repo: $OUT"
RC=0; OUT=$(m a spawn local --with onlybash --cwd "$E/repo" --wait 0 "SAY no" 2>&1) || RC=$?
[ $RC != 0 ] && has "$OUT" not_trusted || fail "onlybash in a repository that is not trusted: $OUT"
RC=0; OUT=$(m a spawn local --with onlybash --allow-spawn 1 --wait 0 x 2>&1) || RC=$?; [ $RC != 0 ] && has "$OUT" not_supported || fail "onlybash with --allow-spawn: $OUT"

say "Claude Code starts one by its type, and is told the answer"
m a spawn local --name main --allow-spawn 1 --wait 10 x >/dev/null || fail "spawn main"
S=$(m a resolve main --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[1])')
MAIN=$(env PATH="$E/bin:$PATH" FAKE_STATE="$E/a/state" FAKE_CLAUDE_HOME="$E/a/.claude" claude agents --json --all | python3 -c 'import json,sys
print(next(a["sessionId"] for a in json.load(sys.stdin) if a["sessionId"].startswith(sys.argv[1])))' "$S")
OUT=$(agent a "$MAIN" RemoteFdxSession $'--machine b --name slow --wait 0\nSLEEP 2 SAY counted'); has "$OUT" "RemoteFdxSession" && has "$OUT" "Its answer will arrive" || fail "the spawn reply: $OUT"
told() { grep -q 'counted' "$E/a/state/argv.jsonl"; }
until_ "main is not told the answer of slow" told

say "a question for permission"
m a spawn local --with codex --name asks --cwd "$E/a/w" --wait 0 ASK >/dev/null || fail "spawn asks"
asking() { has "$(m a result asks 2>&1 || true)" needs_input; }
until_ "nobody sees that asks waits: $(m a result asks 2>&1)" asking
has "$(m a attach asks --json)" '"resume"' || fail "attach: $(m a attach asks --json)"

say "a restart of the daemon, and a killed agent"
m b restart >/dev/null; m a restart >/dev/null
until_ "l-codex is lost after a restart: $(m a ls)" is l-codex idle
until_ "r-opencode is lost after a restart: $(m a ls)" is r-opencode idle
has "$(m a send --wait 40 r-onlybash "SAY still here")" "still here" || fail "r-onlybash after a restart"
PID=$(python3 - "$E/a/.rsap/agents" <<'PY'
import glob,json,sys
for f in glob.glob(sys.argv[1]+"/*/session.json"):
    s=json.load(open(f))["session"]
    if s["name"].endswith("l-codex"): print(s["pid"])
PY
)
kill -9 "$PID"; until_ "l-codex counts as running after its end" is l-codex stopped
has "$(m a send --wait 40 l-codex "SAY risen")" risen || fail "l-codex does not start again"

say "nothing is left running"
stopall a; stopall b; m a down >/dev/null; m b down >/dev/null; sleep 1
LEFT=$(pgrep -af "$E/[ab]/bin/(codex|fdx|opencode)" || true); [ -z "$LEFT" ] || fail "still running: $LEFT"
echo "AGENTS PASS"
