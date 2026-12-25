#!/usr/bin/env bash
# PRD-27 on ONE host: rsap log, following across the mesh, redaction, --raw, stuck sessions and the attach hint, on two
# real daemons with a fake claude. No Claude Code or gateway needed.
#   tests/inspect_e2e.sh [WORKDIR]     (default /tmp/rsap-inspect; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-inspect}
PA=${INSPECT_PORT:-30827}
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "INSPECT FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 8 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
m() { local w=$1; shift; env -u CLAUDE_CODE_SESSION_ID ${SID:+CLAUDE_CODE_SESSION_ID=$SID} PATH="$E/bin:$PATH" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" \
  FAKE_STATUS=1 FAKE_LISTEN=1 RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 timeout 100 "$E/bin/rsap" "$@"; }
SID=""; READER=""; WRITER=""
cleanup() { SID=""; for p in $READER $WRITER; do kill "$p" 2>/dev/null || true; done
  for w in a b; do
    [ -x "$E/bin/rsap" ] || continue
    for s in $(m "$w" ls --json 2>/dev/null | python3 -c 'import json,sys
for e in json.load(sys.stdin)["entities"]:
    if e["id"].startswith(sys.argv[1]+"/") and e["status"] in ("busy","idle","starting"): print(e["id"])' "$w" 2>/dev/null); do m "$w" stop "$s" --yes >/dev/null 2>&1 || true; done
    m "$w" down >/dev/null 2>&1 || true; done; }
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b}/{state,.claude} "$E/bin"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude) || fail "build"

file() { # the transcript of an alias on its machine
  local short; short=$(m "$1" resolve "@$2" --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[1])')
  ls "$E/$1/.claude/projects"/*/"$short"*.jsonl; }
wait_for() { # seconds, what, command...
  local end=$((SECONDS+$1)) what=$2; shift 2; until "$@"; do [ $SECONDS -lt $end ] || fail "$what"; sleep 0.2; done; }
setting() { printf '[inspect]\n%s\n' "$2" > "$E/$1/.rsap/config.toml"; m "$1" config reload >/dev/null || fail "config reload"; }

say "a mesh of two, a parent on a, and a session on b"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null
m a spawn local --name boss --allow-spawn 1 --wait 10 "x" >/dev/null || fail "spawn boss"
SID=$(basename "$(file a boss)" .jsonl)
m a spawn remote --machine b --name worker --wait 10 "count the birds" >/dev/null || fail "spawn worker"
F=$(file b worker)

say "rsap log: the last records, one turn, and no more"
OUT=$(m a log worker) || fail "log"
has "$OUT" "count the birds" && has "$OUT" "== tool Noop" && has "$OUT" "== turn ended" || fail "log: $OUT"
[ "$(m a log worker -n 1)" = "== turn ended after 100ms" ] || fail "log -n 1: $(m a log worker -n 1)"
has "$(m a log worker --turn 1)" "count the birds" || fail "log --turn 1"
if OUT=$(m a log worker --turn 7 2>&1); then fail "turn 7: $OUT"; fi
has "$OUT" "there is no turn 7" || fail "turn 7: $OUT"

say "credentials and control characters: hidden in text, on a terminal, and only --raw into a pipe has them"
python3 - "$F" <<'PY'
import json, sys
f = open(sys.argv[1], "ab")
f.write(json.dumps({"type": "assistant", "message": {"content": [{"type": "text", "text": "token=abcdefgh1234 \x1b]0;owned\x07 \x1b[2J"}]}}).encode() + b"\n")
f.write(b'{"type":"user","x":"\x1b[31m","message":{"content":"red \xc2\x9b31m"}}\n')
PY
OUT=$(m a log worker -n 2)
has "$OUT" "[redacted]" && has "$OUT" '\x1b[2J' || fail "log: $OUT"
if has "$OUT" abcdefgh || has "$OUT" $'\x1b'; then fail "it leaks: $OUT"; fi
RC=0; OUT=$(m a log worker --raw 2>&1) || RC=$?; [ $RC = 7 ] && has "$OUT" "inspect.raw = true in config.toml on b" || fail "--raw is on by default: $RC $OUT"
m b log worker -n 2 --raw > "$E/raw" || fail "--raw on the machine of the session"; tail -n 2 "$F" | cmp - "$E/raw" || fail "--raw on b is not the file"
setting b "raw = true"
m a log worker -n 2 --raw > "$E/raw"; tail -n 2 "$F" | cmp - "$E/raw" || fail "--raw is not the file"
HOME="$E/a" RSAP_HOME="$E/a/.rsap" python3 - "$E/bin/rsap" <<'PY' || fail "a control character reached the terminal"
import os, pty, sys
for args in (["-n", "2"], ["-n", "2", "--raw"]):
    pid, fd = pty.fork()
    if pid == 0:
        os.execv(sys.argv[1], [sys.argv[1], "log", "worker"] + args)
    out = b""
    while True:
        try:
            b = os.read(fd, 65536)
        except OSError:
            break
        if not b:
            break
        out += b
    os.waitpid(pid, 0)
    if b"\\x1b" not in out and b"u001b" not in out or b"\x1b" in out or b"\xc2\x9b" in out:
        sys.exit("%s: %r" % (args, out))
PY

say "log -f --raw while the owner's daemon restarts and the session is resumed: the file, byte for byte"
m a log worker -f -n 100000 --raw > "$E/followed" 2> "$E/notes" & READER=$!
wait_for 20 "nothing is followed" cmp -s "$F" "$E/followed"
python3 - "$F" <<'PY' &
import json, random, sys, time
random.seed(7)
for i in range(400):
    line = json.dumps({"type": "assistant", "n": i, "message": {"content": [{"type": "text", "text": "x" * random.choice([5, 500, 300000 if i % 97 == 0 else 50])}]}}).encode() + b"\n"
    cut = random.randrange(len(line))
    with open(sys.argv[1], "ab", buffering=0) as f:  # in two halves
        f.write(line[:cut]); time.sleep(0.01); f.write(line[cut:])
    time.sleep(0.01)
PY
WRITER=$!
sleep 1; m b down >/dev/null; sleep 1; m b up >/dev/null
wait "$WRITER" || fail "the writer"; WRITER=""
m b stop worker --yes >/dev/null || fail "stop worker"
m a send --wait 60 worker "and now the fish" >/dev/null || fail "resume worker"
wait_for 60 "the copy is not the file ($(wc -c < "$F") and $(wc -c < "$E/followed") bytes)" cmp -s "$F" "$E/followed"
has "$(cat "$E/notes")" "b cannot be reached" && has "$(cat "$E/notes")" "b is back" || fail "the notes: $(cat "$E/notes")"
grep -q "and now the fish" "$E/followed" || fail "the resumed turn"

say "a reader that goes frees its place at once"
setting b $'raw = true\nmax_streams = 1'
if OUT=$(m a log worker -f 2>&1); then fail "a second reader: $OUT"; fi
has "$OUT" too_many_streams || fail "a second reader: $OUT"
kill "$READER"; wait "$READER" || true; READER=""
m a log worker -f -n 1 > "$E/second" 2>&1 & READER=$!
wait_for 10 "the place is not free: $(cat "$E/second")" grep -q "^== " "$E/second"
kill "$READER"; wait "$READER" || true; READER=""

say "inspect.raw = false on b counts for a, and every read is in b's audit trail"
setting b "raw = false"
RC=0; OUT=$(m a log worker --raw 2>&1) || RC=$?; [ $RC = 7 ] && has "$OUT" raw_off || fail "--raw: $RC $OUT"
m a log worker -n 1 >/dev/null || fail "log without --raw"
m a peek worker >/dev/null || fail "peek"
python3 - "$E/b/.rsap/audit.log" <<'PY' || fail "the audit trail"
import json, sys
got = [(e["actor_machine"], e["detail"], e["result"]) for e in map(json.loads, open(sys.argv[1])) if e["op"] == "inspect"]
for want in [("a", "raw log, last 20", "refused"), ("a", "log, last 1", "ok"), ("a", "peek", "ok"), ("a", "log, turn 1", "ok"), ("a", "raw log, last 100000, following", "ok")]:
    if want not in got:
        sys.exit("%s is not in %s" % (want, got))
PY

say "a session that writes nothing in its turn: ls and its parent say so, and it goes on"
setting b 'stuck_after = "2s"'
FAKE_TURN_DELAY_MS=600000 m b down >/dev/null; FAKE_TURN_DELAY_MS=600000 m b up >/dev/null
for _ in $(seq 50); do m a policy show worker >/dev/null 2>&1 && break; sleep 0.2; done
m a spawn remote --machine b --name sleeper --wait 0 "sleep" >/dev/null || fail "spawn sleeper"
echo '{"type":"assistant","timestamp":"2026-01-01T12:03:04Z","message":{"content":[{"type":"tool_use","id":"t","name":"Bash","input":{"command":"make world"}}]}}' >> "$(file b sleeper)"
stuck() { has "$(m a ls)" "[stuck? nothing written for"; }
wait_for 20 "ls does not say it: $(m a ls)" stuck
told() { grep -rqF "$1" "$E/a/.claude/projects"; }
wait_for 20 "the parent does not hear of it" told "Bash make world, since 12:03:04 UTC"
sleep 3
[ "$(cat "$E"/a/.claude/projects/*/"$SID".jsonl | grep -c 'make world, since')" = 1 ] || fail "the parent hears of it more than once"
has "$(m a peek sleeper)" "working" || fail "it was stopped: $(m a peek sleeper)"

say "attach to a session of another machine: the ssh command"
if OUT=$(m a attach sleeper 2>&1); then fail "attach: $OUT"; fi
has "$OUT" "ssh -t b '\$SHELL -lc \"rsap attach sleeper\"'" || fail "attach: $OUT"
echo "INSPECT E2E OK"
