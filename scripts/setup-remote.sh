#!/usr/bin/env bash
# RSAP setup for the REMOTE machine (B): the machine that runs backgrounded
# "[REMOTE] ..." Claude Code sessions for the local machine (A).
#
#   curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/setup-remote.sh | bash
#   curl -fsSL .../setup-remote.sh | bash -s -- --yes --host 203.0.113.7
#
# Interactive by default: every value is asked, with a default. --yes takes every
# default (and any value given as a flag) without asking.
#
#   --name NAME              how machine A will call this machine   (default: short hostname)
#   --host ADDR[,ADDR...]    addresses A dials; they go into the TLS certificate
#   --port PORT              TLS port                                  (default: 8443)
#   --listen ADDR            interface to listen on                    (default: 0.0.0.0)
#   --root DIR               working directory of remote sessions      (default: ~/rsap-work)
#   --model MODEL            model for remote sessions                 (default: gpt-6-luna)
#   --base-url URL           ANTHROPIC_BASE_URL; "none" for Anthropic  (default: http://localhost:4000)
#   --permission-mode MODE   remote sessions' permission mode          (default: auto)
#   --no-smoke               skip the one-turn claude smoke test
#   -y, --yes                accept defaults, ask nothing
set -euo pipefail

REPO=${RSAP_REPO:-jymchng/remote-subagent-plugin}
REF=${RSAP_REF:-main}
SUBDIR=${RSAP_SUBDIR:-}            # plugin folder inside the repo; empty = repo root
RAW=https://raw.githubusercontent.com/$REPO/$REF${SUBDIR:+/$SUBDIR}
RSAP_HOME=${RSAP_HOME:-$HOME/.rsap}
export RSAP_HOME

name=""; hosts=""; port=""; listen=""; root=""; model=""; base_url=""; perm=""
smoke=1; yes=0
while [ $# -gt 0 ]; do
  case "$1" in
    --name) name=$2; shift 2;;
    --host) hosts=${hosts:+$hosts,}$2; shift 2;;
    --port) port=$2; shift 2;;
    --listen) listen=$2; shift 2;;
    --root) root=$2; shift 2;;
    --model) model=$2; shift 2;;
    --base-url) base_url=$2; shift 2;;
    --permission-mode) perm=$2; shift 2;;
    --no-smoke) smoke=0; shift;;
    -y|--yes) yes=1; shift;;
    -h|--help) sed -n '2,22p' "${BASH_SOURCE[0]:-$0}" 2>/dev/null || true; exit 0;;
    *) echo "unknown option: $1 (see --help)" >&2; exit 2;;
  esac
done

say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
die() { printf 'setup-remote: %s\n' "$*" >&2; exit 1; }
# ask VAR "question" "default": keep a value given as a flag; otherwise ask on the
# terminal (works under curl | bash), or take the default with --yes / no terminal.
ask() {
  local var=$1 q=$2 def=$3 cur=${!1} reply=""
  if [ -n "$cur" ]; then return; fi
  if [ "$yes" = 0 ] && { exec 3</dev/tty; } 2>/dev/null; then
    printf '%s [%s]: ' "$q" "$def" >/dev/tty
    IFS= read -r reply <&3 || true
    exec 3<&-
  fi
  printf -v "$var" '%s' "${reply:-$def}"
}

# --- 1. prerequisites, claude first ----------------------------------------------
say "1/7 prerequisites"
command -v python3 >/dev/null || die "python3 (>= 3.8) is required"
python3 -c 'import sys; sys.exit(sys.version_info < (3, 8))' || die "python3 >= 3.8 is required"
command -v openssl >/dev/null || die "openssl is required"
command -v curl >/dev/null || die "curl is required"
if ! command -v claude >/dev/null; then
  cat >&2 <<'MSG'
setup-remote: Claude Code (`claude`) is not on PATH. Remote sessions are real Claude
Code background sessions, so install it for THIS user first, then re-run:

    curl -fsSL https://claude.ai/install.sh | bash      # native installer
    # or: npm install -g @anthropic-ai/claude-code

Make sure its directory (usually ~/.local/bin) is on PATH, then run `claude` once to
log in (or set up your gateway) before re-running this script.
MSG
  exit 1
fi
echo "claude: $(command -v claude) ($(claude --version 2>/dev/null | head -1))"

# --- 2. values -----------------------------------------------------------------
say "2/7 settings (Enter keeps the default)"
default_hosts="$( (hostname -f 2>/dev/null || hostname) | head -1)"
for ip in $(hostname -I 2>/dev/null || true); do default_hosts="$default_hosts,$ip"; done
ask name "Name machine A will use for this machine" "$(hostname -s)"
ask hosts "Addresses A will dial (comma-separated, go into the TLS cert)" "$default_hosts"
ask port "TLS port" 8443
ask listen "Listen on interface" 0.0.0.0
ask root "Working directory for remote sessions" "$HOME/rsap-work"
ask model "Model for remote sessions" gpt-6-luna
ask base_url "ANTHROPIC_BASE_URL for remote sessions ('none' = Anthropic API)" http://localhost:4000
ask perm "Permission mode of remote sessions" auto
[[ "$name" =~ ^[A-Za-z0-9_.-]+$ ]] || die "name may hold letters, digits, _ . - only"
[ "$base_url" = none ] && base_url=""
root=$(python3 -c 'import os,sys; print(os.path.realpath(os.path.expanduser(sys.argv[1])))' "$root")

# --- 3. install the plugin's files -----------------------------------------------
say "3/7 install RSAP into $RSAP_HOME/plugin"
mkdir -p "$RSAP_HOME"; chmod 700 "$RSAP_HOME"
src=""
here=$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd || true)
if [ -n "$here" ] && [ -f "$here/../rsap/remote.py" ]; then
  src=$(cd "$here/.." && pwd); echo "from checkout $src"
else
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  echo "downloading github.com/$REPO@$REF"
  curl -fsSL "https://codeload.github.com/$REPO/tar.gz/$REF" | tar -xz -C "$tmp"
  src=$(echo "$tmp"/*/$SUBDIR); src=${src%/}; [ -f "$src/rsap/remote.py" ] || die "download has no plugin at ${SUBDIR:-the repo root}"
fi
if [ "$src" != "$RSAP_HOME/plugin" ]; then
  rm -rf "$RSAP_HOME/plugin.new"; mkdir -p "$RSAP_HOME/plugin.new"
  (cd "$src" && tar -cf - --exclude=__pycache__ \
     $(for f in .claude-plugin bin hooks rsap scripts README.md LICENSE; do [ -e "$f" ] && echo "$f"; done)) \
    | tar -xf - -C "$RSAP_HOME/plugin.new"
  rm -rf "$RSAP_HOME/plugin"; mv "$RSAP_HOME/plugin.new" "$RSAP_HOME/plugin"
fi
rsap="$RSAP_HOME/plugin/bin/rsap"
chmod +x "$rsap"

# --- 4. gateway and trust ----------------------------------------------------------
say "4/7 model endpoint and folder trust"
if [ -n "$base_url" ]; then
  if models=$(curl -fsS -m 10 "$base_url/v1/models" 2>/dev/null); then
    case "$models" in *"\"$model\""*) echo "$base_url serves $model";;
      *) echo "WARNING: $base_url does not list $model";; esac
  else
    echo "WARNING: $base_url/v1/models did not answer; remote sessions need it"
  fi
fi
# Claude Code asks once per folder whether to trust it. Background sessions have
# nobody to answer, so record the answer for the folder they run in.
"$rsap" trust "$root"

if [ "$smoke" = 1 ]; then
  say "5/7 smoke test: one headless claude turn in $root"
  out=$(cd "$root" && env ${base_url:+ANTHROPIC_BASE_URL="$base_url"} \
        ${base_url:+ANTHROPIC_AUTH_TOKEN="${ANTHROPIC_AUTH_TOKEN:-dummy}"} RSAP_DISABLE=1 \
        timeout 180 claude -p --model "$model" "Reply with exactly: RSAP_OK" 2>/dev/null </dev/null || true)
  case "$out" in *RSAP_OK*) echo "claude answered on this machine";;
    *) die "claude did not answer (got: ${out:-nothing}). Log in / fix the gateway, or pass --no-smoke";; esac
else
  say "5/7 smoke test skipped"
fi

# --- 6. token, certificate, config, daemon -----------------------------------------
say "6/7 token, TLS certificate, daemon"
san=""
IFS=',' read -r -a host_list <<< "$hosts"
for h in "${host_list[@]}" 127.0.0.1 localhost; do
  h=${h// /}; [ -z "$h" ] && continue
  case ",$san," in *":$h,"*) continue;; esac
  if [[ "$h" =~ ^[0-9.]+$ || "$h" == *:* ]]; then san+="IP:$h,"; else san+="DNS:$h,"; fi
done
san=${san%,}
token=$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 825 \
  -subj "/CN=rsap-$name" -addext "subjectAltName=$san" \
  -keyout "$RSAP_HOME/remote.key" -out "$RSAP_HOME/remote.crt" 2>/dev/null
chmod 600 "$RSAP_HOME/remote.key"
echo "certificate SANs: $san"
python3 - "$RSAP_HOME" "$listen" "$port" "$token" "$root" "$model" "$base_url" "$perm" <<'PY' \
  | "$rsap" configure remote >/dev/null
import json, sys
home, listen, port, token, root, model, base_url, perm = sys.argv[1:]
print(json.dumps({"listen_host": listen, "listen_port": int(port), "token": token,
                  "cert": f"{home}/remote.crt", "key": f"{home}/remote.key", "root": root,
                  "model": model, "base_url": base_url, "permission_mode": perm}))
PY
"$rsap" restart remote

# --- 7. what to type on machine A -----------------------------------------------------
say "7/7 done: copy these values to machine A"
first=${host_list[0]// /}
cert_b64=$(base64 < "$RSAP_HOME/remote.crt" | tr -d '\n')
cat <<MSG
  name      $name
  host      $first        (any of: $hosts)
  port      $port
  token     $token
  cert-b64  $cert_b64

On machine A, run ONE of these:

  curl -fsSL $RAW/scripts/setup-local.sh | bash -s -- \\
    --name $name --host $first --port $port --token $token --cert-b64 $cert_b64

  # or from a checkout:
  scripts/setup-local.sh --name $name --host $first --port $port --token $token --cert-b64 $cert_b64

Port $port must be reachable from A. Remote sessions appear here in \`claude agents\`
as "[REMOTE] ...". Daemon log: $RSAP_HOME/remote.log
MSG
