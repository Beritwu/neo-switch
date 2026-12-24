package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// releaseOS and releaseArch are the names neoswitch.sh's download picks for the machine running the test.
func releaseOS() string {
	if runtime.GOOS == "windows" {
		return "windows"
	}
	return runtime.GOOS
}

func releaseArch() string {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return runtime.GOARCH
	}
	return runtime.GOARCH
}

// releaseRunner copies neoswitch.sh into a plugin tree and puts fake curl, cksum and sha256sum first on
// PATH. The fake download is a shell stand-in for the release binary: it records where it ran from, so a
// test can tell whether a rejected or half-installed temp file was ever executed.
type releaseRunner struct {
	t           *testing.T
	shell       string
	root        string
	cache       string
	asset       string
	payload     string
	marker      string
	curlLog     string
	readyDir    string
	gate        string
	waitForGate bool
	pathEnv     string
	checksum    string // line written to checksums.txt
	shaTool     string // what the fake sha256sum prints
	fail        bool
	extraEnv    []string
	state       string
	home        string
	tmp         string
}

func newReleaseRunner(t *testing.T, root, cache string) *releaseRunner {
	t.Helper()
	shell, tools := pathControlledShell(t)
	r := &releaseRunner{
		t:        t,
		shell:    shell,
		root:     root,
		cache:    cache,
		checksum: strings.Repeat("0", 64),
		shaTool:  strings.Repeat("0", 64),
		state:    t.TempDir(),
		home:     t.TempDir(),
		tmp:      t.TempDir(),
	}
	r.asset = "neoswitch_v9.9.9_" + releaseOS() + "_" + releaseArch() + pluginExe()
	dir := t.TempDir()
	r.payload = filepath.Join(dir, "payload")
	r.marker = filepath.Join(dir, "ran-from")
	r.curlLog = filepath.Join(dir, "curl.log")
	r.readyDir = filepath.Join(dir, "ready")
	if err := os.MkdirAll(r.readyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.gate = filepath.Join(dir, "gate")
	payload := "#!/bin/sh\ncase $1 in\nversion) echo 'neoswitch v9.9.9' ;;\nis-newer) exit 1 ;;\n*) printf '%s\\n' \"$0\" >> \"$NEOSWITCH_PAYLOAD_MARKER\"; echo \"downloaded NeoSwitch ran: $*\" ;;\nesac\n"
	if err := os.WriteFile(r.payload, []byte(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plugin"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "plugin", "neoswitch.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plugin", "neoswitch.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("9.9.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("cksum", "#!/bin/sh\nif command -v b2sum >/dev/null 2>&1; then b2sum | cut -d' ' -f1 | cut -c1-8\nelif command -v git >/dev/null 2>&1; then git hash-object --stdin | cut -c1-8\nelse awk '{ n += length($0) } END { printf \"%08d 1\\n\", n }'\nfi\n")
	write("sha256sum", "#!/bin/sh\nprintf '%s  %s\\n' \"$FAKE_SHA_TOOL\" \"$1\"\n")
	write("curl", `#!/bin/sh
out=
url=
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift 2 ;;
	--connect-timeout | --max-time) shift 2 ;;
	*) url=$1; shift ;;
	esac
done
printf '%s\n' "$url" >> "$CURL_LOG"
if [ -n "${CURL_FAIL:-}" ]; then exit 22; fi
case $url in
*/checksums.txt) printf '%s  %s\n' "$FAKE_SHA" "$FAKE_ASSET" > "$out" ;;
*"$FAKE_ASSET")
	if [ -n "${CURL_GATE:-}" ]; then
		: > "$CURL_READY_DIR/ready.$$"
		while [ ! -e "$CURL_GATE" ]; do :; done
	fi
	cat "$FAKE_PAYLOAD" > "$out"
	;;
*) exit 22 ;;
esac
`)
	if runtime.GOOS == "windows" {
		r.pathEnv = fakeBin + string(os.PathListSeparator) + tools
	} else {
		r.pathEnv = fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")
	}
	r.extraEnv = []string{
		"HOME=" + r.home,
		"XDG_CACHE_HOME=" + cache,
		"NEOSWITCH_STATE_DIR=" + r.state,
		"TMPDIR=" + r.tmp,
		"FAKE_PAYLOAD=" + r.payload,
		"FAKE_ASSET=" + r.asset,
		"NEOSWITCH_PAYLOAD_MARKER=" + r.marker,
		"CURL_LOG=" + r.curlLog,
		"CURL_READY_DIR=" + r.readyDir,
	}
	return r
}

func (r *releaseRunner) with() []string {
	env := append([]string{}, r.extraEnv...)
	env = append(env,
		"FAKE_SHA="+r.checksum,
		"FAKE_SHA_TOOL="+r.shaTool,
	)
	if r.waitForGate {
		env = append(env, "CURL_GATE="+r.gate)
	}
	if r.fail {
		env = append(env, "CURL_FAIL=1")
	}
	return env
}

func (r *releaseRunner) run(args ...string) (stdout, stderr string, err error) {
	r.t.Helper()
	cmd := pluginScriptCommand(r.shell, filepath.Join(r.root, "plugin", "neoswitch.sh"), args...)
	cmd.Env = shellEnv(r.pathEnv, r.with()...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func (r *releaseRunner) releasePath() string {
	return filepath.Join(r.cache, "neoswitch", "neoswitch-v9.9.9-"+releaseOS()+"_"+releaseArch()+pluginExe())
}

func (r *releaseRunner) ranFrom() (string, bool) {
	data, err := os.ReadFile(r.marker)
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return lines[len(lines)-1], true
}

// A release download is verified against checksums.txt before it is executable, installed by rename, and
// then run from the cache. Paths with Chinese characters, spaces, parentheses and a drive letter must work.
func TestWindowsPluginDownloadVerifiesInstallsAndRunsRelease(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "插件 (A) dir", "neo switch")
	cache := filepath.Join(base, "缓存 (B) dir", "cache")
	r := newReleaseRunner(t, root, cache)
	stdout, stderr, err := r.run("status")
	if err != nil {
		t.Fatalf("download failed: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(stdout, "downloaded NeoSwitch ran: status") {
		t.Fatalf("downloaded release did not run: stdout=%q stderr=%q", stdout, stderr)
	}
	if !strings.Contains(stderr, "downloading "+r.asset) || !strings.Contains(stderr, "verified "+r.asset) {
		t.Fatalf("download progress missing: %q", stderr)
	}
	release := r.releasePath()
	if info, err := os.Stat(release); err != nil || info.IsDir() {
		t.Fatalf("verified release was not installed at %s: %v", release, err)
	}
	from, ok := r.ranFrom()
	if !ok {
		t.Fatal("the release stand-in never ran, so the payload was not executed")
	}
	if filepath.Base(from) != filepath.Base(release) {
		t.Fatalf("payload ran from %q, not the installed cache file %q", from, release)
	}
	leftovers, _ := filepath.Glob(filepath.Join(cache, "neoswitch", ".download.*"))
	if len(leftovers) != 0 {
		t.Fatalf("download temp folders left behind: %v", leftovers)
	}
}

// A checksum mismatch rejects the download before it runs, leaves no release in the cache, and keeps the
// earlier cached NeoSwitch usable so /neoswitch:off and existing windows keep working.
func TestWindowsPluginRefusesBadChecksumAndKeepsEarlierRelease(t *testing.T) {
	root := t.TempDir()
	cache := t.TempDir()
	cachedNeoSwitch(t, cache)
	oldRelease := filepath.Join(cache, "neoswitch", "neoswitch-v0.4.0-any")
	r := newReleaseRunner(t, root, cache)
	r.checksum = strings.Repeat("f", 64)
	stdout, stderr, err := r.run("off", "/some/project")
	if err != nil {
		t.Fatalf("fallback after bad checksum failed: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(stdout, "earlier NeoSwitch ran: off /some/project") {
		t.Fatalf("earlier cached NeoSwitch did not run: stdout=%q stderr=%q", stdout, stderr)
	}
	if !strings.Contains(stderr, "refused the downloaded "+r.asset) || !strings.Contains(stderr, "does not match checksums.txt") {
		t.Fatalf("checksum refusal is not explained: %q", stderr)
	}
	if _, ok := r.ranFrom(); ok {
		t.Fatal("a payload that failed verification was executed")
	}
	if _, err := os.Stat(r.releasePath()); !os.IsNotExist(err) {
		t.Fatalf("rejected release exists in the cache: %v", err)
	}
	if _, err := os.Stat(oldRelease); err != nil {
		t.Fatalf("earlier cached release was removed: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(cache, "neoswitch", ".download.*"))
	if len(leftovers) != 0 {
		t.Fatalf("rejected download left temp folders: %v", leftovers)
	}

	// With the network checksum now matching, the next run recovers and installs the release.
	r.checksum = strings.Repeat("0", 64)
	stdout, stderr, err = r.run("status")
	if err != nil || !strings.Contains(stdout, "downloaded NeoSwitch ran: status") {
		t.Fatalf("recovery after checksum mismatch failed: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

// A cached release that lost its executable bit is replaced by the verified download, not left to fail every later run.
func TestPluginReplacesNonExecutableRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git Bash takes any .exe file for executable, so the cached release cannot lose that bit")
	}
	r := newReleaseRunner(t, t.TempDir(), t.TempDir())
	if err := os.MkdirAll(filepath.Dir(r.releasePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.releasePath(), []byte("truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := r.run("status")
	if err != nil || !strings.Contains(stdout, "downloaded NeoSwitch ran: status") {
		t.Fatalf("broken cached release was not replaced: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

// Offline with no cached NeoSwitch names the failed asset, where it came from, and how to recover.
func TestWindowsPluginOfflineWithoutCacheExplainsRecovery(t *testing.T) {
	r := newReleaseRunner(t, t.TempDir(), t.TempDir())
	r.fail = true
	stdout, stderr, err := r.run("status")
	if err == nil {
		t.Fatalf("expected failure, got stdout %q stderr %q", stdout, stderr)
	}
	for _, want := range []string{"could not download " + r.asset, "check the network", "install Go from https://go.dev/dl", "It tries again next time"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("recovery message missing %q: %q", want, stderr)
		}
	}
	if _, ok := r.ranFrom(); ok {
		t.Fatal("payload ran despite the failed download")
	}
}

// minimalToolPath makes a PATH holding only the named shell tools: on Windows each is a small wrapper
// around the real Git tool, elsewhere a symlink. Tools not named (sha256sum, shasum, certutil, curl, go)
// stay missing even when the machine has them, so the launcher's dependency messages can be tested.
func minimalToolPath(t *testing.T, shell, tools string, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	var dirs []string
	if runtime.GOOS == "windows" {
		dirs = strings.Split(tools, string(os.PathListSeparator))
	}
	for _, name := range names {
		var real string
		if runtime.GOOS == "windows" {
			for _, toolDir := range dirs {
				for _, candidate := range []string{name + ".exe", name} {
					path := filepath.Join(toolDir, candidate)
					if info, err := os.Stat(path); err == nil && !info.IsDir() {
						real = path
						break
					}
				}
				if real != "" {
					break
				}
			}
			if real == "" {
				t.Fatalf("Git Bash has no %s tool", name)
			}
			forward := strings.ReplaceAll(real, `\`, `/`)
			body := "#!/bin/sh\nexec \"" + forward + "\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("no %s tool: %v", name, err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A missing verifier (no sha256sum, shasum or certutil) or a missing curl must fail with a specific
// reason and recovery steps, never running an unverified download.
func TestWindowsPluginMissingToolsExplainRecovery(t *testing.T) {
	shell, tools := pathControlledShell(t)
	baseTools := []string{"find", "dirname", "sed", "tr", "cut", "mktemp", "rm", "mkdir", "mv", "basename", "head", "tail", "awk", "uname", "cat"}
	for _, tc := range []struct {
		name  string
		setup func(dir string) error
		want  []string
	}{
		{
			name: "no checksum verifier",
			want: []string{"cannot verify the prebuilt binary", "sha256sum, shasum nor certutil", "install Git for Windows", "https://go.dev/dl"},
		},
		{
			name: "no curl",
			setup: func(dir string) error {
				// A fake verifier lets the launcher reach its curl check; curl stays absent.
				return os.WriteFile(filepath.Join(dir, "sha256sum"), []byte("#!/bin/sh\necho '0000000000000000000000000000000000000000000000000000000000000000  '\"$1\"\n"), 0o755)
			},
			want: []string{"cannot download the prebuilt binary because curl is not installed", "install Git for Windows", "https://go.dev/dl"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReleaseRunner(t, t.TempDir(), t.TempDir())
			min := minimalToolPath(t, shell, tools, baseTools...)
			// Keep the root hash working on Git installs without cksum.
			if err := os.WriteFile(filepath.Join(min, "cksum"), []byte("#!/bin/sh\ncat >/dev/null\necho '12345 1'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				if err := tc.setup(min); err != nil {
					t.Fatal(err)
				}
			}
			r.pathEnv = min
			_, stderr, err := r.run("status")
			if err == nil {
				t.Fatalf("expected failure, stderr %q", stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Fatalf("message missing %q: %q", want, stderr)
				}
			}
			if _, ok := r.ranFrom(); ok {
				t.Fatal("payload ran without verifying tools")
			}
		})
	}
}

// Windows ARM64 has no release asset yet; the launcher must say so and point to x64 or a Go build instead
// of trying an asset name that does not exist. Fake uname makes the check runnable everywhere.
func TestWindowsPluginExplainsUnsupportedARM64(t *testing.T) {
	r := newReleaseRunner(t, t.TempDir(), t.TempDir())
	// Put the fake uname in a directory of its own ahead of the shell's tools.
	fakeUname := t.TempDir()
	body := "#!/bin/sh\ncase $1 in -s) echo MINGW64_NT-10.0 ;; -m) echo aarch64 ;; *) echo MINGW64_NT-10.0 ;; esac\n"
	if err := os.WriteFile(filepath.Join(fakeUname, "uname"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	r.pathEnv = fakeUname + string(os.PathListSeparator) + r.pathEnv
	_, stderr, err := r.run("status")
	if err == nil {
		t.Fatalf("expected failure, stderr %q", stderr)
	}
	for _, want := range []string{"Windows ARM64 is not supported yet; use x64 Windows", "https://go.dev/dl"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("ARM64 message missing %q: %q", want, stderr)
		}
	}
}

// Two first launches sharing a cache both wait on the same unverified temp download, then both finish
// cleanly: the cache ends with one verified release, no half-written file, and both runs execute it.
func TestWindowsPluginConcurrentFirstLaunch(t *testing.T) {
	r := newReleaseRunner(t, t.TempDir(), t.TempDir())
	r.waitForGate = true
	type result struct {
		stdout, stderr string
		err            error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			stdout, stderr, err := r.run("status")
			results <- result{stdout, stderr, err}
		}()
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, _ := os.ReadDir(r.readyDir)
		if len(entries) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(r.gate, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		res := <-results
		if res.err != nil {
			t.Fatalf("concurrent launch %d failed: %v\nstderr: %s", i, res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "downloaded NeoSwitch ran: status") {
			t.Fatalf("concurrent launch %d output: stdout=%q stderr=%q", i, res.stdout, res.stderr)
		}
	}
	if _, err := os.Stat(r.releasePath()); err != nil {
		t.Fatalf("release not installed: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(r.cache, "neoswitch", ".download.*"))
	if len(leftovers) != 0 {
		t.Fatalf("leftover download folders: %v", leftovers)
	}
}

// hookFixture copies the real hook scripts into a temp plugin tree and replaces neoswitch.sh with a
// recorder, so the tests observe exactly which CLI call each hook makes and what it passes on stdin.
type hookFixture struct {
	t          *testing.T
	shell      string
	root       string
	state      string
	project    string
	pathEnv    string
	argsLog    string
	stdinLog   string
	hookReply  string
	apdataBase string
}

func newHookFixture(t *testing.T) *hookFixture {
	t.Helper()
	shell, tools := pluginShell(t)
	base := t.TempDir()
	root := filepath.Join(base, "插件 (hooks) dir")
	project := filepath.Join(base, "项目 (proj) dir")
	if err := os.MkdirAll(filepath.Join(root, "plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.local.json"), []byte("{\n  \"env\": {\n    \"ANTHROPIC_BASE_URL\": \"https://127.0.0.1:18443\"\n  }\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"session-common.sh", "session-start.sh", "prompt-submit.sh", "session-end.sh", "stop.sh"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "plugin", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "plugin", name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logDir := filepath.Join(base, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &hookFixture{
		t:         t,
		shell:     shell,
		root:      root,
		project:   project,
		argsLog:   filepath.Join(logDir, "args"),
		stdinLog:  filepath.Join(logDir, "stdin"),
		hookReply: `{"systemMessage":"attached"}`,
	}
	// The state folder is the Windows %AppData%\neoswitch folder when Git Bash sees APPDATA, and a
	// test-controlled folder elsewhere; both must let the hooks register sessions named by their id.
	if runtime.GOOS == "windows" {
		f.apdataBase = filepath.Join(base, "漫游 AppData (用户)")
		f.state = filepath.Join(f.apdataBase, "neoswitch")
	} else {
		f.state = filepath.Join(base, "state dir (用户)")
	}
	if err := os.MkdirAll(f.state, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$NEOSWITCH_HOOK_ARGS\"\ncat >> \"$NEOSWITCH_HOOK_STDIN\"\nprintf '%s\\n' \"$NEOSWITCH_HOOK_REPLY\"\n"
	if err := os.WriteFile(filepath.Join(root, "plugin", "neoswitch.sh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		f.pathEnv = tools
	} else {
		f.pathEnv = os.Getenv("PATH")
	}
	return f
}

func (f *hookFixture) env(extra ...string) []string {
	env := []string{
		"HOME=" + f.t.TempDir(),
		"TMPDIR=" + f.t.TempDir(),
		"CLAUDE_PROJECT_DIR=" + f.project,
		"NEOSWITCH_HOOK_ARGS=" + f.argsLog,
		"NEOSWITCH_HOOK_STDIN=" + f.stdinLog,
		"NEOSWITCH_HOOK_REPLY=" + f.hookReply,
	}
	if runtime.GOOS == "windows" {
		env = append(env, "APPDATA="+f.apdataBase)
	} else {
		env = append(env, "NEOSWITCH_STATE_DIR="+f.state)
	}
	return append(env, extra...)
}

func (f *hookFixture) run(script string, stdin string, extraEnv ...string) (stdout, stderr string, err error) {
	f.t.Helper()
	cmd := pluginScriptCommand(f.shell, filepath.Join(f.root, "plugin", script))
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = shellEnv(f.pathEnv, f.env(extraEnv...)...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func (f *hookFixture) calls() []string {
	data, err := os.ReadFile(f.argsLog)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (f *hookFixture) sessionPID(id string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(f.state, "sessions", id))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

// SessionStart registers CLAUDE_PID (the Windows process id, not the MSYS shell pid) and attaches;
// UserPromptSubmit reattaches with the session's mode; Stop runs the sign-in check without unregistering
// the window; SessionEnd detaches it with the same process id.
func TestWindowsHooksTrackClaudePIDAcrossLifecycle(t *testing.T) {
	f := newHookFixture(t)
	start := `{"session_id":"sess-1","source":"startup"}`
	stdout, stderr, err := f.run("session-start.sh", start, "CLAUDE_PID=4242", "CLAUDE_CODE_SESSION_ID=sess-1")
	if err != nil {
		t.Fatalf("session-start: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(stdout, `"attached"`) {
		t.Fatalf("session-start message: %q", stdout)
	}
	if got, ok := f.sessionPID("sess-1"); !ok || got != "4242" {
		t.Fatalf("registered pid = %q (present=%v), want 4242", got, ok)
	}
	calls := f.calls()
	if len(calls) != 1 || calls[0] != "attach --pid 4242 --session sess-1" {
		t.Fatalf("session-start CLI calls: %q", calls)
	}

	// Stop runs for a reply containing the Google sign-in link, and must leave the session registered.
	stopInput := `{"session_id":"sess-1","transcript_path":"C:\\tmp\\t.jsonl","last_assistant_message":"open https://accounts.google.com/o/oauth2/auth"}`
	if _, stderr, err = f.run("stop.sh", stopInput, "CLAUDE_PID=4242"); err != nil {
		t.Fatalf("stop: %v\nstderr: %s", err, stderr)
	}
	calls = f.calls()
	if len(calls) != 2 || calls[1] != "--cached sign-in-check" {
		t.Fatalf("stop CLI calls: %q", calls)
	}
	if got, ok := f.sessionPID("sess-1"); !ok || got != "4242" {
		t.Fatalf("Stop unregistered the live window: pid=%q present=%v", got, ok)
	}
	// An ordinary finished reply does not start NeoSwitch at all.
	if _, _, err = f.run("stop.sh", `{"session_id":"sess-1","last_assistant_message":"done"}`); err != nil {
		t.Fatal(err)
	}
	if calls = f.calls(); len(calls) != 2 {
		t.Fatalf("Stop ran NeoSwitch for an ordinary reply: %q", calls)
	}

	prompt := `{"session_id":"sess-1","permission_mode":"acceptEdits","prompt":"hello"}`
	if _, stderr, err = f.run("prompt-submit.sh", prompt, "CLAUDE_PID=4242"); err != nil {
		t.Fatalf("prompt-submit: %v\nstderr: %s", err, stderr)
	}
	calls = f.calls()
	if len(calls) != 3 || calls[2] != "--cached attach --quiet --pid 4242 --session sess-1 --mode acceptEdits" {
		t.Fatalf("prompt-submit CLI calls: %q", calls)
	}
	if got, ok := f.sessionPID("sess-1"); !ok || got != "4242" {
		t.Fatalf("prompt-submit changed registered pid: %q present=%v", got, ok)
	}

	end := `{"session_id":"sess-1","reason":"exit"}`
	if _, stderr, err = f.run("session-end.sh", end, "CLAUDE_PID=4242"); err != nil {
		t.Fatalf("session-end: %v\nstderr: %s", err, stderr)
	}
	calls = f.calls()
	if len(calls) != 4 || calls[3] != "--cached detach --pid 4242" {
		t.Fatalf("session-end CLI calls: %q", calls)
	}
	stdin, err := os.ReadFile(f.stdinLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stdin), end) {
		t.Fatalf("session-end did not pass hook input to detach: %q", string(stdin))
	}
}

// Without CLAUDE_PID (an older Claude Code or a skill run), a hook pid from the MSYS shell is translated
// with /proc/<pid>/winpid to the native Windows pid the daemon can open.
func TestWindowsHooksMapMSYSHookPIDToWindowsPID(t *testing.T) {
	f := newHookFixture(t)
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command(f.shell, "-c", `win=$(tr -d ' \t\r\n' < /proc/$$/winpid); printf '%s\n' "$win"; sh "$1" "$$"; exit $?`, "_", filepath.Join(f.root, "plugin", "session-start.sh"))
	} else {
		cmd = exec.Command(f.shell, "-c", `printf '%s\n' "$$"; "$1" "$$"`, "_", filepath.Join(f.root, "plugin", "session-start.sh"))
	}
	cmd.Stdin = strings.NewReader(`{"session_id":"fallback-1","source":"startup"}`)
	cmd.Env = shellEnv(f.pathEnv, f.env()...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fallback hook run: %v", err)
	}
	lines := strings.SplitN(string(out), "\n", 2)
	expected := strings.TrimSpace(lines[0])
	got, ok := f.sessionPID("fallback-1")
	if !ok || got != expected || expected == "" {
		t.Fatalf("registered pid = %q (present=%v), want %q", got, ok, expected)
	}
	calls := f.calls()
	if len(calls) != 1 || calls[0] != "attach --pid "+expected+" --session fallback-1" {
		t.Fatalf("fallback CLI calls: %q", calls)
	}
}

// hooks.json must select bash explicitly on Windows (so Claude Code does not silently choose
// PowerShell), pass CLAUDE_PID where the hook needs the Claude Code process, and load the command mod.
func TestPluginHooksJSONUsesBashAndClaudePID(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Shell   string `json:"shell"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
		Modules []string `json:"modules"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Modules) == 0 || file.Modules[0] != "./mod/commands.ts" {
		t.Fatalf("modules = %v, want ./mod/commands.ts", file.Modules)
	}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop", "SessionEnd"} {
		groups, ok := file.Hooks[event]
		if !ok || len(groups) == 0 {
			t.Fatalf("hooks.json has no %s hook", event)
		}
		for _, group := range groups {
			for _, hook := range group.Hooks {
				if hook.Type != "command" || hook.Shell != "bash" {
					t.Fatalf("%s hook = %+v, want command with shell bash", event, hook)
				}
				if event != "Stop" && !strings.Contains(hook.Command, "${CLAUDE_PID:-$PPID}") {
					t.Fatalf("%s hook command does not pass CLAUDE_PID with $PPID fallback: %q", event, hook.Command)
				}
			}
		}
	}
}
