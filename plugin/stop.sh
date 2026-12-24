#!/bin/sh
# Stop hook: checks that a reply showing NeoSwitch's Google sign-in link shows it exactly (see checkRelayedLink). Almost no reply carries that link, so those return here without starting NeoSwitch. The hook never fails the turn: a problem in the check only skips it. A finished reply is not the end of the session, so this hook must not unregister the window.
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
input=$(cat)
case $input in
*accounts.google.com*) ;;
*) exit 0 ;;
esac
printf '%s' "$input" | "$(dirname -- "$0")/neoswitch.sh" --cached sign-in-check 2>/dev/null || true
exit 0
