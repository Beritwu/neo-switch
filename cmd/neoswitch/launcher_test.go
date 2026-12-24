package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// pluginShell finds the POSIX shell the plugin scripts run under: sh elsewhere, and Git Bash on Windows, where Claude Code runs them too. It also returns the PATH entries holding that shell's tools.
func pluginShell(t *testing.T) (shell, tools string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		path, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("sh is not installed")
		}
		return path, ""
	}
	var candidates []string
	for _, key := range []string{"NEOSWITCH_TEST_BASH", "CLAUDE_CODE_GIT_BASH_PATH"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			candidates = append(candidates, value)
		}
	}
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles(x86)")} {
		if root != "" {
			candidates = append(candidates, filepath.Join(root, "Git", "bin", "bash.exe"), filepath.Join(root, "Git", "usr", "bin", "bash.exe"))
		}
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		candidates = append(candidates, filepath.Join(local, "Programs", "Git", "bin", "bash.exe"), filepath.Join(local, "Programs", "Git", "usr", "bin", "bash.exe"))
	}
	if path, err := exec.LookPath("bash"); err == nil && !strings.Contains(strings.ToLower(path), `\windows\system32\`) {
		candidates = append(candidates, path)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err != nil || info.IsDir() {
			continue
		}
		if out, err := exec.Command(candidate, "--version").Output(); err == nil && strings.Contains(strings.ToLower(string(out)), "bash") {
			return candidate, shellTools(candidate)
		}
	}
	t.Skip("Git Bash is not installed; set NEOSWITCH_TEST_BASH to a Git bash.exe to run the plugin shell tests")
	return "", ""
}

// pathControlledShell is pluginShell for tests that put stand-ins such as a fake curl first on PATH. Git for Windows' bin\bash.exe is a wrapper that puts Git's own tools ahead of the PATH it is given, which would run the real curl, so these tests start the usr\bin\bash.exe behind it.
func pathControlledShell(t *testing.T) (shell, tools string) {
	t.Helper()
	shell, tools = pluginShell(t)
	if runtime.GOOS == "windows" {
		direct := filepath.Join(filepath.Dir(filepath.Dir(shell)), "usr", "bin", "bash.exe")
		if info, err := os.Stat(direct); err == nil && !info.IsDir() {
			return direct, shellTools(direct)
		}
	}
	return shell, tools
}

// shellTools lists the folders next to bash that hold Git for Windows' POSIX tools.
func shellTools(shell string) string {
	dir := filepath.Dir(shell)
	var dirs []string
	add := func(path string) {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			dirs = append(dirs, path)
		}
	}
	add(dir)
	if strings.EqualFold(filepath.Base(dir), "bin") {
		root := filepath.Dir(dir)
		add(filepath.Join(root, "usr", "bin"))
		if strings.EqualFold(filepath.Base(root), "usr") {
			root = filepath.Dir(root)
		}
		add(filepath.Join(root, "ucrt64", "bin"))
		add(filepath.Join(root, "mingw64", "bin"))
		add(filepath.Join(root, "clangarm64", "bin"))
		add(filepath.Join(root, "cmd"))
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// shellEnv is a minimal environment for the shell scripts. On Windows it keeps the variables Git Bash needs to start; PATH is what the test controls.
func shellEnv(pathEnv string, extra ...string) []string {
	env := []string{"PATH=" + pathEnv}
	if runtime.GOOS == "windows" {
		for _, key := range []string{"SystemRoot", "windir", "TEMP", "TMP", "COMSPEC"} {
			if value := os.Getenv(key); value != "" {
				env = append(env, key+"="+value)
			}
		}
	}
	return append(env, extra...)
}

// fakeTools creates a folder of stand-ins for curl, cksum and optionally a Go that cannot build, first on PATH. On Windows the shell's own tools follow it; elsewhere every tool is symlinked so a Go installed on the machine is not found.
func fakeTools(t *testing.T, tools string, brokenGo bool) (fakeBin, pathEnv string) {
	t.Helper()
	fakeBin = t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	goStub := "#!/bin/sh\ncase $1 in version) echo 'go version go1.0 test' ;; *) echo 'go: go.mod requires a newer go' >&2; exit 1 ;; esac\n"
	if runtime.GOOS == "windows" {
		write("curl", "#!/bin/sh\nexit 22\n")
		// A deterministic checksum of the input keeps each test plugin tree's cache name distinct and predictable across Git Bash installs and their trimmed coreutils.
		write("cksum", "#!/bin/sh\nif command -v b2sum >/dev/null 2>&1; then b2sum | cut -d' ' -f1 | cut -c1-8\nelif command -v git >/dev/null 2>&1; then git hash-object --stdin | cut -c1-8\nelse awk '{ n += length($0) } END { printf \"%08d 1\\n\", n }'\nfi\n")
		write("sha256sum", "#!/bin/sh\necho '0000000000000000000000000000000000000000000000000000000000000000  '\"$1\"\n")
		if brokenGo {
			write("go", goStub)
		}
		return fakeBin, fakeBin + string(os.PathListSeparator) + tools
	}
	for _, tool := range []string{"sh", "cat", "sed", "tr", "cksum", "cut", "find", "uname", "mktemp", "rm", "mkdir", "mv", "basename", "dirname", "awk", "chmod", "head", "tail", "date", "grep", "sha256sum", "shasum"} {
		if path, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(path, filepath.Join(fakeBin, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("curl", "#!/bin/sh\nexit 22\n")
	if brokenGo {
		write("go", goStub)
	}
	return fakeBin, fakeBin
}

// pluginExe is the suffix the launcher gives its cached Windows executable.
func pluginExe() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// pluginCacheKey computes the cache name the launcher uses for the plugin tree root.
func pluginCacheKey(t *testing.T, shell, pathEnv, root string) string {
	t.Helper()
	// Normalise the root through the shell as neoswitch.sh does, so Windows paths and Git Bash paths hash the same.
	cmd := exec.Command(shell, "-c", `root=$(CDPATH='' cd -- "$1" && pwd); printf '%s' "$root" | cksum | cut -d' ' -f1`, "_", root)
	cmd.Env = shellEnv(pathEnv)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// pluginScriptCommand runs a script of the plugin folder with the test's shell on Windows, where a .sh file is not an executable on its own.
func pluginScriptCommand(shell, script string, args ...string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command(shell, append([]string{script}, args...)...)
	}
	return exec.Command(script, args...)
}

// launcher copies plugin/neoswitch.sh and the session start hook into a plugin tree of its own, on a PATH with a curl that always fails, as for a user offline right after an update, and with a Go whose builds fail when brokenGo is set (no Go otherwise). It returns a function that runs a script of the plugin folder with a cache folder of the test's choosing.
func launcher(t *testing.T, brokenGo bool) func(cache string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	shell, tools := pathControlledShell(t)
	root := t.TempDir()
	for _, dir := range []string{"plugin", "cmd", "internal"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"neoswitch.sh", "session-start.sh", "session-common.sh"} {
		script, err := os.ReadFile(filepath.Join("..", "..", "plugin", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "plugin", name), script, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("9.9.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, pathEnv := fakeTools(t, tools, brokenGo)
	state := t.TempDir()
	return func(cache string, args ...string) (string, string, error) {
		script := "neoswitch.sh"
		if len(args) > 0 && strings.HasSuffix(args[0], ".sh") {
			script, args = args[0], args[1:]
		}
		cmd := pluginScriptCommand(shell, filepath.Join(root, "plugin", script), args...)
		// The hook reads a routed session's input from stdin; NeoSwitch's address in the env makes it routed.
		cmd.Stdin = strings.NewReader(`{"session_id":"s1","source":"startup"}`)
		cmd.Env = shellEnv(pathEnv, "HOME="+t.TempDir(), "XDG_CACHE_HOME="+cache, "NEOSWITCH_STATE_DIR="+state, "ANTHROPIC_BASE_URL=https://127.0.0.1:1", "TMPDIR="+t.TempDir())
		var out, errOut strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		return out.String(), errOut.String(), err
	}
}

// cachedNeoSwitch puts a stand-in for an earlier NeoSwitch into cache/neoswitch, which reports its arguments.
func cachedNeoSwitch(t *testing.T, cache string) {
	t.Helper()
	dir := filepath.Join(cache, "neoswitch")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\ncase $1 in version) echo 'neoswitch v0.4.0' ;; is-newer) exit 1 ;; attach) echo '{\"systemMessage\":\"NeoSwitch v9.9.9 is available.\"}' ;; *) echo \"earlier NeoSwitch ran: $*\" ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "neoswitch-v0.4.0-any"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
}

// When this plugin's NeoSwitch cannot be had, a NeoSwitch that ran before still does the job, so /neoswitch:off never depends on what just failed.
func TestLauncherFallsBackToTheCachedNeoSwitch(t *testing.T) {
	run := launcher(t, false)
	cache := t.TempDir()
	cachedNeoSwitch(t, cache)
	stdout, stderr, err := run(cache, "off", "/some/project")
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	if !strings.Contains(stdout, "earlier NeoSwitch ran: off /some/project") {
		t.Fatalf("stdout %q", stdout)
	}
	if !strings.Contains(stderr, "NeoSwitch fallback: NeoSwitch could not download") || !strings.Contains(stderr, "earlier neoswitch v0.4.0") {
		t.Fatalf("the fallback is not explained: %q", stderr)
	}
}

// A Go that cannot build the plugin's source is no reason to run an earlier NeoSwitch: the prebuilt release of the same version is the same program, so it is downloaded instead, and the failing build is not tried again for the same source.
func TestLauncherDownloadsWhenGoCannotBuild(t *testing.T) {
	run := launcher(t, true)
	cache := t.TempDir()
	_, stderr, _ := run(cache, "status")
	if !strings.Contains(stderr, "could not build itself with go version go1.0 test, so it uses the prebuilt NeoSwitch v9.9.9") || !strings.Contains(stderr, "downloading neoswitch_v9.9.9") {
		t.Fatalf("stderr %q", stderr)
	}
	_, stderr, _ = run(cache, "status")
	if strings.Contains(stderr, "could not build") {
		t.Fatalf("the failed build ran again: %q", stderr)
	}
}

// The session start hook shows why an earlier NeoSwitch answers: that NeoSwitch cannot know, and its own message (here, that an update is available) would leave the user thinking the update had worked.
func TestSessionStartSaysWhenAnEarlierNeoSwitchRuns(t *testing.T) {
	run := launcher(t, false)
	cache := t.TempDir()
	cachedNeoSwitch(t, cache)
	stdout, stderr, err := run(cache, "session-start.sh", "123")
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	var message struct{ SystemMessage string }
	if err := json.Unmarshal([]byte(stdout), &message); err != nil {
		t.Fatalf("not a hook message: %q (%v)", stdout, err)
	}
	if !strings.HasPrefix(message.SystemMessage, "NeoSwitch: NeoSwitch could not download") || !strings.Contains(message.SystemMessage, "earlier neoswitch v0.4.0") || !strings.HasSuffix(message.SystemMessage, "NeoSwitch v9.9.9 is available.") {
		t.Fatalf("message %q", message.SystemMessage)
	}
}

// Without any NeoSwitch, /neoswitch:off says exactly what to remove by hand and where the full removal is described, instead of failing like the session it should rescue.
func TestLauncherOffWithoutNeoSwitchSaysHowToRemoveItByHand(t *testing.T) {
	run := launcher(t, false)
	stdout, stderr, err := run(t.TempDir(), "off", "/some/project")
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	for _, want := range []string{"did not switch anything off", "/some/project/.claude/settings.local.json", "ANTHROPIC_BASE_URL", "http://127.0.0.1:", "X-NeoSwitch-Token line", "tls/bundle.pem", "put its path back", "CLAUDE_CODE_GATEWAY_HINT_HEADERS", "start a new Claude Code session", "#turn-it-off-update-or-remove"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("missing %q in %q", want, stdout)
		}
	}
}

func TestLauncherFailsOtherCommandsWithoutNeoSwitch(t *testing.T) {
	run := launcher(t, false)
	stdout, stderr, err := run(t.TempDir(), "attach", "--pid", "1")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || stdout != "" || !strings.Contains(stderr, "could not download") {
		t.Fatalf("err %v, stdout %q, stderr %q", err, stdout, stderr)
	}
}

func TestLauncherAttachDelegatesToStrictlyNewerCachedBinary(t *testing.T) {
	shell, tools := pathControlledShell(t)
	newCacheWithNewerStub := func(t *testing.T, ver string) (string, string) {
		t.Helper()
		cache := t.TempDir()
		dir := filepath.Join(cache, "neoswitch")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		stub := "#!/bin/sh\ncase $1 in\nversion) echo 'neoswitch " + ver + "' ;;\nis-newer) [ \"$2\" = \"" + ver + "\" ] && [ \"$3\" != \"" + ver + "\" ] ;;\n*) echo \"newer ran: $*\" ;;\nesac\n"
		p := filepath.Join(dir, "neoswitch-newer")
		if err := os.WriteFile(p, []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		return cache, p
	}

	setupPlugin := func(t *testing.T, ver string, withGitFile bool) (string, func(cache string, args ...string) (string, string, error)) {
		t.Helper()
		root := t.TempDir()
		for _, dir := range []string{"plugin", "cmd", "internal"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"neoswitch.sh", "session-start.sh", "session-common.sh"} {
			script, err := os.ReadFile(filepath.Join("..", "..", "plugin", name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "plugin", name), script, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte(ver+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if withGitFile {
			if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /tmp/fake\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		fakeBin, pathEnv := fakeTools(t, tools, false)
		// Both go and curl fail loudly if invoked, proving attach delegated cleanly without rebuilding.
		for name, body := range map[string]string{
			"go":   "#!/bin/sh\necho 'go-was-invoked' >&2; exit 1\n",
			"curl": "#!/bin/sh\necho 'curl-was-invoked' >&2; exit 22\n",
		} {
			if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		state := t.TempDir()
		return root, func(cache string, args ...string) (string, string, error) {
			cmd := pluginScriptCommand(shell, filepath.Join(root, "plugin", "neoswitch.sh"), args...)
			cmd.Env = shellEnv(pathEnv, "HOME="+t.TempDir(), "XDG_CACHE_HOME="+cache, "NEOSWITCH_STATE_DIR="+state, "TMPDIR="+t.TempDir())
			var out, errOut strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &errOut
			err := cmd.Run()
			return out.String(), errOut.String(), err
		}
	}

	// 1. Passive attach in an older installed plugin silently delegates to strictly newer cached release without calling go/curl.
	_, runOld := setupPlugin(t, "0.4.28", false)
	cache, _ := newCacheWithNewerStub(t, "v0.4.32")
	stdout, stderr, err := runOld(cache, "attach", "--pid", "42")
	if err != nil || !strings.Contains(stdout, "newer ran: attach --pid 42") || stderr != "" {
		t.Fatalf("attach delegation: stdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	// 2. Explicit user command (on) does NOT silently delegate so intentional rollbacks still build/download their own version.
	_, stderrOn, _ := runOld(cache, "on", "/proj")
	if !strings.Contains(stderrOn, "go-was-invoked") {
		t.Fatalf("explicit command should still attempt own build for rollback: stderr=%q", stderrOn)
	}

	// 3. A git worktree (.git regular file) disables attach delegation so local dev trees build their own source.
	_, runWorktree := setupPlugin(t, "0.4.28", true)
	_, stderrWT, _ := runWorktree(cache, "attach", "--pid", "42")
	if !strings.Contains(stderrWT, "go-was-invoked") {
		t.Fatalf("worktree attach should build own source: stderr=%q", stderrWT)
	}

	// 4. --cached prefers a strictly newer cached binary over an older $bin.
	root, runOld2 := setupPlugin(t, "0.4.28", false)
	cache2, _ := newCacheWithNewerStub(t, "v0.4.32")
	// Compute $bin path the same way neoswitch.sh does and place an older v0.4.28 stub there.
	_, pathEnv := fakeTools(t, tools, false)
	oldBin := filepath.Join(cache2, "neoswitch", "neoswitch-"+pluginCacheKey(t, shell, pathEnv, root)+pluginExe())
	oldStub := "#!/bin/sh\ncase $1 in version) echo 'neoswitch v0.4.28' ;; is-newer) exit 1 ;; *) echo 'older bin ran' ;; esac\n"
	if err := os.WriteFile(oldBin, []byte(oldStub), 0o755); err != nil {
		t.Fatal(err)
	}
	stdoutC, stderrC, err := runOld2(cache2, "--cached", "label")
	if err != nil || !strings.Contains(stdoutC, "newer ran: label") || stderrC != "" {
		t.Fatalf("--cached prefer newer: stdout=%q stderr=%q err=%v", stdoutC, stderrC, err)
	}

	// 5. Read-only status in an older installed plugin delegates to strictly newer cached release even when an older $bin is already on disk, and --ready status exits 0 while --ready on exits 1.
	stdoutS, stderrS, err := runOld2(cache2, "status", "/proj")
	if err != nil || !strings.Contains(stdoutS, "newer ran: status /proj") || stderrS != "" {
		t.Fatalf("status delegation with existing old $bin: stdout=%q stderr=%q err=%v", stdoutS, stderrS, err)
	}
	if _, _, err := runOld(cache, "--ready", "status"); err != nil {
		t.Fatalf("--ready status should succeed when newer cached release exists: %v", err)
	}
	if _, _, err := runOld(cache, "--ready", "on"); err == nil {
		t.Fatal("--ready on should still require own build when $bin is absent")
	}

	// 6. Local git worktree --cached keeps its own $bin instead of letting a newer cached release override it.
	wtRoot, runWT2 := setupPlugin(t, "0.4.28", true)
	wtBin := filepath.Join(cache2, "neoswitch", "neoswitch-"+pluginCacheKey(t, shell, pathEnv, wtRoot)+pluginExe())
	if err := os.WriteFile(wtBin, []byte(oldStub), 0o755); err != nil {
		t.Fatal(err)
	}
	stdoutWTC, _, err := runWT2(cache2, "--cached", "label")
	if err != nil || !strings.Contains(stdoutWTC, "older bin ran") {
		t.Fatalf("worktree --cached should keep own $bin: stdout=%q err=%v", stdoutWTC, err)
	}

	// 7. latest_cached skips past a lexicographically earlier dev/unparsable binary to pick a valid release.
	cacheDev, _ := newCacheWithNewerStub(t, "v0.4.32")
	devStub := "#!/bin/sh\ncase $1 in version) echo 'neoswitch dev' ;; is-newer) exit 1 ;; *) echo 'dev bin ran' ;; esac\n"
	if err := os.WriteFile(filepath.Join(cacheDev, "neoswitch", "neoswitch-0000000000"), []byte(devStub), 0o755); err != nil {
		t.Fatal(err)
	}
	stdoutDev, _, err := runOld(cacheDev, "status")
	if err != nil || !strings.Contains(stdoutDev, "newer ran: status") {
		t.Fatalf("latest_cached should prefer valid release over dev stub: stdout=%q err=%v", stdoutDev, err)
	}
}
