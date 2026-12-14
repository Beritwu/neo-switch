package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

func TestACPSafeguardModelSelection(t *testing.T) {
	a := &AntigravityACP{model: DefaultModel, background: DefaultBackgroundModel}
	if got := a.safeguardModel(nil); got != DefaultBackgroundModel {
		t.Fatalf("default safeguardModel = %q, want %q", got, DefaultBackgroundModel)
	}
	c := &acpConn{}
	c.resolveBackground([]string{DefaultModel, "gemini-4-carbon"}, DefaultModel, a.backgroundCandidates())
	if got := a.safeguardModel(c); got != "gemini-4-carbon" {
		t.Fatalf("resolved safeguardModel = %q, want gemini-4-carbon", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-4-hydrogen-lite")
	if got := a.safeguardModel(c); got != "gemini-4-hydrogen-lite" {
		t.Fatalf("custom safeguardModel = %q", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "main")
	if got := a.safeguardModel(c); got != DefaultModel {
		t.Fatalf("main safeguardModel = %q", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "")
	missingConn := &acpConn{}
	missingConn.resolveBackground([]string{DefaultModel}, DefaultModel, a.backgroundCandidates())
	if got := a.safeguardModel(missingConn); got != DefaultModel {
		t.Fatalf("fallback safeguardModel = %q, want %q", got, DefaultModel)
	}
}

func TestExplicitMissingSafeguardModelDoesNotDisableBackgroundModel(t *testing.T) {
	t.Setenv("FAKE_ACP_MODELS", DefaultModel+",gemini-4-hydrogen")
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-nonexistent")
	a := newFakeACP(t, "model")
	a.background = DefaultBackgroundModel
	// Safeguard falls back to resolved gemini-4-hydrogen without clobbering background routing.
	raw, err := a.JudgeSafeguard(context.Background(), "Policy", "Prompt")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	if !strings.Contains(raw, "gemini-4-hydrogen") {
		t.Fatalf("safeguard raw = %q, want fallback to gemini-4-hydrogen", raw)
	}
	// Subsequent safeguard call after clearing NEOSWITCH_SAFEGUARD_MODEL still resolves to gemini-4-hydrogen on the same ephemeral connection.
	unsetEnv(t, "NEOSWITCH_SAFEGUARD_MODEL")
	raw2, err := a.JudgeSafeguard(context.Background(), "Policy", "Prompt 2")
	if err != nil {
		t.Fatalf("second JudgeSafeguard: %v", err)
	}
	if !strings.Contains(raw2, "gemini-4-hydrogen") {
		t.Fatalf("second safeguard raw = %q, want gemini-4-hydrogen", raw2)
	}
	// Subsequent background request on the main connection still resolves to gemini-4-hydrogen.
	suggestion := originRequest("suggest", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true)
	if got := askModel(t, a, suggestion); got.model != "gemini-4-hydrogen" {
		t.Fatalf("background request answered by %s, want gemini-4-hydrogen", got.model)
	}
}

func TestACPJudgeSafeguardEphemeralAndBypassesEnvelope(t *testing.T) {
	a := newFakeACP(t, "text")
	raw, err := a.JudgeSafeguard(context.Background(), "System policy", "Classify /plan safely")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	if strings.TrimSpace(raw) == "" {
		t.Fatal("empty JudgeSafeguard output")
	}
	a.mu.Lock()
	mainConn := a.conn
	a.mu.Unlock()
	if mainConn != nil {
		t.Fatal("main stateful connection was started by JudgeSafeguard")
	}
	a.ephMu.Lock()
	ephConn := a.ephemeralConn
	a.ephMu.Unlock()
	if ephConn == nil {
		t.Fatal("ephemeral connection was not started by JudgeSafeguard")
	}
	ephConn.mu.Lock()
	idle := len(ephConn.idle)
	ephConn.mu.Unlock()
	if idle != 0 {
		t.Fatalf("idle sessions after JudgeSafeguard = %d, want 0", idle)
	}
	a.unguarded.Store(true)
	if _, err := a.JudgeSafeguard(context.Background(), "System", "Prompt"); err != unguardedError {
		t.Fatalf("unguarded JudgeSafeguard err = %v, want unguardedError", err)
	}
}

func TestACPJudgeSafeguardUsesSystemPromptAppendWhenAdvertised(t *testing.T) {
	a := newFakeACP(t, "system-prompt-append")
	raw, err := a.JudgeSafeguard(context.Background(), "Policy rules", "Untrusted user command")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	var env struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", raw, err)
	}
	var seen struct {
		Append string `json:"append"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(env.Text), &seen); err != nil {
		t.Fatalf("unmarshal payload %q: %v", env.Text, err)
	}
	if seen.Append != "Policy rules" {
		t.Fatalf("append = %q, want %q", seen.Append, "Policy rules")
	}
	if seen.Prompt != "Untrusted user command" {
		t.Fatalf("prompt = %q, want %q", seen.Prompt, "Untrusted user command")
	}
}

func TestACPEphemeralConnectionIsolationAndSessionRecycle(t *testing.T) {
	oldMax := ephemeralMaxSessions
	ephemeralMaxSessions = 2
	t.Cleanup(func() { ephemeralMaxSessions = oldMax })

	a := newFakeACP(t, "history")
	// Establish a live main-thread session first.
	req1 := originRequest("hello", translate.Origin{Session: "s1", Class: "main", Kind: "main"}, false)
	resp1, err := a.Generate(context.Background(), req1)
	if err != nil {
		t.Fatal(err)
	}
	mainSID := strings.Fields(generatedText(t, resp1))[0]
	a.mu.Lock()
	mainConnBefore := a.conn
	a.mu.Unlock()

	// Two JudgeSafeguard calls share the first ephemeral connection.
	if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p1"); err != nil {
		t.Fatal(err)
	}
	a.ephMu.Lock()
	eph1 := a.ephemeralConn
	a.ephMu.Unlock()
	if eph1 == nil || eph1 == mainConnBefore {
		t.Fatalf("expected dedicated ephemeralConn distinct from mainConn")
	}
	if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p2"); err != nil {
		t.Fatal(err)
	}
	a.ephMu.Lock()
	eph2 := a.ephemeralConn
	a.ephMu.Unlock()
	if eph2 != eph1 {
		t.Fatal("second safeguard call before max sessions should reuse ephemeralConn")
	}

	// Wait briefly for async closeSessions+release to finish on eph1, then trigger recycle on call #3.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		eph1.mu.Lock()
		act := eph1.active
		eph1.mu.Unlock()
		if act == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p3"); err != nil {
		t.Fatal(err)
	}
	a.ephMu.Lock()
	eph3 := a.ephemeralConn
	a.ephMu.Unlock()
	if eph3 == nil || eph3 == eph1 {
		t.Fatal("third safeguard call after ephemeralMaxSessions=2 must rotate to a new ephemeralConn")
	}
	if eph1.cmd.ProcessState == nil {
		t.Fatal("retired idle ephemeralConn process should have exited")
	}

	// Main connection and its idle session must remain completely untouched.
	req2 := continueWith(req1, generatedText(t, resp1), "follow up")
	req2.Origin = req1.Origin
	resp2, err := a.Generate(context.Background(), req2)
	if err != nil {
		t.Fatal(err)
	}
	fields2 := strings.Fields(generatedText(t, resp2))
	if len(fields2) < 2 || fields2[0] != mainSID || fields2[1] != "2" {
		t.Fatalf("main turn2 = %v, want reused session %s at prompt 2", fields2, mainSID)
	}
	a.mu.Lock()
	mainConnAfter := a.conn
	a.mu.Unlock()
	if mainConnAfter != mainConnBefore {
		t.Fatal("ephemeralConn recycle disturbed mainConn")
	}
}

func TestACPEphemeralIdleTimeoutAndABARace(t *testing.T) {
	oldIdle := ephemeralIdleTimeout
	ephemeralIdleTimeout = 40 * time.Millisecond
	t.Cleanup(func() { ephemeralIdleTimeout = oldIdle })

	a := newFakeACP(t, "ok")
	if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p1"); err != nil {
		t.Fatal(err)
	}
	a.ephMu.Lock()
	first := a.ephemeralConn
	a.ephMu.Unlock()
	if first == nil {
		t.Fatal("expected ephemeralConn")
	}

	// Wait for idle timeout to close ephemeralConn automatically.
	select {
	case <-first.conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("auto-closed ephemeralConn process did not exit within timeout")
	}
	a.ephMu.Lock()
	if a.ephemeralConn != nil {
		a.ephMu.Unlock()
		t.Fatal("ephemeralConn did not auto-close after ephemeralIdleTimeout")
	}
	a.ephMu.Unlock()
	// Synchronize with closeOnce so cmd.Wait() has completed before reading ProcessState.
	_ = first.close()
	if first.cmd.ProcessState == nil {
		t.Fatal("auto-closed ephemeralConn process has not exited")
	}

	// Hammer concurrent acquire/release across the idle window to verify idleGen prevents ABA premature close under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 3; j++ {
				if _, err := a.JudgeSafeguard(context.Background(), "Policy", "race"); err != nil {
					t.Errorf("JudgeSafeguard race: %v", err)
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
}

func TestACPMainConnectionIdleExpiredAndHardCapRecycle(t *testing.T) {
	oldIdleMin, oldHard := mainIdleRecycleMinSessions, mainHardMaxSessions
	mainIdleRecycleMinSessions = 2
	mainHardMaxSessions = 4
	t.Cleanup(func() {
		mainIdleRecycleMinSessions = oldIdleMin
		mainHardMaxSessions = oldHard
	})

	a := newFakeACP(t, "ok")
	// Create 2 sessions on mainConn; live idle session must prevent opportunistic recycle.
	for i := 0; i < 2; i++ {
		req := originRequest("hello", translate.Origin{Session: "s" + string(rune('1'+i)), Class: "main", Kind: "main"}, false)
		if _, err := a.Generate(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	a.mu.Lock()
	c1 := a.conn
	a.mu.Unlock()
	cCheck, err := a.connection(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cCheck.release()
	if cCheck != c1 {
		t.Fatal("mainConn with live idle sessions must not opportunistically recycle before hard cap")
	}

	// Age all idle sessions past TTL without calling expireLocked: connection() must detect allIdleExpiredLocked and recycle.
	c1.mu.Lock()
	for _, s := range c1.idle {
		s.idleSince = time.Now().Add(-acpMainIdleTimeout - time.Minute)
	}
	c1.mu.Unlock()
	c2, err := a.connection(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c2.release()
	if c2 == c1 {
		t.Fatal("mainConn with all idle sessions expired and sessionsCreated>=min must recycle")
	}
	if c1.cmd.ProcessState == nil {
		t.Fatal("recycled idle mainConn process should have exited")
	}

	// Hard cap: recycle even when an idle session is live.
	c2.sessionsCreated.Store(mainHardMaxSessions)
	c3, err := a.connection(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c3.release()
	if c3 == c2 {
		t.Fatal("mainConn at mainHardMaxSessions must recycle")
	}
}

func TestACPWarnMissingSafeguardModelDedupAcrossRecyclesAndResetOnSignIn(t *testing.T) {
	oldMax := ephemeralMaxSessions
	ephemeralMaxSessions = 1
	t.Cleanup(func() { ephemeralMaxSessions = oldMax })
	t.Setenv("FAKE_ACP_MODELS", DefaultModel+",gemini-4-hydrogen")
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-nonexistent")

	var buf bytes.Buffer
	oldLogger := acpLogger
	acpLogger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	t.Cleanup(func() { acpLogger = oldLogger })

	signInTime := time.Now().Add(-time.Minute)
	a := newFakeACP(t, "model")
	a.background = DefaultBackgroundModel
	a.SignedInAt = func() time.Time { return signInTime }

	for i := 0; i < 2; i++ {
		if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p"); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(buf.String(), "NEOSWITCH_SAFEGUARD_MODEL"); got != 1 {
		t.Fatalf("missing safeguard model warning logged %d times across ephemeral recycle, want 1\nlog:\n%s", got, buf.String())
	}
	// Advancing SignedInAt (account switch) resets warning dedup.
	signInTime = time.Now().Add(time.Second)
	if _, err := a.JudgeSafeguard(context.Background(), "Policy", "p3"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(buf.String(), "NEOSWITCH_SAFEGUARD_MODEL"); got != 2 {
		t.Fatalf("missing safeguard model warning after sign-in change = %d, want 2", got)
	}
}
