main() {
	umask 077
	say() { printf '@@%s=%s\n' "$1" "$2"; }
	# Every path below, and so every removal, starts from these: stop when one is not what it must be.
	case ${ID:-} in
	*[!0-9a-f]* | '') exit 1 ;;
	esac
	[ "${#ID}" = 12 ] || exit 1
	case ${HOME:-} in
	/?*) ;;
	*) exit 1 ;;
	esac
	base=${GUEST_DIR:-$HOME/.rsap-guest}
	home=$base/$ID
	bin=$base/bin
	say os "$(uname -s)"
	say arch "$(uname -m)"
	say base "$base"
	# An installer puts claude on the PATH of a login shell, which an SSH command does not get.
	# shellcheck disable=SC2016 # the inner shell expands it
	login=$("${SHELL:-/bin/sh}" -lc 'exec sh -c '\''printf "\n@@c=%s\n@@p=%s\n@@k=%s\n" "$(command -v claude)" "$PATH" "${ANTHROPIC_API_KEY:+y}${ANTHROPIC_AUTH_TOKEN:+y}${CLAUDE_CODE_OAUTH_TOKEN:+y}"'\' </dev/null 2>/dev/null)
	claude=$(printf '%s\n' "$login" | sed -n 's/^@@c=//p' | tail -n 1)
	path=$(printf '%s\n' "$login" | sed -n 's/^@@p=//p' | tail -n 1)
	key=$(printf '%s\n' "$login" | sed -n 's/^@@k=//p' | tail -n 1)
	[ -n "$path" ] || path=$PATH
	if [ ! -x "$claude" ]; then
		claude=
		for f in "$HOME/.local/bin/claude" "$HOME/.claude/local/claude" /usr/local/bin/claude /opt/homebrew/bin/claude; do
			if [ -x "$f" ]; then
				claude=$f
				break
			fi
		done
	fi
	say claude "$claude"
	agents=
	for a in codex fdx onlybash opencode; do
		if (PATH=$path:$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.npm-global/bin:$HOME/.bun/bin:$HOME/bin:/usr/local/bin:/opt/homebrew/bin; command -v $a) >/dev/null 2>&1; then
			agents="$agents $a"
		fi
	done
	say agents "${agents# }"
	say path "$path"
	[ -z "$claude" ] || say version "$(PATH=$path "$claude" --version </dev/null 2>/dev/null | head -n 1)"
	if [ -n "$key" ] || [ -e "$HOME/.claude/.credentials.json" ] || grep -qs 'ANTHROPIC_\|apiKeyHelper' "$HOME/.claude/settings.json"; then
		say login yes
	elif [ "$(uname -s)" = Darwin ]; then
		say login unknown
	else
		say login no
	fi
	say disk "$(df -Pk "$HOME" 2>/dev/null | awk 'NR==2 {print $4}')"
	say ram "$(awk '/^MemAvailable/ {print $2}' /proc/meminfo 2>/dev/null)"
	guest=none
	if [ -f "$home/guest.json" ]; then
		guest=stopped
		pid=$(cat "$home/rsapd.pid" 2>/dev/null)
		if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then guest=running; fi
	fi
	say guest "$guest"
	test=$bin/.exec-test.$$
	if ! mkdir -p "$bin" 2>/dev/null; then
		say exec "cannot create $bin"
	else
		printf '#!/bin/sh\nexit 0\n' >"$test" && chmod 700 "$test" && "$test" 2>/dev/null && say exec ok
		rm -f "${test:?}"
	fi
	if [ -n "${SHA:-}" ] && [ -x "$bin/$SHA/rsap" ]; then say have yes; fi
	say probe "done"

	while read -r op size; do
		case $op in
		upload)
			tmp=$bin/.$SHA.$$
			say ready yes
			head -c "$size" >"$tmp"
			if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum <"$tmp"); else sum=$(shasum -a 256 <"$tmp"); fi
			sum=${sum%% *}
			if [ "$sum" = "$SHA" ] && chmod 700 "$tmp" && mkdir -p "$bin/$SHA" && mv -f "$tmp" "$bin/$SHA/rsap"; then
				say upload ok
			else
				rm -f "${tmp:?}"
				say upload "the file that arrived has checksum $sum"
			fi
			;;
		purge)
			pid=$(cat "$home/rsapd.pid" 2>/dev/null)
			# shellcheck disable=SC2009 # pgrep cannot check one given process
			if [ -n "$pid" ] && ps -p "$pid" -o args= 2>/dev/null | grep -q 'guest serve'; then
				kill "$pid" 2>/dev/null
				i=0
				while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 12 ]; do
					sleep 1
					i=$((i + 1))
				done
			fi
			if [ -f "$home/guest.json" ]; then # only what a guest made
				changed=
				for f in "$home"/logins/*.path; do
					[ -f "$f" ] || continue
					p=$(cat "$f")
					f=${f%.path}
					if cmp -s "$f" "$p"; then
						rm -f "${p:?}"
						rmdir "$(dirname "$p")" 2>/dev/null
					elif [ -f "$p" ]; then
						changed="$changed ${f##*/}"
					fi
				done
				[ -z "$changed" ] || say logins "$changed"
				rm -rf "${base:?}/${ID:?}"
				rm -f "${base:?}/${ID:?}.lock"
			fi
			# The sessions' working directories are the user's: only empty ones go.
			work=$base/work-$ID
			if [ -d "$work" ]; then
				rmdir "${work:?}"/* 2>/dev/null
				rmdir "${work:?}" 2>/dev/null
			fi
			if [ -d "$work" ]; then say left "$work"; fi
			others=
			for d in "$base"/*/guest.json; do
				if [ -e "$d" ]; then others=yes; fi
			done
			[ -n "$others" ] || rm -rf "${base:?}/bin"
			say purge ok
			;;
		*) break ;;
		esac
	done
	# Leave no trace of a probe that led to nothing.
	rmdir "${base:?}/bin" 2>/dev/null
	rmdir "${base:?}" 2>/dev/null
	say bye ok
}
# On one line: the shell has then read all of it before main reads what follows on the same input.
main; exit
