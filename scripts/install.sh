#!/bin/sh
# shellcheck shell=dash
# RSAP installer: downloads, verifies and installs the rsap binary from a GitHub release, then sets
# up this machine. Run with --help for the flags.
#   curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh
# The website serves this file. It runs in any POSIX shell that has `local` (dash, busybox, bash, macOS sh).
set -eu

REPO="${RSAP_REPO:-jymchng/remote-subagent-plugin}"
case "$REPO" in
  jymchng/remote-subagent-plugin) INSTALL_URL="${RSAP_INSTALL_URL:-https://rsap.cc-plugins.uvwx.ai/install.sh}" ;;
  *) INSTALL_URL="${RSAP_INSTALL_URL:-https://raw.githubusercontent.com/$REPO/main/scripts/install.sh}" ;;
esac

usage() {
  cat <<'EOF'
Usage: install.sh [options]
  --version vX.Y.Z|latest  release to install (default latest)
  --prefix DIR             install DIR/bin/rsap (default $HOME/.local)
  --home DIR               RSAP home (default $HOME/.rsap)
  --name NAME              machine name (default: hostname)
  --token TOKEN            join an existing mesh (from `rsap mesh token` elsewhere)
  --listen ADDR            address this machine's bridge listens on
  --no-listen              nobody can connect to this machine: it connects to the others
  --join-via ssh://U@HOST  reach the machine that made the token with ssh
  --host ADDR              address other machines reach this one at (for the next-machine command)
  --project DIR            trust DIR for background sessions (repeatable)
  --no-service             do not install the background service
  --no-harden              install the service without the systemd sandbox (see below)
  --no-plugin              do not install the Claude Code plugin
  --no-verify-signature    skip the cosign check of SHA256SUMS
  --skip-claude-check      do not require `claude` on PATH
  -y, --yes                ask nothing, use defaults
Environment: RSAP_REPO, RSAP_RELEASE_BASE, RSAP_HOME.
On Linux the systemd user service gets a sandbox, rsap.service.d/10-hardening.conf: sessions it
starts can write only to your home, /tmp, /var/tmp, the runtime dir, RSAP_HOME and each --project,
and cannot use sudo. Add paths to that drop-in, or use --no-harden.
EOF
}

err() { printf 'install.sh: %s\n' "$*" >&2; }
info() { printf '==> %s\n' "$*"; }
die() { err "$*"; exit 1; }
have_tty() { ( : </dev/tty ) 2>/dev/null; } # a subshell: a failed redirection of `:` ends a POSIX shell
# ask VAR PROMPT DEFAULT: prompt on /dev/tty; without --yes or a tty use DEFAULT.
ask() {
  local ans=""
  if [ "$YES" = 1 ] || ! have_tty; then eval "$1=\$3"; return 0; fi
  printf '%s [%s]: ' "$2" "$3" >/dev/tty
  read -r ans </dev/tty || ans=""
  ans="${ans:-$3}"; eval "$1=\$ans"
}
# shq WORD: WORD as one shell word.
shq() {
  case "$1" in
    ""|*[!A-Za-z0-9_.:/@%+=,-]*) printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")" ;;
    *) printf '%s' "$1" ;;
  esac
}
# own_address: the address this machine reaches the internet from, or nothing. It sends no packet.
own_address() {
  if command -v ip >/dev/null 2>&1; then
    ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -n 1
  elif command -v route >/dev/null 2>&1 && command -v ipconfig >/dev/null 2>&1; then
    ipconfig getifaddr "$(route -n get default 2>/dev/null | awk '/interface:/ {print $2}')" 2>/dev/null || true
  fi
}

sanitise() {
  local s
  s=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]' | sed -e 's/[^a-z0-9-]/-/g' -e 's/^-*//' -e 's/-*$//' | cut -c1-63)
  printf '%s' "${s:-machine}"
}

fetch() { # URL DEST
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 -o "$2" "$1" </dev/null
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1" </dev/null
  else
    die "need curl or wget"
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | awk '{print $1}'
  else die "need sha256sum or shasum to verify the download"; fi
}

# systemd_quote PATH: one quoted ReadWritePaths= word; the leading "-" ignores a missing path.
systemd_quote() {
  printf '"-%s"' "$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g')"
}

# write_hardening DIR PATH...: the systemd drop-in that sandboxes the user service (PRD-22 P22-R5).
write_hardening() {
  local dir="$1" rw="" p tmp
  shift
  for p in "$@"; do rw="$rw $(systemd_quote "$p")"; done
  mkdir -p "$dir" || return 1
  tmp=$(mktemp "$dir/.10-hardening.XXXXXX") || return 1
  {
    echo "# Written by RSAP's install.sh (PRD-22 P22-R5). To turn it off, delete this file and run"
    echo "# 'systemctl --user daemon-reload', or re-run the installer with --no-harden."
    echo "# Sessions the daemon starts inherit this sandbox: add the directories they must write to."
    printf '%s\n' "[Service]" "NoNewPrivileges=true" "ProtectSystem=strict" "ReadWritePaths=-%h -/tmp -/var/tmp -%t"
    [ -z "$rw" ] || echo "ReadWritePaths=${rw# }"
    printf '%s\n' "KillMode=process" "RestrictSUIDSGID=true" "LockPersonality=true" "RestrictRealtime=true"
  } > "$tmp" || { rm -f "$tmp"; return 1; }
  chmod 644 "$tmp" && mv -f "$tmp" "$dir/10-hardening.conf"
}

# step NAME CMD...: run a setup step; name it and stop if it fails.
step() {
  local name="$1" rc=0
  shift
  info "$name"
  "$@" </dev/null || rc=$?
  if [ "$rc" -ne 0 ]; then err "step '$name' failed (exit $rc): $*"; exit "$rc"; fi
}

main() {
  local VERSION=latest PREFIX="${PREFIX:-$HOME/.local}" NAME="" TOKEN="" LISTEN="" HOST="" JOIN_VIA=""
  local NO_SERVICE=0 NO_PLUGIN=0 VERIFY=1 CLAUDE_CHECK=1 YES=0 HARDEN=1
  local PROJECTS="" nl="
" # one directory per line
  while [ $# -gt 0 ]; do
    case "$1" in
      --version|--prefix|--home|--name|--token|--listen|--host|--join-via|--project)
        [ $# -ge 2 ] || die "$1 needs a value"
        case "$1" in
          --version) VERSION="$2" ;;
          --prefix) PREFIX="$2" ;;
          --home) RSAP_HOME="$2" ;;
          --name) NAME="$2" ;;
          --token) TOKEN="$2" ;;
          --listen) LISTEN="$2" ;;
          --host) HOST="$2" ;;
          --join-via) JOIN_VIA="$2" ;;
          --project) PROJECTS="$PROJECTS$2$nl" ;;
        esac
        shift 2 ;;
      --no-listen) LISTEN=none; shift ;;
      --no-service) NO_SERVICE=1; shift ;;
      --no-harden) HARDEN=0; shift ;;
      --no-plugin) NO_PLUGIN=1; shift ;;
      --no-verify-signature) VERIFY=0; shift ;;
      --skip-claude-check) CLAUDE_CHECK=0; shift ;;
      -y|--yes) YES=1; shift ;;
      -h|--help) usage; return 0 ;;
      *) usage >&2; die "unknown option: $1" ;;
    esac
  done
  RSAP_HOME="${RSAP_HOME:-$HOME/.rsap}"
  export RSAP_HOME

  # 1. platform
  local os arch
  case "${RSAP_UNAME_S:-$(uname -s)}" in
    Linux) os=linux ;; Darwin) os=darwin ;;
    *) die "unsupported OS '${RSAP_UNAME_S:-$(uname -s)}': only Linux and macOS are supported" ;;
  esac
  case "${RSAP_UNAME_M:-$(uname -m)}" in
    x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;;
    *) die "unsupported architecture '${RSAP_UNAME_M:-$(uname -m)}': only amd64 and arm64 are supported" ;;
  esac

  # 5. prerequisite, checked before anything is changed
  if [ "$CLAUDE_CHECK" = 1 ] && ! command -v claude >/dev/null 2>&1; then
    err "Claude Code (the 'claude' command) is not on PATH."
    err "Install it first: https://docs.claude.com/en/docs/claude-code/setup"
    err "then run this installer again."
    exit 1
  fi
  case "$TOKEN" in *[[:space:]]*) die "--token must not contain whitespace" ;; esac
  case "$TOKEN" in -*) die "--token must not start with '-'" ;; esac

  # 8. prompts (flags win; --yes or no tty means defaults)
  local host_default
  host_default=$(sanitise "$(hostname 2>/dev/null || echo machine)")
  [ -n "$NAME" ] || ask NAME "Machine name" "$host_default"
  NAME=$(sanitise "$NAME")
  if [ "$NO_SERVICE" = 0 ]; then
    local svc=""
    ask svc "Install the background service (starts at login)? y/n" "y"
    case "$svc" in [nN]*) NO_SERVICE=1 ;; esac
  fi
  local addr hint
  addr=$(own_address) || addr=""
  hint=$addr
  [ -n "$hint" ] || hint="<this machine's address>"
  if [ -z "$TOKEN$HOST" ] && [ "$LISTEN" != none ] && [ ! -f "$RSAP_HOME/pki/machine.crt" ]; then
    ask HOST "Address other machines use to reach this one" "${addr:-none}"
    # nobody confirmed the detected address: only suggest it below
    if [ "$HOST" = none ] || [ "$YES" = 1 ] || ! have_tty; then HOST=""; fi
  fi
  if [ "$YES" = 0 ] && ! have_tty; then info "no terminal to ask on: using defaults (name '$NAME')"; fi

  # 2. release source
  local base tag="" TMP
  if [ -n "${RSAP_RELEASE_BASE:-}" ]; then
    base="${RSAP_RELEASE_BASE%/}"
  elif [ "$VERSION" = latest ]; then
    base="https://github.com/$REPO/releases/latest/download"
  else
    tag="v${VERSION#v}"
    base="https://github.com/$REPO/releases/download/$tag"
  fi
  TMP=$(mktemp -d "${TMPDIR:-/tmp}/rsap-install.XXXXXX")
  # shellcheck disable=SC2064  # TMP is local to main: expand it now
  trap "rm -rf '$TMP'" EXIT
  trap 'exit 130' INT; trap 'exit 143' TERM

  # 3. download and verify
  info "downloading checksums from $base"
  fetch "$base/SHA256SUMS" "$TMP/SHA256SUMS" || die "could not download $base/SHA256SUMS"
  local asset
  if [ "$VERSION" = latest ]; then
    asset=$(awk -v suf="_${os}_${arch}" '{f=$2; sub(/^\*/,"",f); if (f ~ /^rsap_/ && substr(f,length(f)-length(suf)+1)==suf) {print f; exit}}' "$TMP/SHA256SUMS")
    [ -n "$asset" ] || die "SHA256SUMS lists no rsap binary for ${os}_${arch}"
  else
    asset="rsap_${VERSION#v}_${os}_${arch}"
  fi
  local want got
  want=$(awk -v n="$asset" '{f=$2; sub(/^\*/,"",f); if (f==n) {print $1; exit}}' "$TMP/SHA256SUMS")
  [ -n "$want" ] || die "$asset is not listed in SHA256SUMS: refusing to install"

  if [ "$VERIFY" = 1 ]; then
    if command -v cosign >/dev/null 2>&1; then
      info "verifying the signature of SHA256SUMS with cosign"
      fetch "$base/SHA256SUMS.sig" "$TMP/SHA256SUMS.sig" || die "could not download SHA256SUMS.sig"
      fetch "$base/SHA256SUMS.pem" "$TMP/SHA256SUMS.pem" || die "could not download SHA256SUMS.pem"
      local repo_re
      # shellcheck disable=SC2016
      repo_re=$(printf '%s' "$REPO" | sed 's/[][\.*^$()+?{|]/\\&/g')
      cosign verify-blob \
        --certificate "$TMP/SHA256SUMS.pem" --signature "$TMP/SHA256SUMS.sig" \
        --certificate-identity-regexp "^https://github.com/${repo_re}/\\.github/workflows/release\\.yml@refs/tags/v" \
        --certificate-oidc-issuer https://token.actions.githubusercontent.com \
        "$TMP/SHA256SUMS" </dev/null >/dev/null 2>"$TMP/cosign.err" \
        || { cat "$TMP/cosign.err" >&2; die "signature verification of SHA256SUMS failed: aborting"; }
    else
      err "warning: cosign not found; verifying the SHA-256 checksum only (install cosign to check the signature)"
    fi
  fi

  info "downloading $asset"
  fetch "$base/$asset" "$TMP/$asset" || die "could not download $base/$asset"
  got=$(sha256_of "$TMP/$asset")
  [ "$got" = "$want" ] || die "checksum mismatch for $asset (expected $want, got $got): aborting, nothing installed"

  # 4. atomic install
  local bindir="$PREFIX/bin" RSAP staged
  RSAP="$bindir/rsap"
  mkdir -p "$bindir" || die "cannot create $bindir"
  staged=$(mktemp "$bindir/.rsap.XXXXXX") || die "cannot write to $bindir"
  if ! { cp "$TMP/$asset" "$staged" && chmod 755 "$staged" && mv -f "$staged" "$RSAP"; }; then
    rm -f "$staged"; die "could not install $RSAP"
  fi
  info "installed $RSAP"
  case ":$PATH:" in *":$bindir:"*) ;; *) err "warning: $bindir is not on your PATH; add it, e.g. export PATH=\"$bindir:\$PATH\"" ;; esac

  # 6. set this machine up
  local p
  set -- # from here on "$@" is the directories to trust
  while IFS= read -r p; do
    [ -n "$p" ] || continue
    [ -d "$p" ] || die "--project $p is not a directory"
    set -- "$@" "$(cd "$p" && pwd)"
  done <<EOF
$PROJECTS
EOF
  # the home holds keys, the spool and the audit trail: private before anything is written in it
  mkdir -p "$RSAP_HOME" && chmod 700 "$RSAP_HOME" || die "cannot create $RSAP_HOME"
  mkdir -p "$RSAP_HOME/work"
  set -- "$@" "$RSAP_HOME/work"
  step "trust project directories" "$RSAP" trust "$@"

  local did_init=0
  if [ -n "$TOKEN" ]; then
    step "join mesh" "$RSAP" mesh join "$TOKEN" --name "$NAME" ${LISTEN:+--listen "$LISTEN"} ${JOIN_VIA:+--join-via "$JOIN_VIA"}
  elif [ ! -f "$RSAP_HOME/pki/machine.crt" ]; then
    step "create mesh" "$RSAP" mesh init --name "$NAME" ${LISTEN:+--listen "$LISTEN"}
    did_init=1
  else
    info "mesh identity already exists in $RSAP_HOME: leaving it alone"
  fi
  if [ "$NO_PLUGIN" = 0 ]; then step "install Claude Code plugin" "$RSAP" install-plugin; fi
  if [ "$NO_SERVICE" = 0 ]; then
    # the drop-in goes first, so the daemon-reload that install-service runs picks it up
    local dropin="$HOME/.config/systemd/user/rsap.service.d"
    if [ "$os" = linux ] && [ "$HARDEN" = 1 ]; then
      step "harden service (systemd sandbox)" write_hardening "$dropin" "$RSAP_HOME" "$@"
    elif [ "$os" = linux ] && [ -f "$dropin/10-hardening.conf" ]; then
      rm -f "$dropin/10-hardening.conf"
      info "removed the service sandbox (--no-harden)"
    fi
    step "install service" "$RSAP" install-service
  fi
  # A re-run finds the daemon running (exit 3): restart it so the new binary serves (P17-R6; sessions keep running).
  local up_rc=0; info "start rsap"; "$RSAP" up </dev/null || up_rc=$?
  if [ "$up_rc" = 3 ]; then step "restart rsap" "$RSAP" restart
  elif [ "$up_rc" != 0 ]; then err "step 'start rsap' failed (exit $up_rc): $RSAP up"; exit "$up_rc"; fi

  # 7. summary
  echo
  "$RSAP" mesh ls </dev/null || err "warning: 'rsap mesh ls' failed"
  if [ "$did_init" = 1 ] || [ -f "$RSAP_HOME/pki/ca.key" ]; then
    echo
    if [ -z "$HOST" ]; then
      echo "This machine holds the mesh CA. To add another machine, re-run with --host $hint"
      echo "or run: $RSAP mesh token --host $hint"
    else
      local tok="" vflag=""
      tok=$("$RSAP" mesh token --host "$HOST" </dev/null) || tok=""
      tok=$(printf '%s' "$tok" | tail -n 1 | tr -d '[:space:]')
      if [ -z "$tok" ]; then
        err "warning: 'rsap mesh token --host $HOST' failed"
      else
        [ "$VERSION" = latest ] || vflag=" --version $(shq "$VERSION")"
        echo "To add the next machine, run this on it (--name NAME gives it another name than its hostname):"
        printf '  curl -fsSL %s | sh -s -- --token %s%s\n' "$INSTALL_URL" "$(shq "$tok")" "$vflag"
      fi
    fi
  fi
  info "done"
}

main "$@"; exit $?
