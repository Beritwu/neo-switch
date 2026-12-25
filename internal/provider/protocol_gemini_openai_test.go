package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

type extraWireLevels struct {
	mu     sync.Mutex
	levels []any
}

func (r *extraWireLevels) add(v any) {
	r.mu.Lock()
	r.levels = append(r.levels, v)
	r.mu.Unlock()
}

func (r *extraWireLevels) snapshot() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any(nil), r.levels...)
}

func extraGeminiBackend(t *testing.T, handler http.HandlerFunc) *Gemini {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	isolate(t, upstream.URL)
	backend, err := NewGeminiFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func extraGeminiRequest(t *testing.T, body string, mode protocol.Mode, effort string, level genai.ThinkingLevel) translate.Request {
	t.Helper()
	return extraLayeredRequest(translated(t, body), mode, effort, level)
}

func TestGeminiStrictEffortRejectionHasNoFallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "generate"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			levels := &extraWireLevels{}
			backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
				level, _ := thinkingLevelOnWire(t, r)
				levels.add(level)
				w.Header().Set("Content-Type", "application/json")
				if level != nil {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, thinkingFailure)
					return
				}
				if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+generateOK+"\n\n")
					return
				}
				_, _ = io.WriteString(w, generateOK)
			})
			run := func(req translate.Request) error {
				if !stream {
					_, err := backend.Generate(context.Background(), req)
					return err
				}
				for _, err := range backend.Stream(context.Background(), req) {
					if err != nil {
						return err
					}
				}
				return nil
			}
			req := extraGeminiRequest(t, effortRequest, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
			err := run(req)
			assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
			if got := levels.snapshot(); len(got) != 1 || got[0] != "HIGH" {
				t.Fatalf("levels sent = %v, want [HIGH] with no fallback", got)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != 1 {
				t.Fatalf("attempts = %+v, want 1", attempts)
			}
			if attempts[0].Termination != "rejected" || attempts[0].ReasonCode != protocol.ReasonEffortUnavailable || attempts[0].SentEffort != "high" {
				t.Fatalf("rejected attempt = %+v", attempts[0])
			}
			if !hasDiagnosticCode(req.Trace, protocol.ReasonEffortUnavailable) {
				t.Fatalf("missing effort_unavailable diagnostic: %+v", req.Trace.Diagnostics())
			}
			if hasDiagnosticCode(req.Trace, protocol.ReasonEffortDegraded) {
				t.Fatalf("strict must not record effort_degraded: %+v", req.Trace.Diagnostics())
			}

			// A second identical strict request refuses from the keyed rejection
			// cache without contacting upstream again and without an attempt.
			req2 := extraGeminiRequest(t, effortRequest, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
			err = run(req2)
			assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
			if got := levels.snapshot(); len(got) != 1 {
				t.Fatalf("cached strict rejection reached upstream: levels=%v", got)
			}
			if attempts2 := snapshotAttempts(req2); len(attempts2) != 0 {
				t.Fatalf("cached strict rejection must not record an upstream attempt: %+v", attempts2)
			}
			if !hasDiagnosticCode(req2.Trace, protocol.ReasonEffortUnavailable) || hasDiagnosticCode(req2.Trace, protocol.ReasonEffortDegraded) {
				t.Fatalf("second strict diagnostics = %+v", req2.Trace.Diagnostics())
			}
		})
	}
}

func TestGeminiThinkingRejectionCacheIsolationTTLAndInvalidate(t *testing.T) {
	t.Setenv("NEOSWITCH_THINKING_REJECT_TTL", "1m")
	levels := &extraWireLevels{}
	backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
		level, _ := thinkingLevelOnWire(t, r)
		levels.add(level)
		w.Header().Set("Content-Type", "application/json")
		if level == "HIGH" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, thinkingFailure)
			return
		}
		_, _ = io.WriteString(w, generateOK)
	})
	clock := time.Now()
	backend.now = func() time.Time { return clock }

	strictHigh := func() translate.Request {
		return extraGeminiRequest(t, effortRequest, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
	}
	// First call probes HIGH and is rejected.
	req := strictHigh()
	_, err := backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	if got := levels.snapshot(); len(got) != 1 || got[0] != "HIGH" {
		t.Fatalf("initial levels = %v", got)
	}
	if !backend.thinkingLevelRejected.Load() {
		t.Fatal("rejected attempt did not flag aggregate diagnostics state")
	}
	// Same key stays cached.
	req = strictHigh()
	_, err = backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	if got := levels.snapshot(); len(got) != 1 {
		t.Fatalf("cached rejection reached upstream: %v", got)
	}

	// Different IncludeThoughts is an isolated key and probes upstream again.
	withThoughts := strictHigh()
	withThoughts.IncludeThoughts = true
	_, err = backend.Generate(context.Background(), withThoughts)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	if got := levels.snapshot(); len(got) != 2 {
		t.Fatalf("IncludeThoughts key was not isolated: %v", got)
	}

	// Different level is an isolated key and succeeds without fallback.
	low := extraLayeredRequest(translated(t, effortRequest), protocol.ModeStrict, "low", genai.ThinkingLevelLow)
	if _, err := backend.Generate(context.Background(), low); err != nil {
		t.Fatalf("low level strict generate: %v", err)
	}
	if got := levels.snapshot(); len(got) != 3 || got[2] != "LOW" {
		t.Fatalf("level isolation levels = %v", got)
	}

	// Different model is an isolated key and probes again.
	originalModel := backend.Model
	backend.Model = "gemini-other-model"
	req = strictHigh()
	_, err = backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	backend.Model = originalModel
	if got := levels.snapshot(); len(got) != 4 || got[3] != "HIGH" {
		t.Fatalf("model isolation levels = %v", got)
	}

	// After TTL expiry the same original key probes upstream again.
	clock = clock.Add(2 * time.Minute)
	req = strictHigh()
	_, err = backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	if got := levels.snapshot(); len(got) != 5 {
		t.Fatalf("expired rejection was not re-probed: %v", got)
	}

	// Invalidation clears cached evidence immediately and resets the aggregate flag.
	backend.InvalidateThinkingRejections()
	if backend.thinkingLevelRejected.Load() {
		t.Fatal("InvalidateThinkingRejections did not reset thinkingLevelRejected")
	}
	req = strictHigh()
	_, err = backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageUpstream)
	if got := levels.snapshot(); len(got) != 6 {
		t.Fatalf("invalidated rejection was not re-probed: %v", got)
	}
}

func TestGeminiCompatKeyedEffortRetryAndDegradation(t *testing.T) {
	levels := &extraWireLevels{}
	backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
		level, _ := thinkingLevelOnWire(t, r)
		levels.add(level)
		w.Header().Set("Content-Type", "application/json")
		if level == "HIGH" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, thinkingFailure)
			return
		}
		_, _ = io.WriteString(w, generateOK)
	})
	first := extraGeminiRequest(t, effortRequest, protocol.ModeCompat, "high", genai.ThinkingLevelHigh)
	if _, err := backend.Generate(context.Background(), first); err != nil {
		t.Fatalf("compat first: %v", err)
	}
	if got := levels.snapshot(); len(got) != 2 || got[0] != "HIGH" || got[1] != nil {
		t.Fatalf("compat first levels = %v, want [HIGH <none>]", got)
	}
	attempts := snapshotAttempts(first)
	if len(attempts) != 2 {
		t.Fatalf("compat attempts = %+v, want rejected + fallback", attempts)
	}
	if attempts[0].Termination != "rejected" || attempts[0].ReasonCode != protocol.ReasonEffortUnavailable {
		t.Fatalf("rejected attempts[0] = %+v", attempts[0])
	}
	if attempts[1].Trigger != "effort_rejected" || attempts[1].SentEffort != "default" || attempts[1].Termination != "stop" {
		t.Fatalf("fallback attempt = %+v", attempts[1])
	}
	if msgs := diagnosticMessages(first.Trace, protocol.ReasonEffortDegraded); len(msgs) != 1 || !strings.Contains(msgs[0], "retried once") {
		t.Fatalf("effort_degraded diagnostics = %v", msgs)
	}
	if hasDiagnosticCode(first.Trace, protocol.ReasonEffortUnavailable) {
		t.Fatalf("compat must not record effort_unavailable: %+v", first.Trace.Diagnostics())
	}

	second := extraGeminiRequest(t, effortRequest, protocol.ModeCompat, "high", genai.ThinkingLevelHigh)
	if _, err := backend.Generate(context.Background(), second); err != nil {
		t.Fatalf("compat second: %v", err)
	}
	if got := levels.snapshot(); len(got) != 3 || got[2] != nil {
		t.Fatalf("compat second levels = %v, want cached skip", got)
	}
	if attempts := snapshotAttempts(second); len(attempts) != 1 || attempts[0].SentEffort != "default" || attempts[0].Termination != "stop" {
		t.Fatalf("compat second attempts = %+v", attempts)
	}
	if msgs := diagnosticMessages(second.Trace, protocol.ReasonEffortDegraded); len(msgs) != 1 {
		t.Fatalf("compat second degraded diagnostics = %v", msgs)
	}

	// A different level is isolated and succeeds normally without degradation.
	mediumBody := `{"max_tokens":5,"output_config":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`
	medium := extraGeminiRequest(t, mediumBody, protocol.ModeCompat, "medium", genai.ThinkingLevelMedium)
	if _, err := backend.Generate(context.Background(), medium); err != nil {
		t.Fatalf("medium compat: %v", err)
	}
	if got := levels.snapshot(); len(got) != 4 || got[3] != "MEDIUM" {
		t.Fatalf("medium levels = %v", got)
	}
	if attempts := snapshotAttempts(medium); len(attempts) != 1 || attempts[0].SentEffort != "medium" {
		t.Fatalf("medium attempts = %+v", attempts)
	}
	if hasDiagnosticCode(medium.Trace, protocol.ReasonEffortDegraded) {
		t.Fatalf("medium compat must not degrade: %+v", medium.Trace.Diagnostics())
	}
}

func TestGeminiCompatEffortMappingDegradations(t *testing.T) {
	backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+generateOK+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, generateOK)
	})
	cases := []struct {
		name   string
		body   string
		effort string
		level  genai.ThinkingLevel
		want   string
	}{
		{
			name:   "unknown effort dropped",
			body:   `{"max_tokens":5,"output_config":{"effort":"ultra"},"messages":[{"role":"user","content":"hi"}]}`,
			effort: "ultra",
			want:   "unknown",
		},
		{
			name:   "max mapped approximately",
			body:   `{"max_tokens":5,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`,
			effort: "max",
			level:  genai.ThinkingLevelXhigh,
			want:   "approximately",
		},
		{
			name:   "thinking budget mapped approximately",
			body:   `{"max_tokens":5,"thinking":{"type":"enabled","budget_tokens":14000},"messages":[{"role":"user","content":"hi"}]}`,
			effort: "budget_tokens:14000",
			level:  genai.ThinkingLevelHigh,
			want:   "approximately",
		},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			name := tc.name + "/generate"
			if stream {
				name = tc.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				req := extraGeminiRequest(t, tc.body, protocol.ModeCompat, tc.effort, tc.level)
				if !stream {
					if _, err := backend.Generate(context.Background(), req); err != nil {
						t.Fatalf("compat generate: %v", err)
					}
				} else {
					for _, err := range backend.Stream(context.Background(), req) {
						if err != nil {
							t.Fatalf("compat stream: %v", err)
						}
					}
				}
				msgs := diagnosticMessages(req.Trace, protocol.ReasonEffortDegraded)
				if len(msgs) != 1 || !strings.Contains(msgs[0], tc.want) {
					t.Fatalf("effort_degraded diagnostics = %v, want one containing %q", msgs, tc.want)
				}
				if hasDiagnosticCode(req.Trace, protocol.ReasonEffortUnavailable) {
					t.Fatalf("compat must not record effort_unavailable: %+v", req.Trace.Diagnostics())
				}
			})
		}
	}
}

const geminiStreamUsage = `"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":30,"candidatesTokenCount":10,"thoughtsTokenCount":10}`

func TestGeminiStrictStreamMissingTerminalRecordsEvidence(t *testing.T) {
	backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],`+geminiStreamUsage+`,"modelVersion":"gemini-4-neon"}`+"\n\n")
	})
	req := extraGeminiRequest(t, `{"max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
	var text strings.Builder
	var gotErr error
	for resp, err := range backend.Stream(context.Background(), req) {
		if err != nil {
			gotErr = err
			break
		}
		if resp != nil && len(resp.Candidates) > 0 && resp.Candidates[0].Content != nil {
			for _, part := range resp.Candidates[0].Content.Parts {
				text.WriteString(part.Text)
			}
		}
	}
	if text.String() != "hi" {
		t.Fatalf("streamed text = %q, want hi", text.String())
	}
	assertProtocolError(t, gotErr, protocol.ReasonMissingTerminal, protocol.StageTermination)
	attempts := snapshotAttempts(req)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %+v, want 1", attempts)
	}
	got := attempts[0]
	if got.Termination != "missing_terminal" || got.ReasonCode != protocol.ReasonMissingTerminal {
		t.Fatalf("termination = %s/%s", got.Termination, got.ReasonCode)
	}
	if got.ReportedModel != "gemini-4-neon" || got.ModelEvidenceSource != "provider_request+upstream_response" {
		t.Fatalf("model evidence = %q source=%q", got.ReportedModel, got.ModelEvidenceSource)
	}
	if got.Usage == nil || got.UsageSource != "upstream" {
		t.Fatalf("usage = %+v source=%q", got.Usage, got.UsageSource)
	}
	if int64Value(t, got.Usage.InputTokens) != 100 || int64Value(t, got.Usage.UncachedInputTokens) != 70 ||
		int64Value(t, got.Usage.OutputTokens) != 20 || int64Value(t, got.Usage.CacheReadTokens) != 30 {
		t.Fatalf("usage counts = %+v", got.Usage)
	}
}

func TestGeminiStreamRecordsReportedModelUsageAndMismatch(t *testing.T) {
	backend := extraGeminiBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hel"}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"finishReason":"STOP"}],`+geminiStreamUsage+`,"modelVersion":"gemini-4-other"}`+"\n\n")
	})
	req := extraGeminiRequest(t, `{"max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
	var text strings.Builder
	for resp, err := range backend.Stream(context.Background(), req) {
		if err != nil {
			t.Fatalf("strict stream with terminal: %v", err)
		}
		if resp != nil && len(resp.Candidates) > 0 && resp.Candidates[0].Content != nil {
			for _, part := range resp.Candidates[0].Content.Parts {
				text.WriteString(part.Text)
			}
		}
	}
	if text.String() != "hello" {
		t.Fatalf("streamed text = %q, want hello", text.String())
	}
	attempts := snapshotAttempts(req)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %+v", attempts)
	}
	got := attempts[0]
	if got.Termination != "stop" || got.ReportedModel != "gemini-4-other" || got.ModelEvidenceSource != "provider_request+upstream_response" {
		t.Fatalf("attempt = %+v", got)
	}
	if got.Usage == nil || int64Value(t, got.Usage.InputTokens) != 100 || int64Value(t, got.Usage.UncachedInputTokens) != 70 ||
		int64Value(t, got.Usage.OutputTokens) != 20 || int64Value(t, got.Usage.CacheReadTokens) != 30 {
		t.Fatalf("usage = %+v", got.Usage)
	}
	msgs := diagnosticMessages(req.Trace, protocol.ReasonModelMismatch)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "gemini-4-other") || !strings.Contains(msgs[0], backend.Model) {
		t.Fatalf("model_mismatch diagnostics = %v", msgs)
	}
}

func extraOpenAIRequest(mode protocol.Mode, effort string) translate.Request {
	req := translate.Request{
		Contents: []*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)},
		Config:   &genai.GenerateContentConfig{},
	}
	return extraLayeredRequest(req, mode, effort, "")
}

func extraOpenAIRequestCount(fake *fakeOpenAI) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return len(fake.requests)
}

func TestOpenAIStrictEffortPreflightDoesNotCallUpstream(t *testing.T) {
	backend, fake := newOpenAITest(t, func(w http.ResponseWriter, path string, body map[string]any) {
		writeJSONReply(w, http.StatusOK, completedResponse(`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}`, textUsage))
	})
	req := extraOpenAIRequest(protocol.ModeStrict, "high")
	_, err := backend.Generate(context.Background(), req)
	assertProtocolError(t, err, protocol.ReasonEffortUnavailable, protocol.StageValidation)
	if got := extraOpenAIRequestCount(fake); got != 0 {
		t.Fatalf("strict effort preflight sent %d upstream requests", got)
	}
	if !hasDiagnosticCode(req.Trace, protocol.ReasonEffortUnavailable) || hasDiagnosticCode(req.Trace, protocol.ReasonEffortDegraded) {
		t.Fatalf("strict diagnostics = %+v", req.Trace.Diagnostics())
	}
	if attempts := snapshotAttempts(req); len(attempts) != 0 {
		t.Fatalf("preflight rejection must not record an attempt: %+v", attempts)
	}

	streamReq := extraOpenAIRequest(protocol.ModeStrict, "high")
	var gotErr error
	for _, err := range backend.Stream(context.Background(), streamReq) {
		if err != nil {
			gotErr = err
			break
		}
	}
	assertProtocolError(t, gotErr, protocol.ReasonEffortUnavailable, protocol.StageValidation)
	if got := extraOpenAIRequestCount(fake); got != 0 {
		t.Fatalf("strict stream effort preflight sent %d upstream requests", got)
	}
}

func TestOpenAICompatEffortDegradesWithDiagnostic(t *testing.T) {
	backend, fake := newOpenAITest(t, func(w http.ResponseWriter, path string, body map[string]any) {
		writeJSONReply(w, http.StatusOK, completedResponse(`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}`, textUsage))
	})
	req := extraOpenAIRequest(protocol.ModeCompat, "high")
	resp, err := backend.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("compat effort generate: %v", err)
	}
	if generatedText(t, resp) != "ok" {
		t.Fatalf("answer = %q", generatedText(t, resp))
	}
	if got := extraOpenAIRequestCount(fake); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
	if _, ok := fake.last()["reasoning"]; ok {
		t.Fatal("OpenAI compatibility path must not send unsupported reasoning effort")
	}
	attempts := snapshotAttempts(req)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %+v", attempts)
	}
	got := attempts[0]
	if got.RequestedEffort != "high" || got.SentEffort != "default" || got.EffortEvidenceSource != "none" || got.Termination != "stop" {
		t.Fatalf("attempt = %+v", got)
	}
	if got.ReportedModel != "gpt-test" || got.ModelEvidenceSource != "provider_request+upstream_response" {
		t.Fatalf("model evidence = %q source=%q", got.ReportedModel, got.ModelEvidenceSource)
	}
	if got.Usage == nil || int64Value(t, got.Usage.InputTokens) != 100 || int64Value(t, got.Usage.UncachedInputTokens) != 60 ||
		int64Value(t, got.Usage.OutputTokens) != 30 || int64Value(t, got.Usage.CacheReadTokens) != 40 {
		t.Fatalf("usage = %+v", got.Usage)
	}
	if msgs := diagnosticMessages(req.Trace, protocol.ReasonEffortDegraded); len(msgs) != 1 {
		t.Fatalf("effort_degraded diagnostics = %v", msgs)
	}
	if hasDiagnosticCode(req.Trace, protocol.ReasonEffortUnavailable) {
		t.Fatalf("compat must not record effort_unavailable: %+v", req.Trace.Diagnostics())
	}
}

func TestOpenAIStreamMissingTerminalStrictAndCompat(t *testing.T) {
	for _, strict := range []bool{true, false} {
		name := "compat"
		if strict {
			name = "strict"
		}
		t.Run(name, func(t *testing.T) {
			backend, fake := newOpenAITest(t, func(w http.ResponseWriter, path string, body map[string]any) {
				sse(w,
					`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-test","output":[]}}`,
					`{"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"hi","logprobs":[]}`,
				)
			})
			mode := protocol.ModeCompat
			if strict {
				mode = protocol.ModeStrict
			}
			req := extraOpenAIRequest(mode, "")
			var text strings.Builder
			var gotErr error
			for resp, err := range backend.Stream(context.Background(), req) {
				if err != nil {
					gotErr = err
					break
				}
				if resp != nil && len(resp.Candidates) > 0 && resp.Candidates[0].Content != nil {
					for _, part := range resp.Candidates[0].Content.Parts {
						text.WriteString(part.Text)
					}
				}
			}
			if text.String() != "hi" {
				t.Fatalf("streamed text = %q, want hi", text.String())
			}
			if got := extraOpenAIRequestCount(fake); got != 1 {
				t.Fatalf("upstream requests = %d, want 1", got)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != 1 || attempts[0].Usage == nil || attempts[0].Usage.Source != protocol.Unknown {
				t.Fatalf("attempts = %+v", attempts)
			}
			if strict {
				assertProtocolError(t, gotErr, protocol.ReasonMissingTerminal, protocol.StageTermination)
				if attempts[0].Termination != "missing_terminal" || attempts[0].ReasonCode != protocol.ReasonMissingTerminal {
					t.Fatalf("strict attempt = %+v", attempts[0])
				}
				if attempts[0].Usage.InputTokens != nil || attempts[0].Usage.OutputTokens != nil {
					t.Fatalf("missing terminal must not invent usage totals: %+v", attempts[0].Usage)
				}
			} else {
				var up *translate.UpstreamError
				if !errors.As(gotErr, &up) || !strings.Contains(up.Reason, "ended before the response completed") {
					t.Fatalf("compat error = %T %v", gotErr, gotErr)
				}
				if attempts[0].Termination != "error" || attempts[0].ReasonCode != protocol.ReasonUpstreamError {
					t.Fatalf("compat attempt = %+v", attempts[0])
				}
			}
		})
	}
}

func TestOpenAIEvidenceMismatchAndUsage(t *testing.T) {
	backend, fake := newOpenAITest(t, func(w http.ResponseWriter, path string, body map[string]any) {
		writeJSONReply(w, http.StatusOK, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-other","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[]}]}],"usage":`+textUsage+`}`)
	})
	req := extraOpenAIRequest(protocol.ModeStrict, "")
	resp, err := backend.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if generatedText(t, resp) != "Hello" {
		t.Fatalf("answer = %q", generatedText(t, resp))
	}
	if got := extraOpenAIRequestCount(fake); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
	attempts := snapshotAttempts(req)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %+v", attempts)
	}
	got := attempts[0]
	if got.RequestedModel != "alias-a" || got.SentModel != "gpt-test" || got.ReportedModel != "gpt-other" {
		t.Fatalf("model evidence = req:%q sent:%q reported:%q", got.RequestedModel, got.SentModel, got.ReportedModel)
	}
	if got.ModelEvidenceSource != "provider_request+upstream_response" || got.Termination != "stop" {
		t.Fatalf("evidence source/termination = %q/%q", got.ModelEvidenceSource, got.Termination)
	}
	if got.Usage == nil || got.UsageSource != "upstream" || int64Value(t, got.Usage.InputTokens) != 100 ||
		int64Value(t, got.Usage.UncachedInputTokens) != 60 || int64Value(t, got.Usage.OutputTokens) != 30 ||
		int64Value(t, got.Usage.CacheReadTokens) != 40 {
		t.Fatalf("usage = %+v source=%q", got.Usage, got.UsageSource)
	}
	msgs := diagnosticMessages(req.Trace, protocol.ReasonModelMismatch)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "gpt-other") || !strings.Contains(msgs[0], "gpt-test") {
		t.Fatalf("model_mismatch diagnostics = %v", msgs)
	}
	snap := req.Trace.Snapshot()
	if !snap.Usage.Complete || snap.Usage.InputTokens != 100 || snap.Usage.OutputTokens != 30 || snap.Usage.CacheReadTokens != 40 {
		t.Fatalf("usage totals = %+v", snap.Usage)
	}
}

func TestOpenAIStrictUnknownStatusIsMissingTerminal(t *testing.T) {
	backend, _ := newOpenAITest(t, func(w http.ResponseWriter, path string, body map[string]any) {
		writeJSONReply(w, http.StatusOK, `{"id":"resp_1","object":"response","status":"","model":"gpt-test","output":[],"usage":`+textUsage+`}`)
	})
	compatReq := extraOpenAIRequest(protocol.ModeCompat, "")
	_, compatErr := backend.Generate(context.Background(), compatReq)
	var up *translate.UpstreamError
	if !errors.As(compatErr, &up) {
		t.Fatalf("compat unknown status error = %T %v, want UpstreamError", compatErr, compatErr)
	}
	strictReq := extraOpenAIRequest(protocol.ModeStrict, "")
	_, strictErr := backend.Generate(context.Background(), strictReq)
	assertProtocolError(t, strictErr, protocol.ReasonMissingTerminal, protocol.StageTermination)
	attempts := snapshotAttempts(strictReq)
	if len(attempts) != 1 || attempts[0].ReasonCode != protocol.ReasonMissingTerminal {
		t.Fatalf("strict attempt = %+v", attempts)
	}
}
