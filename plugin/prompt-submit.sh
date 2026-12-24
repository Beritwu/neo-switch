#!/bin/sh
# UserPromptSubmit hook: before a prompt of a session whose requests go through NeoSwitch, make sure the daemon answers, starting it again if it stopped, for example after a crash, or after the last session it knew about ended while this window still used it. Sessions that do not use NeoSwitch return here after a few shell tests.
#
# This hook's plain output would reach the model, so only a systemMessage, which Claude Code shows the user, gets through: once per session, about auto mode in a session that Gemini answers (cmd/neoswitch/automode.go).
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
neoswitch_register "$id" "$pid"
neoswitch_routed "$id" || exit 0
mode=$(printf '%s' "$input" | sed -n 's/.*"permission_mode"[[:space:]]*:[[:space:]]*"\([A-Za-z]*\)".*/\1/p' | head -n 1)
note=$("$(dirname -- "$0")/neoswitch.sh" --cached attach --quiet --pid "$pid" --session "$id" ${mode:+--mode "$mode"} 2>/dev/null </dev/null) || true
case $note in
'{"systemMessage":'*) printf '%s\n' "$note" ;;
esac
exit 0
