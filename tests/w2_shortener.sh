#!/usr/bin/env bash
# The REQUIREMENTS.md #23 scenario on the Go mesh, with REAL Claude Code: a foreground `claude -p` on
# alpha starts a [REMOTE] session on beta (RemoteClaudeSession, over the real mTLS link) and asks it to
# build a FastAPI URL shortener with at least 50% test coverage. Then we verify on beta's disk:
#   - the project exists in the remote session's working directory,
#   - `pytest --cov` over it passes and reports at least 50% coverage (run by THIS script, not
#     taken from what the model says).
# Needs: claude, go, uv (for fastapi/pytest/pytest-cov), and the gateway at $GATEWAY serving $MODEL.
# This takes several minutes: the remote model builds the app. WORKDIR is WIPED; do not edit this
# script while it runs.
#   tests/w2_shortener.sh [WORKDIR]    (default /tmp/rsap-w2s)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w2s}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
export ANTHROPIC_AUTH_TOKEN=${ANTHROPIC_AUTH_TOKEN:-dummy}
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
fail() { echo "W2 SHORTENER FAIL: $*" >&2; exit 1; }
say()  { echo "== $*"; }
cleanup() {
  for m in alpha beta; do
    [ -x "$E/bin/rsap" ] || continue
    for id in $(HOME=$E/$m/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin) if a.get("kind")=="background"]' 2>/dev/null); do
      HOME=$E/$m/home claude stop "$id" >/dev/null 2>&1 || true
    done
    HOME=$E/$m/home RSAP_HOME=$E/$m/home/.rsap "$E/bin/rsap" down >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT
[ -d "$E" ] && cleanup
rm -rf "$E"; mkdir -p "$E/bin"
for m in alpha beta; do mkdir -p "$E/$m/home/.claude" "$E/$m/home/proj" "$E/$m/home/.rsap"; done
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"
declare -A PORT=( [alpha]=47421 [beta]=47422 ); declare -A MESHPORT=( [alpha]=18651 [beta]=18653 )
m() { local who=$1; shift
  HOME=$E/$who/home RSAP_HOME=$E/$who/home/.rsap RSAP_MACHINE=$who RSAP_HOOK_ADDR=127.0.0.1:${PORT[$who]} \
  ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL "$@"; }
for who in alpha beta; do
  echo "{\"env\":{\"ANTHROPIC_BASE_URL\":\"$GATEWAY\",\"ANTHROPIC_AUTH_TOKEN\":\"dummy\",\"ANTHROPIC_MODEL\":\"$MODEL\",\"RSAP_DISABLE\":\"1\"}}" > "$E/$who/home/.rsap/claude-settings.json"
  echo "{\"hasCompletedOnboarding\":true,\"projects\":{\"$E/$who/home/proj\":{\"hasTrustDialogAccepted\":true}}}" > "$E/$who/home/.claude.json"
  cp "$E/$who/home/.claude.json" "$E/$who/home/.claude/.claude.json"
done
say "mesh: alpha founds, beta joins"
m alpha "$E/bin/rsap" mesh init --name alpha --listen 127.0.0.1:${MESHPORT[alpha]} >/dev/null || fail "mesh init"
m alpha "$E/bin/rsap" up >/dev/null || fail "alpha up"
TOKEN=$(m alpha "$E/bin/rsap" mesh token --host 127.0.0.1 2>/dev/null) || fail "token"
m beta "$E/bin/rsap" mesh join "$TOKEN" --name beta --listen 127.0.0.1:${MESHPORT[beta]} >/dev/null || fail "join"
m beta "$E/bin/rsap" up >/dev/null || fail "beta up"
for i in $(seq 1 40); do
  A=$(m alpha "$E/bin/rsap" mesh ls --json | python3 -c 'import json,sys; print(sum(1 for x in json.load(sys.stdin)["machines"] if x["name"]=="beta" and x["up"]))')
  [ "$A" = 1 ] && break; sleep 1
done
[ "$A" = 1 ] || fail "the mesh did not form"

say "alpha: a real foreground claude -p asks a RemoteClaudeSession on beta to build the shortener"
PLUG=$E/plugin; mkdir -p "$PLUG/.claude-plugin" "$PLUG/hooks"
echo '{"name":"rsap","version":"0.0.0","description":"w2 shortener"}' > "$PLUG/.claude-plugin/plugin.json"
cat > "$PLUG/hooks/hooks.json" <<JSON
{"hooks":{
 "SessionStart":[{"hooks":[{"type":"command","command":"$E/bin/rsap hook sessionstart","timeout":45}]}],
 "PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"http","url":"http://127.0.0.1:${PORT[alpha]}/v2/hook/pretooluse","headers":{"Authorization":"Bearer \$RSAP_HOOK_TOKEN"},"allowedEnvVars":["RSAP_HOOK_TOKEN"],"timeout":1800}]}]
}}
JSON
export RSAP_HOOK_TOKEN=$(cat "$E/alpha/home/.rsap/hook.token")
TASK="Build a FastAPI URL shortener in the current directory: POST /shorten {url} returns a short code, GET /{code} redirects, GET /stats/{code} returns the hit count, in-memory storage. Write tests with pytest and FastAPI's TestClient. Use the uv tool to run things (for example: uv run --with fastapi --with httpx --with pytest --with pytest-cov pytest --cov=. --cov-report=term). Reach at least 50 percent test coverage and make all tests pass. Finish by reporting the exact pytest --cov summary line."
( cd "$E/alpha/home/proj" && m alpha timeout 1500 claude -p --plugin-dir "$PLUG" --model "$MODEL" --permission-mode acceptEdits \
  "Start a RemoteClaudeSession on machine beta. Put the lines \"--machine beta\", \"--name shortener\", \"--model $MODEL\" and \"--wait 1200\" (exact flags) among the leading flag lines of the prompt, then this task text: $TASK. Then quote the tool result." > "$E/fg.out" 2>&1 ) || true
grep -v "unrecognized_model\|doesn't recognize" "$E/fg.out" | head -30

say "the session runs on beta"
NB=$(HOME=$E/beta/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print(sum(1 for a in json.load(sys.stdin) if a.get("name","").startswith("[REMOTE] shortener")))')
[ "$NB" = 1 ] || fail "beta shows $NB [REMOTE] shortener sessions, want 1"

say "verify the result on beta's disk, with our own pytest run"
WORK=$E/beta/home/.rsap/work/shortener
[ -d "$WORK" ] || fail "no project directory at $WORK (the remote session's default work dir)"
echo "project files:"; ls "$WORK" | head -20
ls "$WORK"/*.py >/dev/null 2>&1 || fail "no Python files in $WORK"
( cd "$WORK" && uv run --quiet --with fastapi --with httpx --with pytest --with pytest-cov pytest --cov=. --cov-report=term -q ) > "$E/pytest.out" 2>&1 || { tail -30 "$E/pytest.out"; fail "pytest failed in $WORK"; }
tail -25 "$E/pytest.out"
COV=$(grep -E "^TOTAL" "$E/pytest.out" | awk '{print $NF}' | tr -d '%' | tail -1)
[ -n "$COV" ] || fail "could not read a TOTAL coverage line from pytest --cov"
echo "coverage: ${COV}%"
[ "$COV" -ge 50 ] || fail "coverage ${COV}% is below 50%"
echo "W2 SHORTENER PASS (coverage ${COV}%)"
