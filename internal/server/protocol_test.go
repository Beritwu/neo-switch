package server

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// protocolBackend records every backend call and lets a test inject attempt
// evidence into the request trace, as real providers do.
type protocolBackend struct {
	response  *genai.GenerateContentResponse
	chunks    []*genai.GenerateContentResponse
	err       error
	calls     int
	got       []translate.Request
	onRequest func(translate.Request)
}

func (b *protocolBackend) Generate(_ context.Context, req translate.Request) (*genai.GenerateContentResponse, error) {
	b.calls++
	b.got = append(b.got, req)
	if b.onRequest != nil {
		b.onRequest(req)
	}
	return b.response, b.err
}

func (b *protocolBackend) Stream(_ context.Context, req translate.Request) iter.Seq2[*genai.GenerateContentResponse, error] {
	b.calls++
	b.got = append(b.got, req)
	if b.onRequest != nil {
		b.onRequest(req)
	}
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		for _, chunk := range b.chunks {
			if !yield(chunk, nil) {
				return
			}
		}
		if b.err != nil {
			yield(nil, b.err)
		}
	}
}

func (b *protocolBackend) CountTokens(_ context.Context, req translate.Request) (int, error) {
	b.calls++
	b.got = append(b.got, req)
	return 1, b.err
}

type capableProtocolBackend struct {
	*protocolBackend
	caps protocol.CapabilityTable
}

func (b *capableProtocolBackend) ProtocolCapabilities() protocol.CapabilityTable {
	return b.caps
}

func textResponse(text string) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content:      genai.NewContentFromText(text, genai.RoleModel),
			FinishReason: genai.FinishReasonStop,
		}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 12, CandidatesTokenCount: 5, CachedContentTokenCount: 2,
		},
	}
}

func toolResponse(name string, args map[string]any, finish genai.FinishReason) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{Name: name, Args: args},
			}}},
			FinishReason: finish,
		}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 12, CandidatesTokenCount: 5, CachedContentTokenCount: 2,
		},
	}
}

func protocolUsage(input, output, cached int64) *protocol.UsageRecord {
	return protocol.NormalizeUsage(input, output, cached, true, true, true, "upstream")
}

func evidenceHook(sent, ack, reported string) func(translate.Request) {
	return func(req translate.Request) {
		if req.Trace == nil {
			return
		}
		req.Trace.AddAttempt(protocol.AttemptRecord{
			Purpose: "main", Origin: "main", Backend: "test",
			RequestedModel: req.RequestedModel, ResolvedModel: sent, SentModel: sent,
			SelectionAck: ack, ReportedModel: reported,
			RequestedEffort: req.RequestedEffort, SentEffort: strings.ToLower(string(req.ThinkingLevel)), ReportedEffort: strings.ToLower(string(req.ThinkingLevel)),
			UsageSource: "upstream", Usage: protocolUsage(12, 5, 2), Termination: "stop",
		})
	}
}

func bodyMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	return out
}

func errorFields(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error object missing: %v", body)
	}
	return errObj
}

func TestProtocolModeHeadersTraceMetadataAndInvalidMode(t *testing.T) {
	backend := &protocolBackend{response: textResponse("hello")}
	backend.onRequest = evidenceHook("resolved-a", "resolved-a", "resolved-a")
	handler := NewHandler(Config{Backend: backend})
	body := `{"model":"alias-a","max_tokens":16,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`

	rec := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict")
	if rec.Code != http.StatusOK {
		t.Fatalf("strict status = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get(protocol.ModeHeader) != "strict" || rec.Header().Get("X-NeoSwitch-Policy-Rev") != protocol.PolicyRev {
		t.Fatalf("mode headers = %v", rec.Header())
	}
	turnHeader := rec.Header().Get(protocol.TraceHeader)
	requestHeader := rec.Header().Get(protocol.RequestHeader)
	if !strings.HasPrefix(turnHeader, "turn_") || !strings.HasPrefix(requestHeader, "req_") {
		t.Fatalf("trace headers = turn:%q request:%q", turnHeader, requestHeader)
	}
	got := bodyMap(t, rec.Body.String())
	meta, ok := got["neoswitch"].(map[string]any)
	if !ok {
		t.Fatalf("missing neoswitch metadata: %v", got)
	}
	if meta["turn_id"] != turnHeader || meta["mode"] != "strict" || meta["requested_model"] != "alias-a" || meta["policy_rev"] != protocol.PolicyRev {
		t.Fatalf("metadata = %v", meta)
	}
	evidence, ok := meta["evidence"].(map[string]any)
	if !ok {
		t.Fatalf("missing evidence: %v", meta)
	}
	for _, key := range []string{"resolved_model", "sent_model", "selection_ack", "reported_model"} {
		if evidence[key] != "resolved-a" {
			t.Fatalf("evidence[%s] = %v, want resolved-a", key, evidence[key])
		}
	}
	if evidence["sent_effort"] != "high" || evidence["reported_effort"] != "high" {
		t.Fatalf("effort evidence = %v", evidence)
	}

	// Without an explicit header the default remains compat.
	recCompat := post(t, handler, "/v1/messages", body)
	if recCompat.Code != http.StatusOK || recCompat.Header().Get(protocol.ModeHeader) != "compat" {
		t.Fatalf("compat default: %d %v %s", recCompat.Code, recCompat.Header(), recCompat.Body)
	}
	compatMeta := bodyMap(t, recCompat.Body.String())["neoswitch"].(map[string]any)
	if compatMeta["mode"] != "compat" {
		t.Fatalf("compat metadata mode = %v", compatMeta["mode"])
	}

	// A per-request header overrides the daemon-wide environment setting.
	t.Setenv(protocol.ModeEnv, "strict")
	envStrict := post(t, handler, "/v1/messages", body)
	if envStrict.Code != http.StatusOK || envStrict.Header().Get(protocol.ModeHeader) != "strict" {
		t.Fatalf("env strict: %d %v %s", envStrict.Code, envStrict.Header(), envStrict.Body)
	}
	headerCompat := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "compat")
	if headerCompat.Code != http.StatusOK || headerCompat.Header().Get(protocol.ModeHeader) != "compat" {
		t.Fatalf("header compat override: %d %v %s", headerCompat.Code, headerCompat.Header(), headerCompat.Body)
	}

	before := backend.calls
	recBad := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "bogus")
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid mode status = %d %s", recBad.Code, recBad.Body)
	}
	errObj := errorFields(t, bodyMap(t, recBad.Body.String()))
	if errObj["reason_code"] != protocol.ReasonInvalidMode || errObj["stage"] != protocol.StageConfig || errObj["retryable"] != false {
		t.Fatalf("invalid mode error = %v", errObj)
	}
	if recBad.Header().Get(protocol.ReasonHeader) != protocol.ReasonInvalidMode || recBad.Header().Get(protocol.RetryableHeader) != "false" {
		t.Fatalf("invalid mode headers = %v", recBad.Header())
	}
	if backend.calls != before {
		t.Fatalf("invalid mode must not call the backend: calls %d -> %d", before, backend.calls)
	}

	// Strict mode requires an explicit effort before any upstream call.
	recNoEffort := post(t, handler, "/v1/messages", `{"model":"alias-a","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, "X-NeoSwitch-Mode", "strict")
	if recNoEffort.Code != http.StatusBadRequest || recNoEffort.Header().Get(protocol.ReasonHeader) != protocol.ReasonMissingEffort {
		t.Fatalf("strict missing effort: %d %s", recNoEffort.Code, recNoEffort.Body)
	}
	if backend.calls != before {
		t.Fatalf("missing effort must not call the backend: calls %d -> %d", before, backend.calls)
	}
}

func TestStrictRequiredConstraintsRejectBeforeGeneration(t *testing.T) {
	structuredBody := `{"model":"alias","max_tokens":10,"output_config":{"effort":"low","format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":"hi"}]}`
	backend := &protocolBackend{response: textResponse("ok")}
	handler := NewHandler(Config{Backend: backend})

	// Optional constraints that Claude Code happens to send are not upgraded
	// into hard requirements: strict mode proceeds and reports degradation.
	recOptional := post(t, handler, "/v1/messages", structuredBody, "X-NeoSwitch-Mode", "strict")
	if recOptional.Code != http.StatusOK {
		t.Fatalf("optional constraint should proceed: %d %s", recOptional.Code, recOptional.Body)
	}
	if backend.calls != 1 {
		t.Fatalf("optional constraint backend calls = %d, want 1", backend.calls)
	}
	meta := bodyMap(t, recOptional.Body.String())["neoswitch"].(map[string]any)
	if !diagnosticsContain(meta, "constraint_degraded") {
		t.Fatalf("response diagnostics missing constraint_degraded: %v", meta)
	}
	if !strings.Contains(recOptional.Header().Get(protocol.DiagnosticsHeader), "constraint_degraded") {
		t.Fatalf("response diagnostics header = %q", recOptional.Header().Get(protocol.DiagnosticsHeader))
	}

	// When the workflow explicitly declares the constraint required, strict
	// mode rejects before generation.
	recRequired := post(t, handler, "/v1/messages", structuredBody,
		"X-NeoSwitch-Mode", "strict",
		protocol.RequiredHeader, "structured_output")
	if recRequired.Code != http.StatusBadRequest {
		t.Fatalf("strict required constraint status = %d %s", recRequired.Code, recRequired.Body)
	}
	errObj := errorFields(t, bodyMap(t, recRequired.Body.String()))
	if errObj["reason_code"] != protocol.ReasonUnsupportedConstraint || errObj["stage"] != protocol.StageValidation || errObj["retryable"] != false {
		t.Fatalf("constraint error = %v", errObj)
	}
	if backend.calls != 1 {
		t.Fatalf("strict preflight rejection called backend %d times, want 1", backend.calls)
	}
	if diag := recRequired.Header().Get(protocol.DiagnosticsHeader); !strings.Contains(diag, "constraint_degraded") {
		t.Fatalf("diagnostics header = %q", diag)
	}

	// Declaring only max_tokens required leaves the unsupported optional
	// structured output best-effort.
	recMaxOnly := post(t, handler, "/v1/messages", structuredBody,
		"X-NeoSwitch-Mode", "strict",
		protocol.RequiredHeader, "max_output_tokens")
	if recMaxOnly.Code != http.StatusOK || backend.calls != 2 {
		t.Fatalf("max_tokens-only strict: %d calls=%d %s", recMaxOnly.Code, backend.calls, recMaxOnly.Body)
	}
	metaMaxOnly := bodyMap(t, recMaxOnly.Body.String())["neoswitch"].(map[string]any)
	if !diagnosticsContain(metaMaxOnly, "constraint_degraded") {
		t.Fatalf("max_tokens-only diagnostics missing constraint_degraded: %v", metaMaxOnly)
	}

	// Compat keeps working and exposes the same degradation.
	recCompat := post(t, handler, "/v1/messages", structuredBody)
	if recCompat.Code != http.StatusOK || backend.calls != 3 {
		t.Fatalf("compat constraint handling: %d calls=%d %s", recCompat.Code, backend.calls, recCompat.Body)
	}
	compatMeta := bodyMap(t, recCompat.Body.String())["neoswitch"].(map[string]any)
	if !diagnosticsContain(compatMeta, "constraint_degraded") {
		t.Fatalf("compat response diagnostics missing constraint_degraded: %v", compatMeta)
	}
	if backend.got[len(backend.got)-1].RequiredConstraints[protocol.ConstraintStructuredOutput] {
		t.Fatalf("compat must not mark structured_output required without explicit declaration: %+v", backend.got[len(backend.got)-1].RequiredConstraints)
	}

	// A backend that truly supports the constraint passes strict without a
	// constraint_degraded diagnostic.
	caps := protocol.CapabilityTable{}
	for _, name := range protocol.ConstraintNames() {
		caps[name] = protocol.Capability{Level: protocol.SupportNative}
	}
	capable := &capableProtocolBackend{protocolBackend: &protocolBackend{response: textResponse("ok")}, caps: caps}
	handled2 := NewHandler(Config{Backend: capable})
	recCapable := post(t, handled2, "/v1/messages", structuredBody, "X-NeoSwitch-Mode", "strict")
	if recCapable.Code != http.StatusOK || capable.calls != 1 {
		t.Fatalf("capable strict: %d calls=%d %s", recCapable.Code, capable.calls, recCapable.Body)
	}
	capMeta := bodyMap(t, recCapable.Body.String())["neoswitch"].(map[string]any)
	if diagnosticsContain(capMeta, "constraint_degraded") {
		t.Fatalf("capable backend should not degrade: %v", capMeta)
	}
}

func diagnosticsContain(meta map[string]any, code string) bool {
	diags, ok := meta["diagnostics"].([]any)
	if !ok {
		return false
	}
	for _, diag := range diags {
		if m, ok := diag.(map[string]any); ok && m["code"] == code {
			return true
		}
	}
	return false
}

func TestStrictEvidenceMismatchStopsToolDelivery(t *testing.T) {
	traceDir := t.TempDir()
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","description":"read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],"messages":[{"role":"user","content":"hi"}]}`

	backend := &protocolBackend{response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
	backend.onRequest = evidenceHook("sent-a", "sent-a", "reported-b")
	handler := NewHandler(Config{Backend: backend, TraceDir: traceDir})
	rec := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("mismatch status = %d %s", rec.Code, rec.Body)
	}
	errObj := errorFields(t, bodyMap(t, rec.Body.String()))
	if errObj["reason_code"] != protocol.ReasonModelMismatch || errObj["stage"] != protocol.StageUpstream {
		t.Fatalf("mismatch error = %v", errObj)
	}
	if strings.Contains(rec.Body.String(), "tool_use") || strings.Contains(rec.Body.String(), "a.go") {
		t.Fatalf("mismatched response must not deliver tool content: %s", rec.Body)
	}
	turnID := rec.Header().Get(protocol.TraceHeader)
	if turnID == "" {
		t.Fatal("missing turn id")
	}
	store := protocol.NewTraceStore(traceDir)
	record, err := store.Load(turnID)
	if err != nil {
		t.Fatalf("load trace: %v", err)
	}
	if len(record.Actions) != 0 {
		t.Fatalf("mismatched response recorded delivered actions: %+v", record.Actions)
	}
	if record.ExternalAcceptance != nil {
		t.Fatalf("proxy must not invent external acceptance: %+v", record.ExternalAcceptance)
	}
	if len(record.Attempts) != 1 || record.Attempts[0].SentModel != "sent-a" || record.Attempts[0].ReportedModel != "reported-b" {
		t.Fatalf("attempt evidence = %+v", record.Attempts)
	}

	// Matching evidence delivers the tool and marks execution pending
	// verification, never success.
	backend2 := &protocolBackend{response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
	backend2.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
	traceDir2 := t.TempDir()
	handler2 := NewHandler(Config{Backend: backend2, TraceDir: traceDir2})
	recOK := post(t, handler2, "/v1/messages", body, "X-NeoSwitch-Mode", "strict")
	if recOK.Code != http.StatusOK {
		t.Fatalf("matching evidence status = %d %s", recOK.Code, recOK.Body)
	}
	meta := bodyMap(t, recOK.Body.String())["neoswitch"].(map[string]any)
	if !diagnosticsContain(meta, protocol.ReasonExecutionUnknown) {
		t.Fatalf("tool delivery must report pending execution verification: %v", meta)
	}
	record2, err := protocol.NewTraceStore(traceDir2).Load(recOK.Header().Get(protocol.TraceHeader))
	if err != nil {
		t.Fatalf("load trace2: %v", err)
	}
	if len(record2.Actions) != 1 || record2.Actions[0].Delivery != "delivered" || record2.Actions[0].Result != "unknown" {
		t.Fatalf("actions = %+v", record2.Actions)
	}
	if record2.ExternalAcceptance != nil {
		t.Fatalf("proxy must not record external acceptance: %+v", record2.ExternalAcceptance)
	}
}

func TestStreamStrictBuffersToolBatchUntilTerminal(t *testing.T) {
	toolReq := `{"model":"alias","max_tokens":32,"stream":true,"output_config":{"effort":"high"},"tools":[{"name":"Read","description":"read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],"messages":[{"role":"user","content":"hi"}]}`

	t.Run("normal terminal delivers after text and ends once", func(t *testing.T) {
		traceDir := t.TempDir()
		backend := &protocolBackend{chunks: []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "Reading."}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": "a.go"}}}}}, FinishReason: genai.FinishReasonStop}},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 12, CandidatesTokenCount: 5}},
		}}
		handler := NewHandler(Config{Backend: backend, TraceDir: traceDir})
		rec := post(t, handler, "/v1/messages", toolReq, "X-NeoSwitch-Mode", "strict")
		if rec.Code != http.StatusOK {
			t.Fatalf("strict stream status = %d %s", rec.Code, rec.Body)
		}
		events := parseSSE(t, rec.Body.String())
		if strings.Count(names(events), "message_stop") != 1 {
			t.Fatalf("message_stop count: %s", names(events))
		}
		// Text may stream before terminal validation, while the tool block must
		// appear only at the end, after all deltas and before message_delta.
		var toolIdx, textIdx, deltaIdx int
		for i, e := range events {
			switch {
			case e.name == "content_block_start" && e.data["content_block"].(map[string]any)["type"] == "tool_use":
				toolIdx = i
			case e.name == "content_block_delta" && e.data["delta"].(map[string]any)["text"] == "Reading.":
				textIdx = i
			case e.name == "message_delta":
				deltaIdx = i
			}
		}
		if textIdx == 0 || toolIdx == 0 || toolIdx >= deltaIdx {
			t.Fatalf("event order text=%d tool=%d message_delta=%d: %s", textIdx, toolIdx, deltaIdx, names(events))
		}
		delta := events[deltaIdx].data["delta"].(map[string]any)
		meta := delta["neoswitch"].(map[string]any)
		if !diagnosticsContain(meta, protocol.ReasonExecutionUnknown) {
			t.Fatalf("message_delta metadata missing execution pending diagnostic: %v", meta)
		}
		if _, ok := events[0].data["message"].(map[string]any)["neoswitch"]; !ok {
			t.Fatalf("message_start metadata missing: %v", events[0].data)
		}
		record, err := protocol.NewTraceStore(traceDir).Load(rec.Header().Get(protocol.TraceHeader))
		if err != nil {
			t.Fatalf("load trace: %v", err)
		}
		if len(record.Actions) != 1 || record.Actions[0].Delivery != "delivered" || record.Actions[0].Result != "unknown" {
			t.Fatalf("actions = %+v", record.Actions)
		}
	})

	redFailureCases := []struct {
		name       string
		chunks     []*genai.GenerateContentResponse
		streamErr  error
		reason     string
		wantTool   bool
		wantAction string
	}{
		{
			name: "truncation withholds tool batch",
			chunks: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": "a.go"}}}}}, FinishReason: genai.FinishReasonMaxTokens}}},
			},
			reason: protocol.ReasonUpstreamTruncated, wantTool: true, wantAction: "withheld",
		},
		{
			name: "refusal withholds tool batch",
			chunks: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": "a.go"}}}}}, FinishReason: genai.FinishReasonSafety}}},
			},
			reason: protocol.ReasonUpstreamRefused, wantTool: true, wantAction: "withheld",
		},
		{
			name: "usage only stream has no normal completion",
			chunks: []*genai.GenerateContentResponse{
				{UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 12, CandidatesTokenCount: 0}},
			},
			reason: protocol.ReasonMissingTerminal,
		},
		{
			name: "prose without explicit terminal has no normal completion",
			chunks: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{Content: genai.NewContentFromText("partial", genai.RoleModel)}}},
			},
			reason: protocol.ReasonMissingTerminal,
		},
		{
			name: "empty answer has no normal completion",
			chunks: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "   "}}}, FinishReason: genai.FinishReasonStop}}},
			},
			reason: protocol.ReasonEmptyAnswer,
		},
		{
			name: "error after buffered tool withholds tool batch",
			chunks: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": "a.go"}}}}}}}},
			},
			streamErr: &translate.UpstreamError{Reason: "upstream failed mid-stream"},
			reason:    protocol.ReasonUpstreamError, wantTool: true, wantAction: "withheld",
		},
	}
	for _, tc := range redFailureCases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &protocolBackend{chunks: tc.chunks, err: tc.streamErr}
			handler := NewHandler(Config{Backend: backend})
			rec := post(t, handler, "/v1/messages", toolReq, "X-NeoSwitch-Mode", "strict")
			if rec.Code != http.StatusOK {
				// Early errors before the stream opens use the HTTP error shape.
				t.Fatalf("unexpected pre-stream status %d %s", rec.Code, rec.Body)
			}
			events := parseSSE(t, rec.Body.String())
			if strings.Contains(names(events), "message_stop") {
				t.Fatalf("failed stream must not emit message_stop: %s", names(events))
			}
			if tc.wantTool && strings.Contains(rec.Body.String(), `"type":"tool_use"`) {
				t.Fatalf("failed stream must withhold tool blocks: %s", rec.Body)
			}
			var errorCode string
			for _, e := range events {
				if e.name == "error" {
					errObj := e.data["error"].(map[string]any)
					errorCode, _ = errObj["reason_code"].(string)
				}
			}
			if errorCode != tc.reason {
				t.Fatalf("SSE error reason = %q, want %q; events=%s body=%s", errorCode, tc.reason, names(events), rec.Body)
			}
		})
	}
}

func TestStrictToolChoiceViolationWithholdsBatch(t *testing.T) {
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tool_choice":{"type":"tool","name":"Read"},"tools":[
		{"name":"Read","description":"read","input_schema":{"type":"object"}},
		{"name":"Write","description":"write","input_schema":{"type":"object"}}
	],"messages":[{"role":"user","content":"hi"}]}`
	backend := &protocolBackend{response: toolResponse("Write", map[string]any{}, genai.FinishReasonStop)}
	handler := NewHandler(Config{Backend: backend})
	rec := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("tool choice violation status = %d %s", rec.Code, rec.Body)
	}
	errObj := errorFields(t, bodyMap(t, rec.Body.String()))
	if errObj["reason_code"] != protocol.ReasonToolChoiceViolation {
		t.Fatalf("tool choice error = %v", errObj)
	}
	if strings.Contains(rec.Body.String(), "tool_use") {
		t.Fatalf("violating batch must not be delivered: %s", rec.Body)
	}
}

func TestStrictReplaySharesTurnAndToolIDsOnlyForSameLogicalTurn(t *testing.T) {
	t.Setenv("NEOSWITCH_RETRY_PICKUP", "5m")
	backend := &protocolBackend{response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
	backend.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
	traceDir := t.TempDir()
	handler := NewHandler(Config{Backend: backend, TraceDir: traceDir})
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","description":"read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],"messages":[{"role":"user","content":"hi"}]}`

	headers := []string{
		"X-NeoSwitch-Mode", "strict",
		"X-Claude-Code-Session-Id", "session-1",
		"X-Claude-Code-Request-Class", "main",
	}
	first := post(t, handler, "/v1/messages", body, headers...)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d %s", first.Code, first.Body)
	}
	firstID := first.Header().Get(protocol.TraceHeader)
	firstReq := first.Header().Get(protocol.RequestHeader)
	firstToolID := firstToolUseID(t, first.Body.String())

	// Same request again: a retry attaches to the same logical turn with a new
	// request ID and the same external tool ID.
	second := post(t, handler, "/v1/messages", body, headers...)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d %s", second.Code, second.Body)
	}
	if second.Header().Get(protocol.TraceHeader) != firstID {
		t.Fatalf("retry turn id = %q, want %q", second.Header().Get(protocol.TraceHeader), firstID)
	}
	if second.Header().Get(protocol.RequestHeader) == firstReq {
		t.Fatalf("retry must get a new request id, still %q", firstReq)
	}
	if got := firstToolUseID(t, second.Body.String()); got != firstToolID {
		t.Fatalf("retry tool id = %q, want %q", got, firstToolID)
	}
	record, err := protocol.NewTraceStore(traceDir).Load(firstID)
	if err != nil {
		t.Fatalf("load trace: %v", err)
	}
	if len(record.Requests) != 2 || len(record.Attempts) != 2 || record.Usage.UpstreamAttempts != 2 {
		t.Fatalf("shared logical turn = requests:%d attempts:%d usage:%+v", len(record.Requests), len(record.Attempts), record.Usage)
	}

	// Changing effort, output limit, or task identity starts a new logical turn
	// with a new tool ID.
	variants := []struct {
		name    string
		body    string
		headers []string
	}{
		{"effort change", strings.Replace(body, `"effort":"high"`, `"effort":"low"`, 1), headers},
		{"max_tokens change", strings.Replace(body, `"max_tokens":32`, `"max_tokens":64`, 1), headers},
		{"task id change", body, append(append([]string{}, headers...), "X-NeoSwitch-Task-Id", "task-2")},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(t, handler, "/v1/messages", tc.body, tc.headers...)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d %s", rec.Code, rec.Body)
			}
			if rec.Header().Get(protocol.TraceHeader) == firstID {
				t.Fatalf("changed request attached to old turn %q", firstID)
			}
			if got := firstToolUseID(t, rec.Body.String()); got == firstToolID {
				t.Fatalf("changed request reused old tool id %q", got)
			}
		})
	}

	// Without any stable session or task identifier, a repeated identical
	// request after tool actions were delivered is not blindly regenerated: it
	// reports execution_status_pending_verification and makes no upstream call.
	// JSON and streaming delivery paths share the same guard.
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run("anonymous repeated delivery "+name, func(t *testing.T) {
			backend := &protocolBackend{response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
			reqBody := body
			if stream {
				backend.chunks = []*genai.GenerateContentResponse{toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
				reqBody = strings.Replace(body, `"max_tokens":32,`, `"max_tokens":32,"stream":true,`, 1)
			}
			backend.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
			handler := NewHandler(Config{Backend: backend})
			first := post(t, handler, "/v1/messages", reqBody, "X-NeoSwitch-Mode", "strict")
			if first.Code != http.StatusOK {
				t.Fatalf("first status = %d %s", first.Code, first.Body)
			}
			second := post(t, handler, "/v1/messages", reqBody, "X-NeoSwitch-Mode", "strict")
			if second.Code != http.StatusConflict {
				t.Fatalf("anonymous retry status = %d, want 409; %s", second.Code, second.Body)
			}
			errObj := errorFields(t, bodyMap(t, second.Body.String()))
			if errObj["reason_code"] != protocol.ReasonExecutionUnknown || errObj["stage"] != protocol.StageDelivery || errObj["retryable"] != false {
				t.Fatalf("anonymous retry error = %v", errObj)
			}
			if backend.calls != 1 {
				t.Fatalf("anonymous retry called backend %d times, want 1", backend.calls)
			}
			if strings.Contains(second.Body.String(), `"tool_use"`) {
				t.Fatalf("pending-verification response must not deliver tools: %s", second.Body)
			}
			if second.Header().Get(protocol.TraceHeader) == first.Header().Get(protocol.TraceHeader) {
				t.Fatalf("pending-verification response must be its own trace, reused %q", first.Header().Get(protocol.TraceHeader))
			}
		})
	}

	// A text-only anonymous answer delivered no actions, so a retry is allowed.
	textBackend := &protocolBackend{response: textResponse("hello")}
	textHandler := NewHandler(Config{Backend: textBackend})
	for i := 0; i < 2; i++ {
		rec := post(t, textHandler, "/v1/messages", `{"model":"alias","max_tokens":16,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`, "X-NeoSwitch-Mode", "strict")
		if rec.Code != http.StatusOK {
			t.Fatalf("anonymous text request %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if textBackend.calls != 2 {
		t.Fatalf("anonymous text retries = %d calls, want 2", textBackend.calls)
	}

	// Explicit different task IDs are independent new tasks and get fresh tool
	// IDs even after another task delivered actions.
	taskIDBackend := &protocolBackend{response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop)}
	taskIDBackend.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
	taskIDHandler := NewHandler(Config{Backend: taskIDBackend})
	taskA := post(t, taskIDHandler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict", protocol.TaskHeader, "task-a")
	taskB := post(t, taskIDHandler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict", protocol.TaskHeader, "task-b")
	if taskA.Code != http.StatusOK || taskB.Code != http.StatusOK {
		t.Fatalf("task statuses: %d %d", taskA.Code, taskB.Code)
	}
	if taskA.Header().Get(protocol.TraceHeader) == taskB.Header().Get(protocol.TraceHeader) {
		t.Fatalf("independent tasks shared a turn")
	}
	if firstToolUseID(t, taskA.Body.String()) == firstToolUseID(t, taskB.Body.String()) {
		t.Fatalf("independent new tasks must get new tool IDs")
	}
	if taskIDBackend.calls != 2 {
		t.Fatalf("independent tasks backend calls = %d, want 2", taskIDBackend.calls)
	}

	// With an explicit strict task ID and no session, streamed and non-stream
	// requests of the same task are the same logical turn.
	taskHeaders := []string{"X-NeoSwitch-Mode", "strict", "X-NeoSwitch-Task-Id", "task-shared"}
	taskBackend := &protocolBackend{
		response: toolResponse("Read", map[string]any{"file_path": "a.go"}, genai.FinishReasonStop),
		chunks: []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": "a.go"}}}}}, FinishReason: genai.FinishReasonStop}}},
		},
	}
	taskHandler := NewHandler(Config{Backend: taskBackend})
	nonstream := post(t, taskHandler, "/v1/messages", body, taskHeaders...)
	streamBody := strings.Replace(body, `"max_tokens":32,`, `"max_tokens":32,"stream":true,`, 1)
	streamed := post(t, taskHandler, "/v1/messages", streamBody, taskHeaders...)
	if streamed.Code != http.StatusOK {
		t.Fatalf("task stream status = %d %s", streamed.Code, streamed.Body)
	}
	if streamed.Header().Get(protocol.TraceHeader) != nonstream.Header().Get(protocol.TraceHeader) {
		t.Fatalf("stream/non-stream turns differ for same strict task: %q vs %q", streamed.Header().Get(protocol.TraceHeader), nonstream.Header().Get(protocol.TraceHeader))
	}
	streamToolID := streamToolUseID(t, streamed.Body.String())
	if streamToolID != firstToolUseID(t, nonstream.Body.String()) {
		t.Fatalf("stream/non-stream tool ids differ for same strict task: %q vs %q", streamToolID, firstToolUseID(t, nonstream.Body.String()))
	}
}

func firstToolUseID(t *testing.T, body string) string {
	t.Helper()
	var response map[string]any
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	blocks, _ := response["content"].([]any)
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if block["type"] == "tool_use" {
			id, _ := block["id"].(string)
			return id
		}
	}
	t.Fatalf("no tool_use in response: %s", body)
	return ""
}

func streamToolUseID(t *testing.T, body string) string {
	t.Helper()
	for _, event := range parseSSE(t, body) {
		if event.name != "content_block_start" {
			continue
		}
		block, _ := event.data["content_block"].(map[string]any)
		if block["type"] == "tool_use" {
			id, _ := block["id"].(string)
			return id
		}
	}
	t.Fatalf("no tool_use in stream: %s", body)
	return ""
}

func TestToolLinksRecordGeneratedPendingAndReceiptResult(t *testing.T) {
	traceDir := t.TempDir()
	backend := &protocolBackend{response: &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{ID: "call-up-1", Name: "Read", Args: map[string]any{"file_path": "a.go"}},
			}}},
			FinishReason: genai.FinishReasonStop,
		}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 12, CandidatesTokenCount: 5, CachedContentTokenCount: 2},
	}}
	backend.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
	handler := NewHandler(Config{Backend: backend, TraceDir: traceDir})
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],"messages":[{"role":"user","content":"hi"}]}`
	headers := []string{"X-NeoSwitch-Mode", "strict", "X-Claude-Code-Session-Id", "session-links"}
	first := post(t, handler, "/v1/messages", body, headers...)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d %s", first.Code, first.Body)
	}
	toolID := firstToolUseID(t, first.Body.String())
	firstTraceID := first.Header().Get(protocol.TraceHeader)
	firstRec, err := protocol.NewTraceStore(traceDir).Load(firstTraceID)
	if err != nil {
		t.Fatalf("load first trace: %v", err)
	}
	if len(firstRec.ToolLinks) != 1 {
		t.Fatalf("first tool links = %+v, want 1 pending link", firstRec.ToolLinks)
	}
	link := firstRec.ToolLinks[0]
	if link.Tool != "Read" || link.Result != "pending" || !strings.HasPrefix(link.ClientRef, "client_") || !strings.HasPrefix(link.InternalRef, "internal_") || !strings.HasPrefix(link.UpstreamRef, "upstream_") {
		t.Fatalf("generated tool link = %+v", link)
	}
	rawFirst, err := os.ReadFile(filepath.Join(traceDir, firstTraceID+".json"))
	if err != nil {
		t.Fatalf("read first trace file: %v", err)
	}
	for _, secret := range []string{toolID, "call-up-1"} {
		if strings.Contains(string(rawFirst), secret) {
			t.Fatalf("trace leaked raw tool id %q: %s", secret, rawFirst)
		}
	}

	// The next request carries the exact client ID and an error receipt. The
	// trace maps the receipt back to the same redacted references.
	backend.response = textResponse("done")
	followUp := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"tool_use","id":"` + toolID + `","name":"Read","input":{"file_path":"a.go"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + toolID + `","content":"denied","is_error":true}]}]}`
	second := post(t, handler, "/v1/messages", followUp, headers...)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d %s", second.Code, second.Body)
	}
	secondRec, err := protocol.NewTraceStore(traceDir).Load(second.Header().Get(protocol.TraceHeader))
	if err != nil {
		t.Fatalf("load second trace: %v", err)
	}
	if len(secondRec.ToolLinks) != 1 {
		t.Fatalf("second tool links = %+v, want 1", secondRec.ToolLinks)
	}
	got := secondRec.ToolLinks[0]
	if got.ClientRef != link.ClientRef || got.InternalRef != link.InternalRef || got.UpstreamRef != link.UpstreamRef || got.Tool != "Read" || got.Result != "error" {
		t.Fatalf("receipt link = %+v, want same refs as %+v with result error", got, link)
	}
}

func TestTracePersistenceIsRedactedAndCLIReadable(t *testing.T) {
	const promptSecret = "PROMPT_SECRET_123456789"
	const argSecret = "ARG_SECRET_abcdefghi"
	const answerSecret = "ANSWER_SECRET_zzzzzzzz"
	traceDir := t.TempDir()
	backend := &protocolBackend{response: &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
				{Text: answerSecret},
				{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"file_path": argSecret}}},
			}},
			FinishReason: genai.FinishReasonStop,
		}},
	}}
	backend.onRequest = evidenceHook("sent-a", "sent-a", "sent-a")
	handler := NewHandler(Config{Backend: backend, TraceDir: traceDir})
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}],"messages":[{"role":"user","content":"` + promptSecret + `"}]}`
	rec := post(t, handler, "/v1/messages", body, "X-NeoSwitch-Mode", "strict")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	turnID := rec.Header().Get(protocol.TraceHeader)
	if !protocol.ValidTraceID(turnID) {
		t.Fatalf("invalid trace id %q", turnID)
	}
	path := filepath.Join(traceDir, turnID+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace file: %v", err)
	}
	for _, secret := range []string{promptSecret, argSecret, answerSecret, "sk-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("trace file leaked %q", secret)
		}
	}
	if !strings.Contains(string(raw), turnID) || !strings.Contains(string(raw), protocol.PolicyRev) {
		t.Fatalf("trace file missing expected metadata: %s", raw)
	}
	record, err := protocol.NewTraceStore(traceDir).Load(turnID)
	if err != nil {
		t.Fatalf("load trace: %v", err)
	}
	if record.Mode != protocol.ModeStrict || record.Usage.UpstreamAttempts != 1 {
		t.Fatalf("record = %+v", record)
	}
}

func TestNonStreamTerminationAndEmptyAnswer(t *testing.T) {
	body := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`
	toolBody := `{"model":"alias","max_tokens":32,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name       string
		body       string
		response   *genai.GenerateContentResponse
		mode       string
		wantStatus int
		reason     string
	}{
		{
			name: "strict missing terminal",
			body: body, mode: "strict", wantStatus: http.StatusBadGateway, reason: protocol.ReasonMissingTerminal,
			response: &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: genai.NewContentFromText("partial", genai.RoleModel)}}},
		},
		{
			name: "strict empty answer",
			body: body, mode: "strict", wantStatus: http.StatusBadGateway, reason: protocol.ReasonEmptyAnswer,
			response: &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel}, FinishReason: genai.FinishReasonStop}}},
		},
		{
			name: "strict truncated tool batch withheld",
			body: toolBody, mode: "strict", wantStatus: http.StatusBadGateway, reason: protocol.ReasonUpstreamTruncated,
			response: toolResponse("Read", map[string]any{}, genai.FinishReasonMaxTokens),
		},
		{
			name: "strict refused tool batch withheld",
			body: toolBody, mode: "strict", wantStatus: http.StatusBadGateway, reason: protocol.ReasonUpstreamRefused,
			response: toolResponse("Read", map[string]any{}, genai.FinishReasonSafety),
		},
		{
			name: "compat keeps empty refusal terminal",
			body: body, mode: "compat", wantStatus: http.StatusOK, reason: "",
			response: &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSafety}}, PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &protocolBackend{response: tc.response}
			handler := NewHandler(Config{Backend: backend})
			rec := post(t, handler, "/v1/messages", tc.body, "X-NeoSwitch-Mode", tc.mode)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.reason != "" {
				if got := rec.Header().Get(protocol.ReasonHeader); got != tc.reason {
					t.Fatalf("reason header = %q, want %q; body=%s", got, tc.reason, rec.Body)
				}
				if strings.Contains(rec.Body.String(), "tool_use") {
					t.Fatalf("failed response delivered tool content: %s", rec.Body)
				}
			}
		})
	}
}
