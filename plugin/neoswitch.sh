#!/bin/sh
# Runs the NeoSwitch CLI bundled with this plugin. When Go is available, the binary is built from the plugin's own Go source on first use (and rebuilt when the source is newer) into the user's cache directory, which always matches the installed plugin exactly.
# Without Go, the script downloads the release binary named by the repository's VERSION file for this OS and architecture, verifies it against the release's checksums.txt and caches it per version; when the download fails, it runs the previously downloaded version if one is cached. The marketplace pins the plugin to a release tag, so the plugin source is always the tree that release binary was built from.
set -eu
# On Windows the plugin runs under Git Bash. Make sure its core tools are found even when Claude Code started bash with the Windows PATH, where system tools such as find.exe would otherwise answer first. Git for Windows keeps curl in /ucrt64 since 2.56 and in /mingw64 before.
case "${OSTYPE:-}" in
cygwin* | msys* | mingw*)
	case "$(command -v find 2>/dev/null || true)" in
	'' | */[Ss][Yy][Ss][Tt][Ee][Mm]32/*) PATH="/usr/bin:/ucrt64/bin:/mingw64/bin:${PATH:-}" ;;
	esac
	for tool in dirname sed tr cut mktemp rm mkdir mv basename head tail awk uname; do
		command -v "$tool" >/dev/null 2>&1 || { PATH="/usr/bin:/ucrt64/bin:/mingw64/bin:${PATH:-}"; break; }
	done
	;;
esac
# Tells the binary it runs from the plugin, which is what its update notice tells the user to update.
export NEOSWITCH_PLUGIN=1
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cache="${XDG_CACHE_HOME:-$HOME/.cache}/neoswitch"
system=$(uname -s 2>/dev/null || echo unknown)
exe=
case $system in MINGW* | MSYS* | CYGWIN*) exe=.exe ;; esac
# hash_stdin prints a short stable hash of stdin. cksum is the POSIX default; Windows Git Bash can rely on its bundled git or b2sum when coreutils is trimmed.
hash_stdin() {
	if command -v cksum >/dev/null 2>&1; then
		cksum | cut -d' ' -f1
	elif command -v sha256sum >/dev/null 2>&1; then
		sha256sum | cut -d' ' -f1 | cut -c1-16
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 | cut -d' ' -f1 | cut -c1-16
	elif command -v b2sum >/dev/null 2>&1; then
		b2sum | cut -d' ' -f1 | cut -c1-16
	elif command -v git >/dev/null 2>&1; then
		git hash-object --stdin | cut -c1-16
	else
		return 1
	fi
}
if ! root_hash=$(printf '%s' "$root" | hash_stdin); then
	echo "NeoSwitch cannot name its cache binary because none of cksum, sha256sum, shasum, b2sum or git is installed; install Git for Windows (https://git-scm.com/download/win), or install Go from https://go.dev/dl so the plugin can build it." >&2
	exit 1
fi
bin="$cache/neoswitch-$root_hash$exe"
# Hooks that run after every reply or as a session ends pass --cached: they run this plugin's binary when it is here, otherwise the latest release cached, even one older than the plugin source, and otherwise do nothing, rather than build or download in the middle of the user's session. The latest matters for a window whose plugin was updated meanwhile: its hooks then start the takeover that moves every open window to the update (docs/design-session-routing.md, "Updates").
# latest_cached prints the latest release among the binaries in the cache, or nothing.
latest_cached() {
	latest=
	latest_ver=
	for cached in "$cache"/neoswitch-*; do
		case $cached in *.tmp | *.build-failed) continue ;; esac
		if [ -f "$cached" ] && [ -x "$cached" ]; then
			cached_ver=$("$cached" version 2>/dev/null | cut -d' ' -f2 || true)
			# A binary that predates is-newer fails it, so a later release is never passed over for it; also replace an unparsable (e.g. dev) latest with any parsable release.
			if [ -z "$latest" ] ||
				([ -n "$cached_ver" ] && "$cached" is-newer "$cached_ver" "$latest_ver" 2>/dev/null) ||
				([ -n "$cached_ver" ] && "$cached" is-newer "$cached_ver" "v0.0.0" 2>/dev/null && ! "$cached" is-newer "$latest_ver" "v0.0.0" 2>/dev/null); then
				latest=$cached
				latest_ver=$cached_ver
			fi
		fi
	done
	printf '%s' "$latest"
}
if [ "${1:-}" = "--cached" ]; then
	shift
	latest=$(latest_cached)
	if [ -f "$bin" ] && [ -x "$bin" ]; then
		if [ ! -e "$root/.git" ] && [ -n "$latest" ] && [ "$latest" != "$bin" ]; then
			latest_ver=$("$latest" version 2>/dev/null | cut -d' ' -f2 || true)
			bin_ver=$("$bin" version 2>/dev/null | cut -d' ' -f2 || true)
			if [ -n "$latest_ver" ] && [ -n "$bin_ver" ] && "$latest" is-newer "$latest_ver" "$bin_ver" 2>/dev/null; then
				exec "$latest" "$@"
			fi
		fi
		exec "$bin" "$@"
	fi
	if [ -n "$latest" ]; then
		exec "$latest" "$@"
	fi
	exit 0
fi
current() {
	[ -x "$bin" ] && [ -z "$(find "$root/cmd" "$root/internal" "$root/go.mod" "$root/go.sum" -newer "$bin" \( -name '*.go' -o -name 'go.*' \) -print 2>/dev/null | head -n 1)" ]
}
# build_failed marks a source the installed Go could not build, so later runs download the prebuilt release instead of failing the same build again; a change to the source tries again.
build_failed="$bin.build-failed"
builds() {
	command -v go >/dev/null 2>&1 || return 1
	[ -f "$build_failed" ] || return 0
	[ -n "$(find "$root/cmd" "$root/internal" "$root/go.mod" "$root/go.sum" -newer "$build_failed" \( -name '*.go' -o -name 'go.*' \) -print 2>/dev/null | head -n 1)" ]
}
version=v$(tr -d ' \t\r\n' <"$root/VERSION")
# delegated_cached prints a strictly newer cached release to run in place of an older installed plugin for passive attach or read-only status (even when an older $bin is still on disk). Local git checkouts and explicit user commands (e.g. /neoswitch:on for rollbacks) still use their own source.
delegated_cached() {
	sub=${1:-}
	case $sub in
	attach | status) ;;
	*) return 1 ;;
	esac
	[ ! -e "$root/.git" ] || return 1
	latest=$(latest_cached)
	[ -n "$latest" ] && [ "$latest" != "$bin" ] || return 1
	latest_ver=$("$latest" version 2>/dev/null | cut -d' ' -f2 || true)
	[ -n "$latest_ver" ] && "$latest" is-newer "$latest_ver" "$version" 2>/dev/null || return 1
	printf '%s' "$latest"
}
# --ready [subcommand] exits 0 when a run would start at once (including when attach/status delegates to a strictly newer cached release), and 1 when it would first build or download NeoSwitch, so the plugin's mod can say so before a wait of up to a minute.
if [ "${1:-}" = "--ready" ]; then
	if current; then
		exit 0
	fi
	if delegated_cached "${2:-}" >/dev/null; then
		exit 0
	fi
	if ! builds; then
		for downloaded in "$cache"/neoswitch-"$version"-*; do
			case $downloaded in *.tmp) continue ;; esac
			if [ -f "$downloaded" ] && [ -x "$downloaded" ]; then
				exit 0
			fi
		done
	fi
	exit 1
fi
if newer=$(delegated_cached "${1:-}"); then
	exec "$newer" "$@"
fi
if current; then
	exec "$bin" "$@"
fi
preparing="NeoSwitch: getting ready after an install or update; this can take up to a minute."
# removal is where the README says how to turn NeoSwitch off or remove it by hand.
removal="https://github.com/yldm-ai/neo-switch#turn-it-off-update-or-remove"

# unavailable reports why this plugin's NeoSwitch cannot run ($1). A NeoSwitch that ran here before is still in the cache, and an earlier version beats none: the user's way back, /neoswitch:off, must not depend on what just failed. The line starting "NeoSwitch fallback:" says so, and the session start hook shows it, since the earlier version cannot know it runs in place of a later one. Without any, /neoswitch:off says how to take NeoSwitch out of the project by hand, since only a NeoSwitch that ran can have put it there.
unavailable() {
	reason=$1
	shift
	latest=$(latest_cached)
	if [ -n "$latest" ]; then
		echo "NeoSwitch fallback: $reason Until then it runs the earlier $("$latest" version 2>/dev/null || basename "$latest") it ran before." >&2
		exec "$latest" "$@"
	fi
	echo "$reason" >&2
	if [ "${subcommand:-}" = off ]; then
		settings="${project:-.}/.claude/settings.local.json"
		echo "NeoSwitch could not run, so it did not switch anything off: $reason"
		echo "To take NeoSwitch out of this project by hand, open $settings and change its \"env\" object:"
		echo "- Delete ANTHROPIC_BASE_URL when it starts with https://127.0.0.1: (or, from earlier versions, http://127.0.0.1:, together with the ANTHROPIC_AUTH_TOKEN next to it)."
		echo "- In ANTHROPIC_CUSTOM_HEADERS, delete the X-NeoSwitch-Token line, and the whole entry when nothing else is left."
		echo "- Delete NODE_EXTRA_CA_CERTS when it names tls/bundle.pem in NeoSwitch's folder; if you had a CA file of your own there, put its path back instead."
		echo "- Delete CLAUDE_CODE_GATEWAY_HINT_HEADERS set to 1 and CLAUDE_CODE_USE_GATEWAY set to 0, unless you set them yourself."
		echo "Then start a new Claude Code session: it uses Claude."
		echo "To remove NeoSwitch completely, follow $removal"
		exit 0
	fi
	exit 1
}
subcommand=${1:-}
project=${2:-}

# prune removes the binaries of other plugin versions from the cache, keeping $1, the one about to run, builds or downloads still in progress, and binaries of later releases: a window still running an earlier plugin rebuilds its own binary when the user clears or resumes a session there, and removing the update then would put every window's hooks back on the earlier release. A daemon started from a removed binary keeps running until a later release takes its port over (see docs/design-session-routing.md, "Updates").
prune() {
	keep=$("$1" version 2>/dev/null | cut -d' ' -f2)
	for old in "$cache"/neoswitch-*; do
		case $old in
		"$1" | *.tmp | *.build-failed) ;;
		*)
			if [ -f "$old" ] && ! "$1" is-newer "$("$old" version 2>/dev/null | cut -d' ' -f2)" "$keep" 2>/dev/null; then
				# Windows refuses to remove a binary still running in another window; leaving it is harmless.
				rm -f "$old" 2>/dev/null || true
			fi
			;;
		esac
	done
}

if builds; then
	mkdir -p "$cache"
	echo "$preparing" >&2
	# The version names the plugin's source: the release it follows plus the plugin directory, which Claude Code names after the installed version or commit.
	plugin_dir=$(printf '%s' "$(basename "$root")" | tr -c 'A-Za-z0-9._-' '_')
	# Build into a private folder and move the finished binary into place, so a second window starting at the same time never executes a half-written $bin.
	build_tmp=$(mktemp -d "$cache/.build.XXXXXX")
	trap 'rm -rf "$build_tmp"' EXIT
	trap 'exit 1' INT TERM
	tmpbin="$build_tmp/neoswitch$exe"
	if (cd "$root" && go build -trimpath -ldflags "-s -w -X main.version=$version+source.$plugin_dir" -o "$tmpbin" ./cmd/neoswitch) >&2; then
		rm -f "$build_failed"
		if ! mv -f "$tmpbin" "$bin" 2>/dev/null; then
			if [ ! -x "$bin" ]; then
				rm -rf "$build_tmp"
				echo "NeoSwitch built itself but could not install the binary at $bin." >&2
				exit 1
			fi
		fi
		rm -rf "$build_tmp"
		trap - EXIT INT TERM
		prune "$bin"
		exec "$bin" "$@"
	fi
	# The marketplace pins the plugin to a release, so the prebuilt binary of that release is the same NeoSwitch.
	rm -rf "$build_tmp"
	trap - EXIT INT TERM
	go version >"$build_failed" 2>/dev/null || : >"$build_failed"
	echo "NeoSwitch could not build itself with $(go version 2>/dev/null || echo the installed Go), so it uses the prebuilt NeoSwitch $version." >&2
fi

case $system in
Darwin) os=darwin ;;
Linux) os=linux ;;
MINGW* | MSYS* | CYGWIN*) os=windows ;;
*) os= ;;
esac
machine=$(uname -m 2>/dev/null || echo unknown)
case $machine in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) arch= ;;
esac
if [ -z "$os" ] || [ -z "$arch" ] || { [ "$os" = windows ] && [ "$arch" != amd64 ]; }; then
	platform_note=
	if [ "$os" = windows ] && [ "$arch" = arm64 ]; then
		platform_note=' (Windows ARM64 is not supported yet; use x64 Windows)'
	fi
	unavailable "NeoSwitch has no prebuilt binary for $system $machine$platform_note; install Go from https://go.dev/dl so the plugin can build it, then try again." "$@"
fi
release="$cache/neoswitch-$version-${os}_$arch$exe"
if [ ! -x "$release" ]; then
	if command -v sha256sum >/dev/null 2>&1; then
		sha256() { sha256sum "$1" | cut -d' ' -f1; }
	elif command -v shasum >/dev/null 2>&1; then
		sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
	elif command -v certutil >/dev/null 2>&1; then
		sha256() { certutil -hashfile "$1" SHA256 | sed -n '2p' | tr -d ' \r\n' | tr 'A-F' 'a-f'; }
	else
		unavailable "NeoSwitch cannot verify the prebuilt binary because neither sha256sum, shasum nor certutil is installed; install Git for Windows (https://git-scm.com/download/win), or install Go from https://go.dev/dl so the plugin can build it, then try again." "$@"
	fi
	if ! command -v curl >/dev/null 2>&1; then
		unavailable "NeoSwitch cannot download the prebuilt binary because curl is not installed; install Git for Windows (https://git-scm.com/download/win), or install Go from https://go.dev/dl so the plugin can build it, then try again." "$@"
	fi
	asset="neoswitch_${version}_${os}_$arch$exe"
	base="https://github.com/yldm-ai/neo-switch/releases/download/$version"
	mkdir -p "$cache"
	tmp=$(mktemp -d "$cache/.download.XXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	echo "$preparing" >&2
	echo "NeoSwitch: downloading $asset ..." >&2
	if ! curl -fsSL --connect-timeout 15 --max-time 300 -o "$tmp/checksums.txt" "$base/checksums.txt" || ! curl -fsSL --connect-timeout 15 --max-time 300 -o "$tmp/$asset" "$base/$asset"; then
		# An update installed while offline would otherwise stop every session until the network is back. prune only runs after a verified download, so the previous version's binary is still cached; it runs until the download succeeds.
		rm -rf "$tmp"
		trap - EXIT INT TERM
		unavailable "NeoSwitch could not download $asset from $base; check the network, or install Go from https://go.dev/dl so the plugin can build it. It tries again next time." "$@"
	fi
	want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1; exit }' "$tmp/checksums.txt")
	got=$(sha256 "$tmp/$asset")
	if [ -z "$want" ] || [ "$want" != "$got" ]; then
		rm -rf "$tmp"
		trap - EXIT INT TERM
		unavailable "NeoSwitch refused the downloaded $asset: its SHA-256 ($got) does not match checksums.txt (${want:-no entry}), so it was not run." "$@"
	fi
	if command -v chmod >/dev/null 2>&1; then chmod +x "$tmp/$asset"; fi
	# Install the verified file with one rename within the cache folder. A second window that downloaded it too may have installed it already; its copy is the same verified binary.
	if [ ! -x "$release" ]; then
		mv -f "$tmp/$asset" "$release" 2>/dev/null || true
	fi
	if [ ! -f "$release" ] || [ ! -x "$release" ]; then
		rm -rf "$tmp"
		trap - EXIT INT TERM
		unavailable "NeoSwitch verified $asset but could not install it in $cache; check the folder's permissions and try again." "$@"
	fi
	rm -rf "$tmp"
	trap - EXIT INT TERM
	echo "NeoSwitch: verified $asset." >&2
	prune "$release"
fi
exec "$release" "$@"
