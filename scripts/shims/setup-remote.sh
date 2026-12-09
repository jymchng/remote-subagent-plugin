#!/usr/bin/env bash
# DEPRECATED shim, kept for one release: use scripts/install.sh (the remote setup script).
set -euo pipefail

REPO="${RSAP_REPO:-jymchng/remote-subagent-plugin}"
HERE=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi

cat >&2 <<NOTICE
NOTICE: setup-remote.sh is deprecated and will be removed in the next release. Use install.sh instead:
curl -fsSL https://raw.githubusercontent.com/$REPO/main/scripts/install.sh | bash -s -- --yes
RSAP is now one Go binary downloaded from a GitHub release; Python is no longer needed. There are no
more pasted cert/token pairs and no separate local and remote setup: the first machine runs install.sh
(it creates the mesh and prints a join token command); every other machine runs install.sh --token <TOKEN>.
NOTICE

args=()
while [ $# -gt 0 ]; do
  case "$1" in
    --name|--project|--listen)
      [ $# -ge 2 ] || { echo "setup shim: $1 needs a value" >&2; exit 2; }
      args+=("$1" "$2"); shift 2 ;;
    --yes|-y|--help|-h) args+=("$1"); shift ;;
    --no-install) args+=(--no-plugin); shift ;;
    --host|--port|--token|--cert|--cert-b64|--server-name|--root|--model|--base-url|--permission-mode|--no-smoke)
      echo "setup shim: the v1 flag $1 no longer applies. A machine now joins with a join token:" >&2
      echo "  on a machine already in the mesh run: rsap mesh token --host <its address>" >&2
      echo "  then here run: install.sh --token <TOKEN> --name <NAME>   (the v1 --token meant something else)" >&2
      exit 2 ;;
    *) echo "setup shim: unknown option $1 (see install.sh --help)" >&2; exit 2 ;;
  esac
done

# install.sh sits next to this file when the shim has been copied over scripts/setup-*.sh, and one
# level up while it lives in scripts/shims/.
for d in "$HERE" "$HERE/.."; do
  if [ -n "$HERE" ] && [ -f "$d/install.sh" ]; then
    exec bash "$d/install.sh" ${args[@]+"${args[@]}"}
  fi
done
URL="${RSAP_INSTALL_URL:-https://raw.githubusercontent.com/$REPO/main/scripts/install.sh}"
tmp="$(mktemp "${TMPDIR:-/tmp}/rsap-install.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" "$URL" || { echo "setup shim: could not download $URL" >&2; exit 1; }
bash "$tmp" ${args[@]+"${args[@]}"}
