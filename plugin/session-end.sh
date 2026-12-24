#!/bin/sh
# SessionEnd hook: tells the NeoSwitch daemon this session ended, so a project no other session uses goes back to Claude before the user can reopen it. Sessions not routed through a local proxy return here without starting NeoSwitch; a session that cannot reach the daemon is left to the daemon's own check.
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
. "$(dirname -- "$0")/session-common.sh"
input=$(cat)
id=$(neoswitch_session_id "$input")
pid=$(neoswitch_hook_pid "$1")
neoswitch_routed "$id" || exit 0
printf '%s' "$input" | "$(dirname -- "$0")/neoswitch.sh" --cached detach --pid "$pid" >/dev/null 2>&1 || true
exit 0
