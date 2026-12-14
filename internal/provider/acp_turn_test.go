package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

func workflowRequest(text string) translate.Request {
	req := textRequest(text)
	req.Origin = translate.Origin{Session: "s1", Class: "workflow", Kind: "background-task", Agent: "agent-1"}
	return req
}

func turnCount(a *AntigravityACP) int {
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	return len(a.turns)
}

// streamUntil reads a stream until ctx ends, as Claude Code does when it gives up on a request, and returns the error the stream ended with.
func streamUntil(ctx context.Context, a *AntigravityACP, req translate.Request) error {
	for _, err := range a.Stream(ctx, req) {
		if err != nil {
			return err
		}
	}
	return nil
}

// Claude Code gives up on a streamed request, then retries it without streaming and with a lower output limit: the retry receives the answer agy was already writing instead of starting it over.
func TestACPRetryPicksUpAnswerStillBeingWritten(t *testing.T) {
	a := newFakeACP(t, "slow")
	a.turnGrace = 5 * time.Second
	req := workflowRequest("write the doc")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := streamUntil(ctx, a, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first attempt: err=%v, want the client's deadline", err)
	}
	first := onlyTurn(t, a)
	retry := req
	retry.Config = &genai.GenerateContentConfig{MaxOutputTokens: 64000}
	resp, err := a.Generate(context.Background(), retry)
	if err != nil {
		t.Fatal(err)
	}
	if fields := strings.Fields(generatedText(t, resp)); len(fields) != 2 || fields[1] != "1" {
		t.Fatalf("retry got %q, want the first attempt's answer from agy's only prompt", generatedText(t, resp))
	}
	if onlyTurn(t, a) != first {
		t.Fatal("the retry started a new answer instead of joining the first attempt's")
	}
}

func onlyTurn(t *testing.T, a *AntigravityACP) *acpTurn {
	t.Helper()
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	if len(a.turns) != 1 {
		t.Fatalf("turns=%d, want 1", len(a.turns))
	}
	for _, turn := range a.turns {
		return turn
	}
	return nil
}

// An answer nobody waits for is cancelled after the grace. agy had written nothing, so it is treated as stuck and restarted, as after a request's deadline.
func TestACPAbandonedAnswerIsCancelledAfterGrace(t *testing.T) {
	a := newFakeACP(t, "hang")
	a.turnGrace = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		_ = streamUntil(ctx, a, workflowRequest("write the doc"))
		close(stopped)
	}()
	first := waitForPrompt(t, a)
	cancel()
	<-stopped
	waitUntil(t, "the abandoned answer to be dropped", func() bool { return turnCount(a) == 0 })
	waitUntil(t, "the silent agy to be restarted", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.conn != first
	})
}

// A sender moving on cancels its abandoned answer without restarting agy: that says nothing about agy, which may be starting the sender's new request.
func TestACPSupersededAnswerKeepsAgy(t *testing.T) {
	a := newFakeACP(t, "hang")
	a.turnGrace = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		_ = streamUntil(ctx, a, workflowRequest("first"))
		close(stopped)
	}()
	first := waitForPrompt(t, a)
	cancel()
	<-stopped
	t.Setenv(fakeACPEnv, "ok")
	next, cancelNext := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelNext()
	_, _ = a.Generate(next, workflowRequest("second"))
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != first {
		t.Fatal("agy was restarted when a sender moved on to another request")
	}
}

// waitForPrompt waits until agy is working on a prompt and returns its connection.
func waitForPrompt(t *testing.T, a *AntigravityACP) *acpConn {
	t.Helper()
	var c *acpConn
	waitUntil(t, "a prompt to reach agy", func() bool {
		a.mu.Lock()
		c = a.conn
		a.mu.Unlock()
		if c == nil {
			return false
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.active > 0 && len(c.sinks) > 0
	})
	return c
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// When the sender of an abandoned answer sends a different request, the old answer is dropped at once instead of after the grace.
func TestACPNewRequestFromSameSenderDropsAbandonedAnswer(t *testing.T) {
	a := newFakeACP(t, "slow")
	a.turnGrace = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_ = streamUntil(ctx, a, workflowRequest("first"))
	if n := turnCount(a); n != 1 {
		t.Fatalf("turns=%d after the first attempt, want it kept for a retry", n)
	}
	if _, err := a.Generate(context.Background(), workflowRequest("second")); err != nil {
		t.Fatal(err)
	}
	if n := turnCount(a); n != 1 {
		t.Fatalf("turns=%d, want only the second request's answer kept", n)
	}
}

// Requests Claude Code did not identify never share an answer, even when identical.
func TestACPAnonymousRequestsDoNotShareAnswers(t *testing.T) {
	a := newFakeACP(t, "slow")
	a.turnGrace = time.Minute
	for want := 1; want <= 2; want++ {
		resp, err := a.Generate(context.Background(), textRequest("hi"))
		if err != nil {
			t.Fatal(err)
		}
		if fields := strings.Fields(generatedText(t, resp)); fields[1] != string(rune('0'+want)) {
			t.Fatalf("request %d got %q, want its own prompt", want, generatedText(t, resp))
		}
	}
	if n := turnCount(a); n != 0 {
		t.Fatalf("turns=%d, want none kept for anonymous requests", n)
	}
}

// A refusal Claude Code does not retry is kept for its retries to collect at once; an error it retries is not, so the retry starts over.
func TestACPKeepsOnlyErrorsClaudeCodeDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		mode string
		keep bool
	}{{"quota", true}, {"rpc-error", false}} {
		t.Run(tc.mode, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			a.turnGrace = time.Minute
			_, err := a.Generate(context.Background(), workflowRequest("hi"))
			var unavailable *translate.UnavailableError
			if errors.As(err, &unavailable) != tc.keep {
				t.Fatalf("err=%T %v", err, err)
			}
			if n := turnCount(a); (n == 1) != tc.keep {
				t.Fatalf("turns=%d, keep=%v", n, tc.keep)
			}
		})
	}
}

// After delivery, endLocked releases t.x (holding req.Contents and attachments) and t.answer so the 2-minute turnGrace cache does not pin decoded conversation trees.
func TestACPTurnEndLockedReleasesExchangeAndAnswer(t *testing.T) {
	a := newFakeACP(t, "ok")
	a.turnGrace = time.Minute
	if _, err := a.Generate(context.Background(), workflowRequest("release-refs")); err != nil {
		t.Fatal(err)
	}
	a.turnsMu.Lock()
	if len(a.turns) != 1 {
		a.turnsMu.Unlock()
		t.Fatalf("turns=%d, want 1 kept for turnGrace", len(a.turns))
	}
	var kept *acpTurn
	for _, turn := range a.turns {
		kept = turn
	}
	a.turnsMu.Unlock()
	kept.mu.Lock()
	defer kept.mu.Unlock()
	if !kept.ended {
		t.Fatal("delivered turn must be marked ended")
	}
	if kept.x != nil || kept.answer != nil {
		t.Fatalf("delivered turn retained refs: x=%v answer=%v, want nil", kept.x != nil, kept.answer != nil)
	}
}
