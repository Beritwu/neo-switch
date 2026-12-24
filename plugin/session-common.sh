# Shared by the hook scripts; sourced, not run. It finds NeoSwitch's state folder the way the binary does, reads the session id from the hook input, and keeps the session registry: one file per session, named after its id and holding its process id, which the daemon reads to place requests of sessions it has not met. Nothing is written where NeoSwitch never ran.
case "${OSTYPE:-}" in
cygwin* | msys* | mingw*)
	case "$(command -v find 2>/dev/null || true)" in
	'' | */[Ss][Yy][Ss][Tt][Ee][Mm]32/*) PATH="/usr/bin:/ucrt64/bin:/mingw64/bin:${PATH:-}" ;;
	esac
	for tool in dirname sed tr cut mktemp rm mkdir mv basename head tail awk; do
		command -v "$tool" >/dev/null 2>&1 || { PATH="/usr/bin:/ucrt64/bin:/mingw64/bin:${PATH:-}"; break; }
	done
	;;
esac

neoswitch_state_dir() {
	if [ -n "${NEOSWITCH_STATE_DIR:-}" ]; then
		printf '%s' "$NEOSWITCH_STATE_DIR"
		return
	fi
	case $(uname -s 2>/dev/null || true) in
	Darwin) printf '%s' "$HOME/Library/Application Support/neoswitch" ;;
	MINGW* | MSYS* | CYGWIN*)
		# Go's os.UserConfigDir is %AppData% on Windows; with a Git Bash that does not export APPDATA, fall back to the same folder under HOME.
		if [ -n "${APPDATA:-}" ]; then
			printf '%s/neoswitch' "${APPDATA%/}"
		else
			printf '%s' "$HOME/AppData/Roaming/neoswitch"
		fi
		;;
	*) printf '%s' "${XDG_CONFIG_HOME:-$HOME/.config}/neoswitch" ;;
	esac
}

# neoswitch_hook_pid prints the process the daemon should track for hook argument $1. Claude Code passes its own process id as CLAUDE_PID, which is already a Windows pid; outside it, or on an older version, $1 is the shell's parent, whose pid an MSYS shell must translate to the Windows pid the daemon can open.
neoswitch_hook_pid() {
	if [ -n "${CLAUDE_PID:-}" ]; then
		printf '%s' "$CLAUDE_PID"
		return
	fi
	pid=$1
	case $(uname -s 2>/dev/null || true) in
	MINGW* | MSYS* | CYGWIN*)
		case $pid in
		'' | *[!0-9]*) ;;
		*)
			if [ -r "/proc/$pid/winpid" ]; then
				winpid=$(tr -d ' \t\r\n' <"/proc/$pid/winpid" 2>/dev/null || true)
				case $winpid in '' | *[!0-9]*) ;; *) pid=$winpid ;; esac
			fi
			;;
		esac
		;;
	esac
	printf '%s' "$pid"
}

# neoswitch_hash prints a short stable hash of stdin for hint markers.
neoswitch_hash() {
	if command -v cksum >/dev/null 2>&1; then
		cksum | cut -d' ' -f1
	elif command -v sha256sum >/dev/null 2>&1; then
		sha256sum | cut -d' ' -f1 | cut -c1-16
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 | cut -d' ' -f1 | cut -c1-16
	elif command -v b2sum >/dev/null 2>&1; then
		b2sum | cut -d' ' -f1 | cut -c1-16
	else
		return 1
	fi
}

# neoswitch_session_id prints the session_id field of the hook input in $1; Claude Code's ids hold only letters, digits and hyphens.
neoswitch_session_id() {
	printf '%s' "$1" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9-]*\)".*/\1/p' | head -n 1
}

# neoswitch_register records session $1 as process $2.
neoswitch_register() {
	state=$(neoswitch_state_dir)
	if [ -n "$1" ] && [ -d "$state" ]; then
		mkdir -p "$state/sessions" 2>/dev/null && printf '%s\n' "$2" >"$state/sessions/$1" 2>/dev/null
	fi
	return 0
}

# neoswitch_routed reports whether this session's requests may go through NeoSwitch: its env names a local NeoSwitch address, the project's settings do, or the session opted in. A window that applied the settings after it started may not show them in a hook's env, so the settings file counts too.
neoswitch_routed() {
	state=$(neoswitch_state_dir)
	case "${ANTHROPIC_BASE_URL:-}" in
	https://127.0.0.1:*) return 0 ;;
	http://127.0.0.1:*)
		# A NeoSwitch from before TLS wrote this form with its token. Other local proxies use it too, and so do `neoswitch claude` and `neoswitch serve`, whose sessions this hook must leave alone.
		if [ -n "${ANTHROPIC_AUTH_TOKEN:-}" ] && grep -qF "\"token\": \"$ANTHROPIC_AUTH_TOKEN\"" "$state/proxy.json" 2>/dev/null; then
			return 0
		fi
		;;
	esac
	[ -d "$state" ] || return 1
	if grep -q 'https://127.0.0.1:' "${CLAUDE_PROJECT_DIR:-.}/.claude/settings.local.json" 2>/dev/null; then
		return 0
	fi
	[ -n "$1" ] && grep -q "\"$1\"" "$state/opt-ins.json" 2>/dev/null
}

# neoswitch_hint offers /neoswitch:on in a new session that does not use NeoSwitch, at most once a day per project. Only when the last check of NeoSwitch's route passed (the "ready" file /neoswitch:on and /neoswitch:login keep), never in a project where the user ran /neoswitch:off, never on resume, /clear or compaction, and never with NEOSWITCH_NO_HINT set. It uses the shell alone: a session that does not use NeoSwitch starts no NeoSwitch program.
neoswitch_hint() {
	[ -z "${NEOSWITCH_NO_HINT:-}" ] || return 0
	case $1 in
	*'"source":"startup"'* | *'"source": "startup"'*) ;;
	*) return 0 ;;
	esac
	state=$(neoswitch_state_dir)
	[ -f "$state/ready" ] || return 0
	project=${CLAUDE_PROJECT_DIR:-$(pwd)}
	if [ -f "$state/declined" ] && grep -Fxq "$project" "$state/declined" 2>/dev/null; then
		return 0
	fi
	today=$(date +%Y-%m-%d)
	project_hash=$(printf '%s' "$project" | neoswitch_hash 2>/dev/null) || return 0
	[ -n "$project_hash" ] || return 0
	marker="$state/hinted/$project_hash"
	if [ "$(cat "$marker" 2>/dev/null)" = "$today" ]; then
		return 0
	fi
	mkdir -p "$state/hinted" 2>/dev/null && printf '%s\n' "$today" >"$marker" 2>/dev/null
	printf '%s\n' '{"systemMessage":"NeoSwitch is set up: /neoswitch:on answers this session with Gemini 4 Neon, and /neoswitch:off returns it to Claude any time."}'
	return 0
}
