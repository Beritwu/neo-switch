# Windows support

NeoSwitch runs natively on Windows x64 through Claude Code's Windows CLI, without WSL and without modifying the Windows system proxy or certificate store. This page lists the supported combinations, how the Windows path differs from macOS and Linux, and the known limitations and rollback steps.

## Support matrix

| Component | Windows status | Requirements and notes |
|---|---|---|
| Windows x64 native CLI | Supported through the Windows bundle | Windows 11 x64 is the target. The automated verification in this change ran on Windows Server 2022 Standard x64 (10.0.20348), which uses the same Win32 process APIs; a Windows 11 x64 host result should be recorded separately before release notes claim that exact OS. |
| Windows ARM64 | Not supported | No verified release asset is published. The launcher reports that Windows ARM64 is not supported yet and points to x64 Windows or a Go build; a Go toolchain can still build from source, but that path is not verified. |
| Shell for plugin hooks and commands | Git for Windows (Git Bash) required | The plugin's hooks declare `"shell": "bash"` and the command mod runs `plugin/neoswitch.sh` with Git Bash. Git for Windows in the standard install location, on `PATH`, or named by `CLAUDE_CODE_GIT_BASH_PATH` is found automatically. PowerShell-only and MSYS-less environments are not supported. |
| Claude Code CLI | 2.1.326 or later for native `/neoswitch:*` commands | The command mod requires Claude Code's `command.run` and `isTextDisplayOnly` support (2.1.326); older versions fall back to plugin skills, which still need Git Bash. The hook path uses the real `CLAUDE_PID` Claude Code exports. |
| Binary selection and cache | Windows amd64 release asset | `plugin/neoswitch.sh` looks for `neoswitch_v<version>_windows_amd64.exe` and `checksums.txt` in the pinned GitHub release, verifies SHA-256 before anything is executable, installs by rename into the cache as `neoswitch-v<version>-windows_amd64.exe`, and keeps an earlier verified cached binary usable when a download or verification fails. The temp download is never executed. |
| Build from source | Supported when Go is on `PATH` | Builds into a private `.build.XXXXXX` cache folder and moves the finished `.exe` into place. Missing Go is not an error: the verified prebuilt release is used instead. |
| Session tracking | Supported | The daemon uses `OpenProcess`/`GetExitCodeProcess` and process creation time (`GetProcessTimes`) instead of Unix signal 0. A reused PID cannot inherit an earlier session's opt-in. Unknown process identity keeps the session pending instead of falsely marking it dead or opted in. |
| Updates and rollback | Close all NeoSwitch windows | Daemon handover is disabled on Windows. A newer plugin version stays cached while existing windows keep the daemon they started; once every NeoSwitch window closes and a new one starts, the next version runs. Rollback uses the same rule after installing the earlier release; no manual `.claude/settings.local.json` edit is needed. |
| Antigravity CLI (`agy`) | Manual installation on Windows | Google's shell installer is for macOS and Linux only. `/neoswitch:login` reports `https://antigravity.google/download` and installs nothing itself; Gemini API key and Vertex AI backends work normally. |
| Real account backend on Windows | Not verified in the Windows test host | The Windows automated tests use scripted/stand-in backends and do not claim a live Antigravity or Gemini account run. Record a separate, sanitized real-backend run before release notes claim that combination. |

## Requirements and first launch

1. Install Claude Code on Windows 11 x64 and install Git for Windows (the default `C:\Program Files\Git` location is detected; otherwise set `CLAUDE_CODE_GIT_BASH_PATH` to `bash.exe`).
2. Install the plugin from Claude Code as described in the README, then run `/neoswitch:status` or `/neoswitch:on` in the project.
3. On first use the plugin builds `neoswitch.exe` with Go when Go is installed, or downloads and verifies the Windows x64 release asset otherwise. `curl` and one of `sha256sum`, `shasum` or `certutil` must be available in the Git Bash environment; a missing tool is reported with the recovery step and an earlier cached binary remains usable.
4. The plugin state directory is `%APPDATA%\neoswitch\` (`NEOSWITCH_STATE_DIR` overrides it), matching Go's `os.UserConfigDir` on Windows. The plugin cache is under Git Bash's home directory: `$XDG_CACHE_HOME/neoswitch/` or `~/.cache/neoswitch/` (normally `C:\Users\<you>\.cache\neoswitch\`).

Project configuration keeps the same project-level design as macOS and Linux: NeoSwitch records the fields it adds to `.claude/settings.local.json` in its state folder and restores only entries it still owns, keeping the user's original `NODE_EXTRA_CA_CERTS`, `ANTHROPIC_CUSTOM_HEADERS`, and unrelated runtime changes. The connection stays loopback-only and TLS-only; no system proxy or global trust-store change is made.

## Known limitations

- **Git Bash is required for plugin hooks and commands.** If Git Bash is missing, Claude Code cannot run the plugin's bash hooks and reports a hook error; the command mod shows `Git Bash was not found` with the Git for Windows link and `CLAUDE_CODE_GIT_BASH_PATH` hint. No fallback to PowerShell is attempted.
- **No in-place daemon handover on Windows.** Unlike macOS and Linux, an update or rollback does not move open windows to a new daemon. Close every Claude Code window that uses NeoSwitch, reopen Claude Code, and run the command again. Existing windows continue on their old version until closed.
- **Windows ARM64 is not supported.** The release has no ARM64 Windows asset and the launcher tells the user to use x64 Windows or install Go; the ARM64 build-from-source path is unverified.
- **`agy` is installed manually on Windows.** `/neoswitch:login` gives the Google download page instead of running the macOS/Linux shell installer, so Antigravity sign-in requires installing `agy` yourself first. Gemini API key and Vertex AI do not use `agy`.
- **Sign-in needs the browser on the same machine.** The link-and-code sign-in that `/neoswitch:login` offers on macOS and Linux, for SSH and other devices, is not available on Windows: `/neoswitch:login` signs in through the local browser, and `/neoswitch:login <code>` does not apply. To switch Google accounts, run `neoswitch antigravity login` in a terminal.
- **Windows 11 x64 and real backends need their own recorded verification.** The development host for this change is Windows Server 2022 x64; the support matrix marks the Windows 11 host and live-backend combinations as not yet verified rather than claiming them. Automated tests, `go vet`, plugin validation, TypeScript type-checking, and the Windows CI job cover the native process, hook, download/verification, path, and command-mod behaviors that can run without a live account.

## Upgrade and rollback

Upgrade:

1. Update the plugin in Claude Code (`/plugin` or the marketplace update commands in the README). The new plugin version may cache its own verified binary while old windows are still open.
2. Close every Claude Code window that uses NeoSwitch. Open Claude Code again in the project and run `/neoswitch:on` if needed. The daemon that starts now is the new version; the project settings do not need manual edits.
3. Verify with `/neoswitch:status`; `-v` shows the running version and backend.

Rollback without manual config edits:

1. Close every Claude Code window that uses NeoSwitch.
2. Install the earlier published plugin version through Claude Code's plugin/marketplace flow (pin the marketplace to the earlier published tag if your installation pins a version). If that version's Windows binary is still in the cache, the launcher uses it; otherwise it downloads and verifies `neoswitch_v<version>_windows_amd64.exe` against that release's `checksums.txt`.
3. Open Claude Code in the project and run `/neoswitch:status`. If you need to leave NeoSwitch entirely, run `/neoswitch:off` in each project before removing the plugin as the README describes.

To remove cached programs and state on Windows, delete `C:\Users\<you>\.cache\neoswitch\` (or `%XDG_CACHE_HOME%\neoswitch\`) and `%APPDATA%\neoswitch\` (or `NEOSWITCH_STATE_DIR`) after closing all NeoSwitch windows. Google sign-in stays in `agy`, not in NeoSwitch.

## Automated verification

The Windows CI job in [`.github/workflows/test.yml`](../.github/workflows/test.yml) runs the native Go test suite (`go test -json ./...`), `go vet ./...`, `claude plugin validate .`, and TypeScript type-checking on `windows-latest`. It prints passed/failed/skipped counts and every skip reason to the job summary and fails if a required native test is missing or not passed. The tests cover release download and SHA-256 refusal, atomic concurrent first launch, Chinese/space/parenthesis/drive-letter paths, missing-tool and ARM64 messages, `CLAUDE_PID` and `/proc/<pid>/winpid` hook pid mapping, Stop not unregistering a window, SessionEnd detaching, and the daemon's Windows PID liveness and PID-reuse checks. Existing Linux checks (including `-race` and the end-to-end suite) still run unchanged.
