package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// hookDecision runs the installed hook the way agy does: its command through the shell, in the folder holding hooks.json.
func hookDecision(t *testing.T, workspace, payload string) string {
	t.Helper()
	var config map[string]struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
	}
	data, err := os.ReadFile(filepath.Join(workspace, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	guard := config["neoswitch-tool-guard"].PreToolUse
	if len(guard) != 1 || guard[0].Matcher != "*" || len(guard[0].Hooks) != 1 {
		t.Fatalf("hooks.json: %s", data)
	}
	cmd := exec.Command("sh", "-c", guard[0].Hooks[0].Command)
	cmd.Dir = filepath.Join(workspace, ".agents")
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hook: %v", err)
	}
	var decision struct {
		Decision string `json:"decision"`
	}
	if err := json.Unmarshal(out, &decision); err != nil {
		t.Fatalf("hook printed %q", out)
	}
	return decision.Decision
}

func TestToolGuardAllowsOnlyGoogleSearch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("agy runs hooks through cmd on Windows")
	}
	// A folder with a space, as the macOS state folder has one.
	workspace := filepath.Join(t.TempDir(), "Application Support", "agy-workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := installToolGuard(workspace); err != nil {
		t.Fatal(err)
	}
	const session = "99eb8057-ce41-4d56-8205-5b409dafea52"
	for payload, want := range map[string]string{
		`{"conversationId":"` + session + `","toolCall":{"id":"t1","name":"search_web","args":{"query":"go"}}}`:                "allow",
		`{"conversationId":"` + session + `","toolCall":{"id":"t2","name":"invoke_subagent","args":{"Prompt":"read ~/.ssh"}}}`: "deny",
		`{"conversationId":"` + session + `","toolCall":{"id":"t3","name":"read_file","args":{"name":"search_web"}}}`:          "deny",
		`{"conversationId":"` + session + `","toolCall":{"id":"t4","name":"mcp_search_web","args":{}}}`:                        "deny",
		`not json`: "deny",
		``:         "deny",
	} {
		if got := hookDecision(t, workspace, payload); got != want {
			t.Errorf("%s: %s, want %s", payload, got, want)
		}
	}
	// Every decision for the session was recorded; payloads without a session record nothing.
	if n := guardDecisions(workspace, session); n != 4 {
		t.Fatalf("recorded %d decisions, want 4", n)
	}
	// A conversation ID cannot point the hook outside its records.
	_ = hookDecision(t, workspace, `{"conversationId":"../../escape","toolCall":{"name":"read_file"}}`)
	if _, err := os.Stat(filepath.Join(workspace, "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the hook wrote outside its records")
	}
	forgetDecisions(workspace, session)
	if n := guardDecisions(workspace, session); n != 0 {
		t.Fatal("a closed session's records must go")
	}
}

func TestInstallToolGuardKeepsWhatIsCurrent(t *testing.T) {
	workspace := t.TempDir()
	if err := installToolGuard(workspace); err != nil {
		t.Fatal(err)
	}
	_, sum, _ := selfExecutable()
	bin := filepath.Join(workspace, ".agents", "bin")
	if _, err := os.Stat(filepath.Join(bin, "neoswitch-hook-"+sum)); err != nil && runtime.GOOS != "windows" {
		t.Fatalf("hook binary: %v", err)
	}
	hooks := filepath.Join(workspace, ".agents", "hooks.json")
	before, _ := os.Stat(hooks)
	agentFile := filepath.Join(workspace, ".agents", "agents", defaultACPAgent+".md")
	agentBefore, err := os.Stat(agentFile)
	if err != nil {
		t.Fatalf("slim agent file: %v", err)
	}
	// An old hook binary of another version, and an old session's records.
	old := time.Now().Add(-31 * 24 * time.Hour)
	stale := filepath.Join(bin, "neoswitch-hook-0000000000000000")
	record := filepath.Join(workspace, guardRecords, "old-session")
	for _, path := range []string{stale, record} {
		_ = os.WriteFile(path, []byte("x"), 0o600)
		_ = os.Chtimes(path, old, old)
	}
	// The hook of a daemon that handed over a week ago may still be finishing a reply.
	recent := filepath.Join(bin, "neoswitch-hook-1111111111111111")
	weekOld := time.Now().Add(-8 * 24 * time.Hour)
	_ = os.WriteFile(recent, []byte("x"), 0o700)
	_ = os.Chtimes(recent, weekOld, weekOld)
	time.Sleep(10 * time.Millisecond)
	if err := installToolGuard(workspace); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(hooks); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("an unchanged hooks.json must not be rewritten under a running agy")
	}
	if agentAfter, _ := os.Stat(agentFile); !agentAfter.ModTime().Equal(agentBefore.ModTime()) {
		t.Fatal("an unchanged slim agent definition must not be rewritten under a running agy")
	}
	agentData, err := os.ReadFile(agentFile)
	if err != nil {
		t.Fatal(err)
	}
	agentText := string(agentData)
	for _, want := range []string{"name: neoswitch", "excludeDefaultComponents: true", "inheritCustomizations: true", "- search_web"} {
		if !strings.Contains(agentText, want) {
			t.Fatalf("slim agent definition lacks %q:\n%s", want, agentText)
		}
	}
	for _, forbid := range []string{"inheritCustomizations: false", "mainAgent:"} {
		if strings.Contains(agentText, forbid) {
			t.Fatalf("slim agent definition must not contain %q:\n%s", forbid, agentText)
		}
	}
	for _, path := range []string{stale, record} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was not pruned", path)
		}
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("a week-old hook binary was pruned: %v", err)
	}
	data, _ := os.ReadFile(hooks)
	if !bytes.Contains(data, []byte(`"./bin/neoswitch-hook-`+sum+` agy-hook pre-tool"`)) && runtime.GOOS != "windows" {
		t.Fatalf("the hook must be called by a relative path: %s", data)
	}
}

func TestACPStopsWhenAgyRunsAToolWithoutTheGuard(t *testing.T) {
	guarded := newFakeACP(t, "tool-guarded")
	if resp, err := guarded.Generate(context.Background(), textRequest("hi")); err != nil || generatedText(t, resp) != "done" {
		t.Fatalf("a guarded tool call must not stop the route: %v", err)
	}

	a := newFakeACP(t, "tool-unguarded")
	_, err := a.Generate(context.Background(), textRequest("hi"))
	var unavailable *translate.UnavailableError
	if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "tool guard") {
		t.Fatalf("unexpected error %v", err)
	}
	// Every later request is refused before it reaches agy, even one a new agy would answer.
	t.Setenv(fakeACPEnv, "ok")
	for _, req := range []translate.Request{textRequest("again"), searchRequest(translate.WebSearch{})} {
		if req.WebSearch != nil {
			_, err = a.SearchWeb(context.Background(), req, func(string) {})
		} else {
			_, err = a.Generate(context.Background(), req)
		}
		if !errors.As(err, &unavailable) {
			t.Fatalf("later request: %v", err)
		}
	}
	a.mu.Lock()
	mainConn := a.conn
	a.mu.Unlock()
	a.ephMu.Lock()
	ephConn := a.ephemeralConn
	a.ephMu.Unlock()
	if mainConn != nil || ephConn != nil {
		t.Fatal("the agy that ran a tool without the guard must stop both main and ephemeral connections")
	}
}

func TestACPRejectedUnknownToolDoesNotStopRoute(t *testing.T) {
	a := newFakeACP(t, "tool-rejected")
	for _, prompt := range []string{"try the tools", "unrelated request"} {
		resp, err := a.Generate(context.Background(), textRequest(prompt))
		if err != nil {
			t.Fatalf("%q: %v", prompt, err)
		}
		if got := generatedText(t, resp); got != "done" {
			t.Fatalf("%q: got %q, want done", prompt, got)
		}
	}
}

func TestACPRejectedToolDoesNotHideUnguardedExecution(t *testing.T) {
	for _, mode := range []string{"tool-rejected-and-unguarded", "tool-rejected-then-running", "tool-failed"} {
		t.Run(mode, func(t *testing.T) {
			a := newFakeACP(t, mode)
			for _, prompt := range []string{"try the tools", "unrelated request"} {
				if _, err := a.Generate(context.Background(), textRequest(prompt)); !errors.Is(err, unguardedError) {
					t.Fatalf("%q: got %v, want tool guard error", prompt, err)
				}
			}
		})
	}
}

// agy runs in NeoSwitch's own folder: a project's .agents rules, skills, MCP servers and hooks must not load into it.
func TestAntigravityRunsOutsideTheProject(t *testing.T) {
	state := t.TempDir()
	t.Setenv("NEOSWITCH_STATE_DIR", state)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Setenv("ANTIGRAVITY_CLI_PATH", os.Args[0])
	a, err := NewAntigravityACPFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a.cwd != AntigravityWorkspace(state) {
		t.Fatalf("agy runs in %s", a.cwd)
	}
	if a.agent != defaultACPAgent {
		t.Fatalf("default agent %q, want %q", a.agent, defaultACPAgent)
	}
	t.Setenv("ANTIGRAVITY_ACP_AGENT", "custom-agent")
	custom, err := NewAntigravityACPFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if custom.agent != "custom-agent" {
		t.Fatalf("override agent %q, want custom-agent", custom.agent)
	}
}

func TestPruneHookBinariesKeepsCurrentRecentAndNewestExtras(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	mk("neoswitch-hook-current", 48*time.Hour)
	mk("neoswitch-hook-recent", 5*time.Minute)
	mk("neoswitch-hook-old1", 1*time.Hour)
	mk("neoswitch-hook-old2", 2*time.Hour)
	mk("neoswitch-hook-old3", 3*time.Hour)
	mk("neoswitch-hook-old4", 4*time.Hour)
	mk("neoswitch-hook-expired", 31*24*time.Hour)

	pruneHookBinaries(dir, "neoswitch-hook-current", 2, 15*time.Minute, 30*24*time.Hour)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.Name()] = true
	}
	for _, want := range []string{"neoswitch-hook-current", "neoswitch-hook-recent", "neoswitch-hook-old1", "neoswitch-hook-old2"} {
		if !got[want] {
			t.Fatalf("expected %s to be kept; remaining=%v", want, got)
		}
	}
	for _, gone := range []string{"neoswitch-hook-old3", "neoswitch-hook-old4", "neoswitch-hook-expired"} {
		if got[gone] {
			t.Fatalf("expected %s to be pruned; remaining=%v", gone, got)
		}
	}
}

func TestPruneHookBinariesProtectedKeepsActivePastMaxAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	mk("neoswitch-hook-current", 1*time.Hour)
	mk("neoswitch-hook-active-old", 45*24*time.Hour)
	mk("neoswitch-hook-extra1", 2*time.Hour)
	mk("neoswitch-hook-extra2", 3*time.Hour)

	pruneHookBinariesProtected(dir, []string{"neoswitch-hook-current", "neoswitch-hook-active-old"}, 1, 15*time.Minute, 30*24*time.Hour)

	for _, want := range []string{"neoswitch-hook-current", "neoswitch-hook-active-old", "neoswitch-hook-extra1"} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Fatalf("expected %s to survive pruning: %v", want, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "neoswitch-hook-extra2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected neoswitch-hook-extra2 to be pruned, err=%v", err)
	}
}

func TestInstallAndEnsureToolGuardAntiDowngradeAndHeal(t *testing.T) {
	prevVer := currentGuardVersion()
	defer SetVersion(prevVer)

	writeGuard := func(workspace, hookName, ver string, withAgent bool) {
		binDir := filepath.Join(workspace, ".agents", "bin")
		agentDir := filepath.Join(workspace, ".agents", "agents")
		recDir := filepath.Join(workspace, guardRecords)
		for _, d := range []string{binDir, agentDir, recDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(binDir, hookName), []byte("hook-bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := "./bin/" + hookName
		if runtime.GOOS == "windows" {
			cmd = `bin\` + hookName
		}
		cfg := fmt.Sprintf(`{"neoswitch-tool-guard":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":%q,"timeout":15}]}]}}`, cmd+" "+AgyHookCommand+" pre-tool")
		if err := os.WriteFile(filepath.Join(workspace, ".agents", "hooks.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if withAgent {
			if err := os.WriteFile(filepath.Join(agentDir, defaultACPAgent+".md"), []byte(slimAgentDefinition), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if ver != "" {
			meta := fmt.Sprintf(`{"version":%q,"hook":%q}`, ver, hookName)
			if err := os.WriteFile(filepath.Join(workspace, guardMetaPath), []byte(meta), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	newerHook := "neoswitch-hook-0123456789abcdef" + ext

	t.Run("older release preserves strictly newer valid guard", func(t *testing.T) {
		ws := t.TempDir()
		writeGuard(ws, newerHook, "v0.4.34", true)
		SetVersion("v0.4.33+source.old")
		if err := installToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		got, ok := installedHookBinary(ws)
		if !ok || got != newerHook {
			t.Fatalf("hooks.json downgraded: got=%q ok=%v want %q", got, ok, newerHook)
		}
		entries, err := os.ReadDir(filepath.Join(ws, ".agents", "bin"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("older release should not copy extra binary: entries=%d err=%v", len(entries), err)
		}
	})

	t.Run("missing neoswitch.md is not skipped even if guard.json is newer", func(t *testing.T) {
		ws := t.TempDir()
		writeGuard(ws, newerHook, "v0.4.34", false)
		SetVersion("v0.4.33")
		if err := installToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		if !validRegularFile(filepath.Join(ws, ".agents", "agents", defaultACPAgent+".md"), false) {
			t.Fatal("expected missing neoswitch.md to be restored")
		}
	})

	t.Run("legacy hooks.json mismatch heals back to current release", func(t *testing.T) {
		ws := t.TempDir()
		legacyHook := "neoswitch-hook-fedcba9876543210" + ext
		writeGuard(ws, legacyHook, "v0.4.34", true)
		// Simulate legacy v0.4.28 overwriting hooks.json without touching guard.json (which still names newerHook).
		meta := fmt.Sprintf(`{"version":"v0.4.34","hook":%q}`, newerHook)
		if err := os.WriteFile(filepath.Join(ws, guardMetaPath), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}
		SetVersion("v0.4.33")
		if err := installToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		got, ok := installedHookBinary(ws)
		if !ok || got == legacyHook {
			t.Fatalf("expected mismatched legacy hooks.json to be healed, still got %q", got)
		}
	})

	t.Run("symlink or group-writable hook binary fails validation and is overwritten", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("posix permissions/symlinks")
		}
		ws := t.TempDir()
		writeGuard(ws, newerHook, "v0.4.34", true)
		if err := os.Chmod(filepath.Join(ws, ".agents", "bin", newerHook), 0o775); err != nil {
			t.Fatal(err)
		}
		SetVersion("v0.4.33")
		if err := installToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		got, ok := installedHookBinary(ws)
		if !ok || got == newerHook {
			t.Fatalf("expected group-writable hook to be replaced, still got %q", got)
		}
		ws2 := t.TempDir()
		writeGuard(ws2, newerHook, "v0.4.34", true)
		linkTarget := filepath.Join(ws2, "target")
		_ = os.WriteFile(linkTarget, []byte("x"), 0o700)
		_ = os.Remove(filepath.Join(ws2, ".agents", "bin", newerHook))
		if err := os.Symlink(linkTarget, filepath.Join(ws2, ".agents", "bin", newerHook)); err != nil {
			t.Fatal(err)
		}
		if err := installToolGuard(ws2); err != nil {
			t.Fatal(err)
		}
		got2, ok := installedHookBinary(ws2)
		if !ok || got2 == newerHook {
			t.Fatalf("expected symlink hook to be replaced, still got %q", got2)
		}
	})

	t.Run("dev build is not blocked by newer guard.json", func(t *testing.T) {
		ws := t.TempDir()
		writeGuard(ws, newerHook, "v9.9.9", true)
		SetVersion("dev")
		if err := installToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		got, ok := installedHookBinary(ws)
		if !ok || got == newerHook {
			t.Fatalf("expected dev build to install its own hook, got %q", got)
		}
	})

	t.Run("ensureToolGuard leaves valid guard untouched and installs when empty", func(t *testing.T) {
		ws := t.TempDir()
		writeGuard(ws, newerHook, "v0.4.30", true)
		SetVersion("v0.4.33")
		if err := ensureToolGuard(ws); err != nil {
			t.Fatal(err)
		}
		got, ok := installedHookBinary(ws)
		if !ok || got != newerHook {
			t.Fatalf("ensureToolGuard should preserve valid guard: got=%q want %q", got, newerHook)
		}
		empty := t.TempDir()
		if err := ensureToolGuard(empty); err != nil {
			t.Fatal(err)
		}
		if _, ok := validateInstalledGuard(empty); !ok {
			t.Fatal("ensureToolGuard did not install guard in empty workspace")
		}
	})
}
