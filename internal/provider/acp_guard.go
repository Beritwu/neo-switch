package provider

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/yldm-ai/neo-switch/internal/daemon"
)

// Tool guard.
//
// agy is a full coding agent. Its model is told to leave its own tools alone, and NeoSwitch refuses every permission request agy sends, but many of agy's tools never ask: verified, invoke_subagent and swarm start agents that read files on this computer, and schedule starts background tasks. Tools must run only in Claude Code, under its permission rules, so agy runs in a folder of NeoSwitch's own (never the user's project, whose .agents rules, skills, MCP servers and hooks would load into agy) holding an agy PreToolUse hook that refuses every tool except search_web, the Google search NeoSwitch uses for Claude Code's WebSearch:
//   - agy runs the hook before each tool, its subagents' included; the hook exits 0 with {"decision":"deny"} for every tool except search_web, and a deny wins over an allow from the user's own hooks (since agy 1.5.25 workspace PreToolUse hooks fail open on execution errors/timeouts, so explicit deny plus checkGuard verification below both remain active).
//   - The hook is a copy of this executable named by its content, so a plugin update that deletes the old binary does not break a running daemon's hook, and it is called by a path relative to the hook folder, which needs no quoting on any system.
//   - The hook records each decision per session, and NeoSwitch counts them against the tool calls agy reports. A tool call without a decision means agy no longer runs the hook, for example after an update changed how it finds hooks; the Antigravity route then stops for good (see checkGuard).

const (
	// AgyHookCommand is the subcommand agy's hook runs.
	AgyHookCommand = "agy-hook"
	// agyAllowedTool is the only agy tool the guard lets run.
	agyAllowedTool = "search_web"
	// guardRecords is where the hook records its decisions, one file per session, relative to the workspace.
	guardRecords = ".neoswitch/tool-decisions"
	// guardMetaPath records the NeoSwitch release version and hook binary name currently installed in hooks.json, so an older CLI or draining daemon never downgrades a newer guard.
	guardMetaPath = ".neoswitch/guard.json"
	// guardRecordsFromHook is the same folder seen from the hook, which agy runs in the folder holding hooks.json.
	guardRecordsFromHook = "../" + guardRecords
	// guardRecordAge is how long a session's decisions are kept; sessions end long before.
	guardRecordAge = 24 * time.Hour
)

var (
	guardMu        sync.Mutex
	guardVersionMu sync.RWMutex
	guardVersion   = "dev"

	hookCommandUnix = regexp.MustCompile(`^\./bin/(neoswitch-hook-[0-9a-f]{16}) agy-hook pre-tool$`)
	hookCommandWin  = regexp.MustCompile(`^bin\\(neoswitch-hook-[0-9a-f]{16}\.exe) agy-hook pre-tool$`)
)

// SetVersion records the running NeoSwitch release version for tool-guard anti-downgrade checks.
// Unparsable versions such as "dev" never block installing this binary's own hook.
func SetVersion(v string) {
	guardVersionMu.Lock()
	guardVersion = strings.TrimSpace(v)
	guardVersionMu.Unlock()
}

func currentGuardVersion() string {
	guardVersionMu.RLock()
	v := guardVersion
	guardVersionMu.RUnlock()
	return v
}

type guardMeta struct {
	Version string `json:"version"`
	Hook    string `json:"hook"`
}

// installedHookBinary parses workspace/.agents/hooks.json strictly and returns the referenced hook binary filename if it matches NeoSwitch's exact PreToolUse guard shape.
func installedHookBinary(workspace string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(workspace, ".agents", "hooks.json"))
	if err != nil {
		return "", false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || len(top) != 1 {
		return "", false
	}
	rawGuard, ok := top["neoswitch-tool-guard"]
	if !ok {
		return "", false
	}
	var guardMap map[string]json.RawMessage
	if json.Unmarshal(rawGuard, &guardMap) != nil || len(guardMap) != 1 {
		return "", false
	}
	rawPre, ok := guardMap["PreToolUse"]
	if !ok {
		return "", false
	}
	var matchers []struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"hooks"`
	}
	if json.Unmarshal(rawPre, &matchers) != nil || len(matchers) != 1 || matchers[0].Matcher != "*" || len(matchers[0].Hooks) != 1 {
		return "", false
	}
	h := matchers[0].Hooks[0]
	if h.Type != "command" || h.Timeout <= 0 {
		return "", false
	}
	pat := hookCommandUnix
	if runtime.GOOS == "windows" {
		pat = hookCommandWin
	}
	m := pat.FindStringSubmatch(h.Command)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// validRegularFile checks via Lstat that path is a non-empty regular file (never a symlink) and, when needExec is set on Unix, is owner-executable and not group/world-writable.
func validRegularFile(path string, needExec bool) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	if needExec && runtime.GOOS != "windows" {
		perm := info.Mode().Perm()
		if perm&0o100 == 0 || perm&0o022 != 0 {
			return false
		}
	}
	return true
}

// validateInstalledGuard reports whether workspace already holds a complete, valid NeoSwitch tool guard (hooks.json, its referenced executable hook binary, and the slim agent definition).
func validateInstalledGuard(workspace string) (string, bool) {
	hookName, ok := installedHookBinary(workspace)
	if !ok {
		return "", false
	}
	if !validRegularFile(filepath.Join(workspace, ".agents", "bin", hookName), true) {
		return "", false
	}
	if !validRegularFile(filepath.Join(workspace, ".agents", "agents", defaultACPAgent+".md"), false) {
		return "", false
	}
	return hookName, true
}

func readGuardMeta(workspace string) (guardMeta, bool) {
	data, err := os.ReadFile(filepath.Join(workspace, guardMetaPath))
	if err != nil {
		return guardMeta{}, false
	}
	var meta guardMeta
	if json.Unmarshal(data, &meta) != nil || meta.Hook == "" {
		return guardMeta{}, false
	}
	return meta, true
}

// AntigravityWorkspace is the folder agy runs in, inside NeoSwitch's state folder.
func AntigravityWorkspace(stateDir string) string {
	return filepath.Join(stateDir, "agy-workspace")
}

var (
	selfOnce sync.Once
	selfPath string
	selfSum  string
	selfErr  error
)

// selfExecutable returns this executable and the hash of its content.
func selfExecutable() (string, string, error) {
	selfOnce.Do(func() {
		path, err := os.Executable()
		if err == nil {
			path, err = filepath.EvalSymlinks(path)
		}
		if err != nil {
			selfErr = err
			return
		}
		f, err := os.Open(path)
		if err != nil {
			selfErr = err
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			selfErr = err
			return
		}
		selfPath, selfSum = path, hex.EncodeToString(h.Sum(nil))[:16]
	})
	return selfPath, selfSum, selfErr
}

const (
	// defaultACPAgent is the slim custom agent NeoSwitch installs in its workspace.
	defaultACPAgent = "neoswitch"
	// slimAgentDefinition is .agents/agents/neoswitch.md. excludeDefaultComponents
	// drops agy's ~14k-token coding-agent prompt and built-in tools other than
	// search_web (used for Claude Code's WebSearch). inheritCustomizations stays
	// true so .agents/hooks.json (the PreToolUse guard) still fires on every tool
	// call. mainAgent is omitted so agy -p /usage and /credits remain unaffected.
	slimAgentDefinition = `---
name: neoswitch
description: Minimal model relay agent for NeoSwitch
excludeDefaultComponents: true
inheritCustomizations: true
tools:
  - search_web
---
`
)

// ensureToolGuard leaves an already-valid tool guard untouched (for read-only probes such as status/SignedIn/Usage/Credits and sign-in helpers) so older CLI windows never copy binaries, rewrite hooks.json, or prune a running daemon's hook. When the guard is missing or incomplete it falls through to installToolGuard.
func ensureToolGuard(workspace string) error {
	guardMu.Lock()
	defer guardMu.Unlock()
	if _, ok := validateInstalledGuard(workspace); ok {
		return nil
	}
	return installToolGuardLocked(workspace)
}

// installToolGuard prepares workspace: the hook binary, hooks.json, the slim custom agent definition, version metadata, and the decision records, dropping records older than a day and pruning stale hook binaries. If workspace already holds a valid guard installed by a strictly newer NeoSwitch release (verified against .neoswitch/guard.json), installToolGuard keeps it intact rather than downgrading a running newer daemon. Files are rewritten only when their content changes, atomically, so a running agy never reads half a file.
func installToolGuard(workspace string) error {
	guardMu.Lock()
	defer guardMu.Unlock()
	return installToolGuardLocked(workspace)
}

func installToolGuardLocked(workspace string) error {
	records := filepath.Join(workspace, guardRecords)
	if installedHook, ok := validateInstalledGuard(workspace); ok {
		if meta, hasMeta := readGuardMeta(workspace); hasMeta && meta.Hook == installedHook && daemon.NewerVersion(meta.Version, currentGuardVersion()) {
			pruneOlder(records, guardRecordAge, "")
			return nil
		}
	}
	exe, sum, err := selfExecutable()
	if err != nil {
		return fmt.Errorf("locate NeoSwitch: %w", err)
	}
	agents := filepath.Join(workspace, ".agents")
	for _, dir := range []string{filepath.Join(agents, "bin"), filepath.Join(agents, "agents"), records} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	name := "neoswitch-hook-" + sum
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	hook := filepath.Join(agents, "bin", name)
	if _, err := os.Stat(hook); err != nil {
		if err := copyFileAtomic(exe, hook, 0o700); err != nil {
			return fmt.Errorf("copy the tool guard: %w", err)
		}
	} else {
		// Refresh mtime so even older pre-fix binaries' mtime-based pruning treats the active daemon's hook as newest.
		now := time.Now()
		_ = os.Chtimes(hook, now, now)
	}
	command := "./bin/" + name
	if runtime.GOOS == "windows" {
		command = `bin\` + name
	}
	config, _ := json.MarshalIndent(map[string]any{"neoswitch-tool-guard": map[string]any{
		"PreToolUse": []any{map[string]any{
			"matcher": "*",
			"hooks":   []any{map[string]any{"type": "command", "command": command + " " + AgyHookCommand + " pre-tool", "timeout": 10}},
		}},
	}}, "", "  ")
	if err := writeIfChanged(filepath.Join(agents, "hooks.json"), append(config, '\n')); err != nil {
		return err
	}
	if err := writeIfChanged(filepath.Join(agents, "agents", defaultACPAgent+".md"), []byte(slimAgentDefinition)); err != nil {
		return err
	}
	metaBytes, _ := json.Marshal(guardMeta{Version: currentGuardVersion(), Hook: name})
	if err := writeIfChanged(filepath.Join(workspace, guardMetaPath), append(metaBytes, '\n')); err != nil {
		return err
	}
	pruneOlder(records, guardRecordAge, "")
	protected := []string{name}
	if activeHook, ok := installedHookBinary(workspace); ok && activeHook != name {
		protected = append(protected, activeHook)
	}
	// Keep the current hook binary, any hook binary currently referenced by hooks.json, any binary modified within 15 minutes (longer than handover's 10-minute drain), and at most 1 older extra within 30 days (covering the immediate predecessor during handover drains without accumulating copies).
	pruneHookBinariesProtected(filepath.Join(agents, "bin"), protected, 1, 15*time.Minute, 30*24*time.Hour)
	return nil
}

func copyFileAtomic(from, to string, mode os.FileMode) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(to), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), to)
}

func writeIfChanged(path string, data []byte) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// pruneOlder removes the files in dir not modified for age, except keep.
func pruneOlder(dir string, age time.Duration, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Name() == keep {
			continue
		}
		if info, err := entry.Info(); err == nil && !info.IsDir() && time.Since(info.ModTime()) > age {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// pruneHookBinaries keeps keep, every regular file modified within minAge (covering active handover drains), and at most maxExtra newest older files not older than maxAge, removing the rest.
func pruneHookBinaries(dir, keep string, maxExtra int, minAge, maxAge time.Duration) {
	pruneHookBinariesProtected(dir, []string{keep}, maxExtra, minAge, maxAge)
}

// pruneHookBinariesProtected keeps every filename in protected (regardless of age), every regular file modified within minAge (covering active handover drains), and at most maxExtra newest older files not older than maxAge, removing the rest.
func pruneHookBinariesProtected(dir string, protected []string, maxExtra int, minAge, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type candidate struct {
		name    string
		modTime time.Time
	}
	var older []candidate
	now := time.Now()
	for _, entry := range entries {
		if slices.Contains(protected, entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.IsDir() {
			continue
		}
		age := now.Sub(info.ModTime())
		if age > maxAge {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			continue
		}
		if age <= minAge {
			continue
		}
		older = append(older, candidate{name: entry.Name(), modTime: info.ModTime()})
	}
	slices.SortFunc(older, func(a, b candidate) int {
		if b.modTime.After(a.modTime) {
			return 1
		}
		if a.modTime.After(b.modTime) {
			return -1
		}
		return strings.Compare(b.name, a.name)
	})
	for i := max(0, maxExtra); i < len(older); i++ {
		_ = os.Remove(filepath.Join(dir, older[i].name))
	}
}

// guardSessionID is the shape of agy's conversation IDs; the hook writes nothing for anything else, so a payload cannot point it outside the records folder.
var guardSessionID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// RunAgyHook is the agy hook (agy-hook pre-tool): it reads agy's PreToolUse payload from stdin and answers allow for search_web and deny for every other tool, or for anything it cannot read. It records the decision for the session first.
func RunAgyHook(args []string, stdin io.Reader, stdout io.Writer) error {
	decision := map[string]string{"decision": "deny", "reason": "NeoSwitch runs tools only in Claude Code, so Antigravity's own tools are switched off. Answer without them."}
	defer func() { _ = json.NewEncoder(stdout).Encode(decision) }()
	if len(args) != 1 || args[0] != "pre-tool" {
		return nil
	}
	var payload struct {
		ConversationID string `json:"conversationId"`
		ToolCall       struct {
			Name string `json:"name"`
		} `json:"toolCall"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 16<<20)).Decode(&payload); err != nil {
		return nil
	}
	allow := payload.ToolCall.Name == agyAllowedTool
	if guardSessionID.MatchString(payload.ConversationID) {
		verdict := "deny"
		if allow {
			verdict = "allow"
		}
		if f, err := os.OpenFile(filepath.Join(guardRecordsFromHook, payload.ConversationID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(f, "%s %s\n", verdict, strings.ReplaceAll(payload.ToolCall.Name, "\n", ""))
			f.Close()
		}
	}
	if allow {
		decision = map[string]string{"decision": "allow"}
	}
	return nil
}

// agyRejectedUnknownTool matches the one-shot dispatcher rejection observed on agy 1.5.17.
// A failed status alone is not sufficient: a tool can fail after executing.
func agyRejectedUnknownTool(call *acp.SessionUpdateToolCall) bool {
	if call.Status != acp.ToolCallStatusFailed || call.Kind != acp.ToolKindOther ||
		call.Name == nil || *call.Name == "" || call.ToolCallId == "" ||
		len(call.Locations) != 0 || len(call.Content) != 1 {
		return false
	}
	name := *call.Name
	if call.Title != "Run "+name {
		return false
	}
	want := fmt.Sprintf("unknown tool: %q \u2014 check spelling", name)
	var raw string
	if json.Unmarshal(call.RawOutput, &raw) != nil || raw != want {
		return false
	}
	content := call.Content[0].Content
	return content != nil && content.Content.Text != nil && content.Content.Text.Text == want
}

// errUnguarded is why the Antigravity route stopped: agy ran a tool without asking the guard.
var errUnguarded = errors.New("Antigravity ran one of its own tools without NeoSwitch's tool guard")

// guardDecisions counts the decisions the hook recorded for a session.
func guardDecisions(workspace, session string) int {
	if !guardSessionID.MatchString(session) {
		return 0
	}
	f, err := os.Open(filepath.Join(workspace, guardRecords, session))
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		n++
	}
	return n
}

// forgetDecisions removes a closed session's records.
func forgetDecisions(workspace, session string) {
	if guardSessionID.MatchString(session) {
		_ = os.Remove(filepath.Join(workspace, guardRecords, session))
	}
}
