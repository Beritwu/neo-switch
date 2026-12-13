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

// launcher copies plugin/neoswitch.sh and the session start hook into a plugin tree of its own, on a PATH with a curl that always fails, as for a user offline right after an update, and with a Go whose builds fail when brokenGo is set (no Go otherwise). It returns a function that runs a script of the plugin folder with a cache folder of the test's choosing.
func launcher(t *testing.T, brokenGo bool) func(cache string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the plugin's launcher is a POSIX shell script")
	}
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
	// The PATH holds only the tools the scripts use, so a Go installed on the machine, such as /usr/bin/go on CI runners, is not found.
	fakeBin := t.TempDir()
	for _, tool := range []string{"sh", "cat", "sed", "tr", "cksum", "cut", "find", "uname", "mktemp", "rm", "mkdir", "mv", "basename", "dirname", "awk", "chmod", "head", "tail", "date", "grep", "sha256sum", "shasum"} {
		if path, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(path, filepath.Join(fakeBin, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "curl"), []byte("#!/bin/sh\nexit 22\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if brokenGo {
		goStub := "#!/bin/sh\ncase $1 in version) echo 'go version go1.0 test' ;; *) echo 'go: go.mod requires a newer go' >&2; exit 1 ;; esac\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(goStub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state := t.TempDir()
	return func(cache string, args ...string) (string, string, error) {
		script := "neoswitch.sh"
		if len(args) > 0 && strings.HasSuffix(args[0], ".sh") {
			script, args = args[0], args[1:]
		}
		cmd := exec.Command(filepath.Join(root, "plugin", script), args...)
		// The hook reads a routed session's input from stdin; NeoSwitch's address in the env makes it routed.
		cmd.Stdin = strings.NewReader(`{"session_id":"s1","source":"startup"}`)
		cmd.Env = []string{"PATH=" + fakeBin, "HOME=" + t.TempDir(), "XDG_CACHE_HOME=" + cache, "NEOSWITCH_STATE_DIR=" + state, "ANTHROPIC_BASE_URL=https://127.0.0.1:1"}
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
	if runtime.GOOS == "windows" {
		t.Skip("the plugin's launcher is a POSIX shell script")
	}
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
		fakeBin := t.TempDir()
		for _, tool := range []string{"sh", "cat", "sed", "tr", "cksum", "cut", "find", "uname", "mktemp", "rm", "mkdir", "mv", "basename", "dirname", "awk", "chmod", "head", "tail", "date", "grep", "sha256sum", "shasum"} {
			if path, err := exec.LookPath(tool); err == nil {
				_ = os.Symlink(path, filepath.Join(fakeBin, tool))
			}
		}
		// Both go and curl fail loudly if invoked, proving attach delegated cleanly without rebuilding.
		_ = os.WriteFile(filepath.Join(fakeBin, "go"), []byte("#!/bin/sh\necho 'go-was-invoked' >&2; exit 1\n"), 0o755)
		_ = os.WriteFile(filepath.Join(fakeBin, "curl"), []byte("#!/bin/sh\necho 'curl-was-invoked' >&2; exit 22\n"), 0o755)
		state := t.TempDir()
		return root, func(cache string, args ...string) (string, string, error) {
			cmd := exec.Command(filepath.Join(root, "plugin", "neoswitch.sh"), args...)
			cmd.Env = []string{"PATH=" + fakeBin, "HOME=" + t.TempDir(), "XDG_CACHE_HOME=" + cache, "NEOSWITCH_STATE_DIR=" + state}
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
	outCksum, err := exec.Command("sh", "-c", "printf '%s' \"$1\" | cksum | cut -d' ' -f1", "_", root).Output()
	if err != nil {
		t.Fatal(err)
	}
	oldBin := filepath.Join(cache2, "neoswitch", "neoswitch-"+strings.TrimSpace(string(outCksum)))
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
	outWTCksum, err := exec.Command("sh", "-c", "printf '%s' \"$1\" | cksum | cut -d' ' -f1", "_", wtRoot).Output()
	if err != nil {
		t.Fatal(err)
	}
	wtBin := filepath.Join(cache2, "neoswitch", "neoswitch-"+strings.TrimSpace(string(outWTCksum)))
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
