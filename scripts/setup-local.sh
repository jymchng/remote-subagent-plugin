#!/usr/bin/env bash
# RSAP setup for the LOCAL machine (A): the machine whose Claude Code session starts
# and talks to "[REMOTE]" sessions on remote machines. Run once per remote machine.
#
#   curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/setup-local.sh | bash
#   curl -fsSL .../setup-local.sh | bash -s -- --yes --name box1 --host 203.0.113.7 \
#        --token TOKEN --cert-b64 BASE64
#
# setup-remote.sh prints every value (and this command, filled in). Interactive by
# default: missing values are asked. --yes asks nothing (name/host/token/cert must
# then be given as flags).
#
#   --name NAME            what to call the remote machine (letters, digits, _ . -)
#   --host ADDR            address of the remote machine (one in its certificate)
#   --port PORT            its TLS port                                   (default: 8443)
#   --token TOKEN          its token
#   --cert-b64 B64 | --cert FILE    its certificate, to pin
#   --server-name NAME     name to verify in the certificate              (default: --host)
#   --project DIR          a folder to mark trusted for Claude Code (repeatable)
#   --no-install           do not install the plugin into Claude Code
#   -y, --yes              accept defaults, ask nothing
set -euo pipefail

REPO=${RSAP_REPO:-jymchng/remote-subagent-plugin}
REF=${RSAP_REF:-main}
SUBDIR=${RSAP_SUBDIR:-}            # plugin folder inside the repo; empty = repo root
RAW=https://raw.githubusercontent.com/$REPO/$REF${SUBDIR:+/$SUBDIR}
RSAP_HOME=${RSAP_HOME:-$HOME/.rsap}
export RSAP_HOME

name=""; host=""; port=""; token=""; cert=""; cert_b64=""; server_name=""
projects=""; install=""; yes=0
while [ $# -gt 0 ]; do
  case "$1" in
    --name) name=$2; shift 2;;
    --host) host=$2; shift 2;;
    --port) port=$2; shift 2;;
    --token) token=$2; shift 2;;
    --cert) cert=$2; shift 2;;
    --cert-b64) cert_b64=$2; shift 2;;
    --server-name) server_name=$2; shift 2;;
    --project) projects=${projects:+$projects,}$2; shift 2;;
    --no-install) install=no; shift;;
    -y|--yes) yes=1; shift;;
    -h|--help) sed -n '2,23p' "${BASH_SOURCE[0]:-$0}" 2>/dev/null || true; exit 0;;
    *) echo "unknown option: $1 (see --help)" >&2; exit 2;;
  esac
done

say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
die() { printf 'setup-local: %s\n' "$*" >&2; exit 1; }
ask() {
  local var=$1 q=$2 def=$3 cur=${!1} reply=""
  if [ -n "$cur" ]; then return; fi
  if [ "$yes" = 0 ] && { exec 3</dev/tty; } 2>/dev/null; then
    printf '%s%s: ' "$q" "${def:+ [$def]}" >/dev/tty
    IFS= read -r reply <&3 || true
    exec 3<&-
  fi
  printf -v "$var" '%s' "${reply:-$def}"
}

# --- 1. prerequisites, claude first ----------------------------------------------
say "1/6 prerequisites"
command -v python3 >/dev/null || die "python3 (>= 3.8) is required"
python3 -c 'import sys; sys.exit(sys.version_info < (3, 8))' || die "python3 >= 3.8 is required"
command -v curl >/dev/null || die "curl is required"
if ! command -v claude >/dev/null; then
  cat >&2 <<'MSG'
setup-local: Claude Code (`claude`) is not on PATH. The foreground session is Claude
Code, so install it first, then re-run:

    curl -fsSL https://claude.ai/install.sh | bash      # native installer
    # or: npm install -g @anthropic-ai/claude-code

Make sure its directory (usually ~/.local/bin) is on PATH.
MSG
  exit 1
fi
echo "claude: $(command -v claude) ($(claude --version 2>/dev/null | head -1))"

# --- 2. values -----------------------------------------------------------------
say "2/6 remote machine (values printed by setup-remote.sh)"
ask name "Remote machine name" ""
ask host "Remote machine address" ""
ask port "Remote TLS port" 8443
ask token "Token" ""
[ -n "$cert" ] || ask cert_b64 "Certificate (cert-b64)" ""
ask projects "Folders to trust for Claude Code (comma-separated, blank = none)" "$PWD"
ask install "Install the plugin into Claude Code? (yes/no)" yes
[ -n "$name" ] && [ -n "$host" ] && [ -n "$token" ] || die "name, host and token are required"
[ -n "$cert" ] || [ -n "$cert_b64" ] || die "a certificate (--cert-b64 or --cert) is required"
[[ "$name" =~ ^[A-Za-z0-9_.-]+$ ]] || die "name may hold letters, digits, _ . - only"

# --- 3. install the plugin's files -----------------------------------------------
say "3/6 install RSAP into $RSAP_HOME/plugin"
mkdir -p "$RSAP_HOME/certs"; chmod 700 "$RSAP_HOME"
src=""
here=$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd || true)
if [ -n "$here" ] && [ -f "$here/../rsap/local.py" ]; then
  src=$(cd "$here/.." && pwd); echo "from checkout $src"
else
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  echo "downloading github.com/$REPO@$REF"
  curl -fsSL "https://codeload.github.com/$REPO/tar.gz/$REF" | tar -xz -C "$tmp"
  src=$(echo "$tmp"/*/$SUBDIR); src=${src%/}; [ -f "$src/rsap/local.py" ] || die "download has no plugin at ${SUBDIR:-the repo root}"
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

# --- 4. trust ------------------------------------------------------------------------
say "4/6 folder trust"
# Claude Code does not run a plugin's hooks in a folder it has not been told to trust.
if [ -n "$projects" ]; then
  IFS=',' read -r -a dirs <<< "$projects"
  "$rsap" trust "${dirs[@]}"
else
  echo "none given: accept Claude Code's trust prompt the first time you open a folder"
fi

# --- 5. pin the certificate, record the machine, start the bridge -----------------------
say "5/6 pin $name's certificate, start the bridge, reach $name"
pem="$RSAP_HOME/certs/$name.pem"
if [ -n "$cert" ]; then cp "$cert" "$pem"; else printf '%s' "$cert_b64" | base64 -d > "$pem"; fi
grep -q "BEGIN CERTIFICATE" "$pem" || die "that is not a PEM certificate"
python3 - "$name" "$host" "$port" "$token" "$pem" "$server_name" <<'PY' | "$rsap" configure local >/dev/null
import json, sys
name, host, port, token, pem, server_name = sys.argv[1:]
print(json.dumps({"remotes": {name: {"host": host, "port": int(port), "token": token,
                                     "cafile": pem, "server_name": server_name}}}))
PY
"$rsap" restart local
"$rsap" ping || die "a remote machine did not answer; check host/port, B's firewall and B's daemon"

# --- 6. plugin -------------------------------------------------------------------------
case "$install" in
  y|Y|yes|YES)
    say "6/6 install the plugin into Claude Code"
    claude plugin marketplace add "$RSAP_HOME/plugin" >/dev/null 2>&1 || true
    claude plugin install rsap@rsap 2>&1 | tail -2 \
      || die "plugin install failed; start Claude Code with: claude --plugin-dir $RSAP_HOME/plugin";;
  *) say "6/6 plugin install skipped (--no-install)"
     echo "If the plugin is not installed yet: in Claude Code run"
     echo "  /plugin marketplace add jymchng/remote-subagent-plugin   then   /plugin install rsap@rsap"
     echo "or start one session with: claude --plugin-dir $RSAP_HOME/plugin";;
esac
cat <<MSG

Done. New Claude Code sessions here are told which remote machines exist (with their
RAM and disk) and can call:  RemoteClaudeSession  (Agent subagent_type "RemoteClaudeSession")
  e.g. prompt "on:$name <task>"
Bridge log: $RSAP_HOME/local.log   Status: $rsap status
MSG
