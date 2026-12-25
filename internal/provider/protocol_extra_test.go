package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

func extraLayeredRequest(req translate.Request, mode protocol.Mode, effort string, level genai.ThinkingLevel) translate.Request {
	req.Mode = mode
	req.PolicyRev = protocol.PolicyRev
	req.RequestedModel = "alias-a"
	req.RequestedEffort = effort
	req.ThinkingLevel = level
	req.Purpose = "main"
	req.Trace = protocol.NewTurn(mode, protocol.PolicyRev, req.RequestedModel, effort, "main")
	return req
}

func extraStrictParseOptions(decls ...*genai.FunctionDeclaration) answerParseOptions {
	names := map[string]struct{}{}
	for _, decl := range decls {
		names[decl.Name] = struct{}{}
	}
	opts := answerParseOptions{strict: true, names: names, hasTools: len(decls) > 0, toolChoiceMode: "auto"}
	if len(decls) > 0 {
		opts.schemas = translate.ToolInputSchemas(&genai.GenerateContentConfig{
			Tools: []*genai.Tool{{FunctionDeclarations: decls}},
		})
	}
	return opts
}

func extraReadDecl() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: "Read"}
}

func extraWriteDecl() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: "Write"}
}

func extraStrictParseError(t *testing.T, raw string, opts answerParseOptions) *protocol.Error {
	t.Helper()
	_, _, err := parseAnswerDetailWithOptions(raw, acp.StopReasonEndTurn, opts)
	if err == nil {
		t.Fatalf("expected strict parse error for %q, got nil", raw)
	}
	var perr *protocol.Error
	if !errors.As(err, &perr) {
		t.Fatalf("expected *protocol.Error for %q, got %T %v", raw, err, err)
	}
	return perr
}

func TestACPStrictParseEnvelopeShapesAndDeterministicIDs(t *testing.T) {
	read := extraReadDecl()
	opts := extraStrictParseOptions(read)

	// Deterministic local IDs: omitted explicit IDs derive the same external
	// tool ID on every parse and stay distinct across parallel calls.
	raw := `{"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Read","input":{"file_path":"b.go"}}]}`
	parts1, _, err := parseAnswerDetailWithOptions(raw, acp.StopReasonEndTurn, opts)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	parts2, _, err := parseAnswerDetailWithOptions(raw, acp.StopReasonEndTurn, opts)
	if err != nil {
		t.Fatalf("parse again: %v", err)
	}
	if len(parts1) != 2 || len(parts2) != 2 {
		t.Fatalf("parts = %d / %d, want 2 tool calls", len(parts1), len(parts2))
	}
	id0, id1 := parts1[0].FunctionCall.ID, parts1[1].FunctionCall.ID
	if !strings.HasPrefix(id0, "acp_tool_0_") || !strings.HasPrefix(id1, "acp_tool_1_") || id0 == id1 {
		t.Fatalf("deterministic IDs = %q / %q", id0, id1)
	}
	if id0 != parts2[0].FunctionCall.ID || id1 != parts2[1].FunctionCall.ID {
		t.Fatalf("IDs are not deterministic across parses: %q/%q vs %q/%q", id0, id1, parts2[0].FunctionCall.ID, parts2[1].FunctionCall.ID)
	}

	// Explicit distinct IDs are preserved; identical explicit IDs or identical
	// calls without distinct explicit IDs reject the whole batch.
	explicit := `{"tool_uses":[{"id":"call_a","name":"Read","input":{"file_path":"a.go"}},{"id":"call_b","name":"Read","input":{"file_path":"b.go"}}]}`
	explicitParts, _, err := parseAnswerDetailWithOptions(explicit, acp.StopReasonEndTurn, opts)
	if err != nil || len(explicitParts) != 2 || explicitParts[0].FunctionCall.ID != "call_a" || explicitParts[1].FunctionCall.ID != "call_b" {
		t.Fatalf("explicit IDs = %+v err=%v", explicitParts, err)
	}
	dupSameID := `{"tool_uses":[{"id":"same","name":"Read","input":{"file_path":"a.go"}},{"id":"same","name":"Read","input":{"file_path":"b.go"}}]}`
	if perr := extraStrictParseError(t, dupSameID, opts); perr.ReasonCode != protocol.ReasonDuplicateToolCall || perr.Stage != protocol.StageTool {
		t.Fatalf("duplicate explicit ID = %s/%s", perr.ReasonCode, perr.Stage)
	}
	dupNoID := `{"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Read","input":{"file_path":"a.go"}}]}`
	if perr := extraStrictParseError(t, dupNoID, opts); perr.ReasonCode != protocol.ReasonDuplicateToolCall || perr.Stage != protocol.StageTool {
		t.Fatalf("duplicate call = %s/%s", perr.ReasonCode, perr.Stage)
	}
	// The same call with distinct explicit IDs is allowed.
	sameArgsDistinctIDs := `{"tool_uses":[{"id":"c1","name":"Read","input":{"file_path":"a.go"}},{"id":"c2","name":"Read","input":{"file_path":"a.go"}}]}`
	if parts, _, err := parseAnswerDetailWithOptions(sameArgsDistinctIDs, acp.StopReasonEndTurn, opts); err != nil || len(parts) != 2 {
		t.Fatalf("identical calls with distinct IDs: parts=%+v err=%v", parts, err)
	}

	// Whole-envelope shape rejection.
	shapeCases := map[string]struct {
		raw    string
		reason string
	}{
		"multiple objects":      {`{"text":"a"}{"text":"b"}`, protocol.ReasonMultipleEnvelopes},
		"trailing content":      {`{"text":"a"} extra`, protocol.ReasonTrailingContent},
		"unknown top field":     {`{"text":"a","extra":1}`, protocol.ReasonToolBatchRejected},
		"unknown tool field":    {`{"tool_use":{"name":"Read","input":{},"extra":1}}`, protocol.ReasonToolBatchRejected},
		"empty tool name":       {`{"tool_use":{"name":"","input":{}}}`, protocol.ReasonToolBatchRejected},
		"non-object tool input": {`{"tool_use":{"name":"Read","input":"not-an-object"}}`, protocol.ReasonToolBatchRejected},
	}
	for name, tc := range shapeCases {
		t.Run(name, func(t *testing.T) {
			perr := extraStrictParseError(t, tc.raw, opts)
			if perr.ReasonCode != tc.reason || perr.Stage != protocol.StageTool {
				t.Fatalf("error = %s/%s, want %s/tool", perr.ReasonCode, perr.Stage, tc.reason)
			}
		})
	}

	// Tool choice and declaration enforcement happens after whole-batch parse.
	onlyRead := map[string]struct{}{"Read": {}}
	noneOpts := answerParseOptions{strict: true, names: onlyRead, hasTools: true, toolChoiceMode: "none"}
	if perr := extraStrictParseError(t, `{"tool_use":{"name":"Read","input":{}}}`, noneOpts); perr.ReasonCode != protocol.ReasonToolChoiceViolation || perr.Stage != protocol.StageTool {
		t.Fatalf("tool_choice none = %s/%s", perr.ReasonCode, perr.Stage)
	}
	if parts, _, err := parseAnswerDetailWithOptions(`{"text":"hi"}`, acp.StopReasonEndTurn, noneOpts); err != nil || partsText(parts) != "hi" {
		t.Fatalf("tool_choice none with text: parts=%+v err=%v", parts, err)
	}
	anyOpts := answerParseOptions{strict: true, names: onlyRead, hasTools: true, toolChoiceMode: "any"}
	if perr := extraStrictParseError(t, `{"text":"hi"}`, anyOpts); perr.ReasonCode != protocol.ReasonToolChoiceViolation || perr.Stage != protocol.StageTool {
		t.Fatalf("tool_choice any with text = %s/%s", perr.ReasonCode, perr.Stage)
	}
	toolOpts := answerParseOptions{strict: true, names: map[string]struct{}{"Read": {}, "Write": {}}, hasTools: true, toolChoiceMode: "tool", toolChoiceTarget: "Write"}
	if perr := extraStrictParseError(t, `{"tool_use":{"name":"Read","input":{}}}`, toolOpts); perr.ReasonCode != protocol.ReasonToolChoiceViolation || perr.Stage != protocol.StageTool {
		t.Fatalf("tool_choice tool mismatch = %s/%s", perr.ReasonCode, perr.Stage)
	}
	noTools := answerParseOptions{strict: true, hasTools: false, toolChoiceMode: "auto"}
	if perr := extraStrictParseError(t, `{"tool_use":{"name":"Read","input":{}}}`, noTools); perr.ReasonCode != protocol.ReasonToolNotOffered || perr.Stage != protocol.StageTool {
		t.Fatalf("undeclared call without tools = %s/%s", perr.ReasonCode, perr.Stage)
	}
	if perr := extraStrictParseError(t, `{"tool_use":{"name":"Read","input":{}}}`, extraStrictParseOptions(extraWriteDecl())); perr.ReasonCode != protocol.ReasonToolNotOffered || perr.Stage != protocol.StageTool {
		t.Fatalf("call outside declarations = %s/%s", perr.ReasonCode, perr.Stage)
	}

	// Schema validation rejects the whole batch with no argument values echoed.
	schemaDecl := &genai.FunctionDeclaration{
		Name: "Read",
		ParametersJsonSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"count": map[string]any{"type": "integer"},
			},
			"required": []any{"count"},
		},
	}
	schemaOpts := extraStrictParseOptions(schemaDecl)
	perr := extraStrictParseError(t, `{"tool_use":{"name":"Read","input":{"file_path":"secret-path"}}}`, schemaOpts)
	if perr.ReasonCode != protocol.ReasonToolBatchRejected || perr.Stage != protocol.StageTool {
		t.Fatalf("schema mismatch = %s/%s", perr.ReasonCode, perr.Stage)
	}
	if strings.Contains(perr.Message, "secret-path") {
		t.Fatalf("schema error leaked argument value: %s", perr.Message)
	}
	if parts, _, err := parseAnswerDetailWithOptions(`{"tool_use":{"name":"Read","input":{"count":3}}}`, acp.StopReasonEndTurn, schemaOpts); err != nil || len(parts) != 1 {
		t.Fatalf("valid schema call: parts=%+v err=%v", parts, err)
	}

	// Empty object and empty answer.
	if perr := extraStrictParseError(t, `{}`, opts); perr.ReasonCode != protocol.ReasonEmptyAnswer || perr.Stage != protocol.StageTermination {
		t.Fatalf("empty object = %s/%s", perr.ReasonCode, perr.Stage)
	}
}

func TestACPAnswerPartsStrictTerminalClassification(t *testing.T) {
	opts := extraStrictParseOptions(extraReadDecl())
	names := map[string]struct{}{"Read": {}}
	cases := []struct {
		name   string
		raw    string
		stop   acp.StopReason
		reason string
		stage  string
	}{
		{"missing stop", `{"text":"hi"}`, "", protocol.ReasonMissingTerminal, protocol.StageTermination},
		{"unknown stop", `{"text":"hi"}`, acp.StopReason("weird"), protocol.ReasonMissingTerminal, protocol.StageTermination},
		{"cancelled", `{"text":"hi"}`, acp.StopReasonCancelled, protocol.ReasonUpstreamCancelled, protocol.StageTermination},
		{"truncated", `{"text":"hi"}`, acp.StopReasonMaxTokens, protocol.ReasonUpstreamTruncated, protocol.StageTermination},
		{"refusal", ``, acp.StopReasonRefusal, protocol.ReasonUpstreamRefused, protocol.StageTermination},
		{"empty answer", ``, acp.StopReasonEndTurn, protocol.ReasonEmptyAnswer, protocol.StageTermination},
		{"tool after prose", `Here.{"tool_use":{"name":"Read","input":{"file_path":"a.go"}}}`, acp.StopReasonEndTurn, protocol.ReasonToolBatchRejected, protocol.StageTool},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := acpAnswerPartsDetailWithOptions(tc.raw, acp.PromptResponse{StopReason: tc.stop}, names, opts)
			assertProtocolError(t, err, tc.reason, tc.stage)
		})
	}

	// Compat keeps returning an empty refusal as a normal empty result.
	parts, _, err := acpAnswerPartsDetailWithOptions("", acp.PromptResponse{StopReason: acp.StopReasonRefusal}, names, answerParseOptions{names: names})
	if err != nil || len(parts) != 0 {
		t.Fatalf("compat refusal = parts:%+v err:%v", parts, err)
	}
}

func TestACPStrictBatchRejectionsAndTailRepairs(t *testing.T) {
	t.Run("tool after prose rejected without repair", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool-after-prose")
		req := tracedToolsRequest(protocol.ModeStrict, "Update the fixture item.", "fixture_update")
		parts, _, err := answerParts(t, a, req, false)
		if err == nil {
			t.Fatalf("tool after prose must not be delivered: %+v", parts)
		}
		assertProtocolError(t, err, protocol.ReasonToolBatchRejected, protocol.StageTool)
		if got := snapshotAttempts(req); len(got) != 1 {
			t.Fatalf("strict must not run a model repair prompt: %+v", got)
		}
	})

	t.Run("missing terminal", func(t *testing.T) {
		a := newFakeACP(t, "strict-no-terminal")
		req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
		_, _, err := answerParts(t, a, req, false)
		assertProtocolError(t, err, protocol.ReasonMissingTerminal, protocol.StageTermination)
		if got := snapshotAttempts(req); len(got) != 1 || got[0].Termination != "missing" || got[0].ReasonCode != protocol.ReasonMissingTerminal {
			t.Fatalf("attempt = %+v", got)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		a := newFakeACP(t, "strict-refusal")
		req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
		_, _, err := answerParts(t, a, req, false)
		assertProtocolError(t, err, protocol.ReasonUpstreamRefused, protocol.StageTermination)
	})

	t.Run("tool success deterministic IDs", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool")
		req := tracedToolsRequest(protocol.ModeStrict, "read a.go", "Read")
		parts, _, err := answerParts(t, a, req, false)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Read" {
			t.Fatalf("parts = %+v", parts)
		}
		id := parts[0].FunctionCall.ID
		if !strings.HasPrefix(id, "acp_tool_0_") {
			t.Fatalf("tool ID = %q, want deterministic local ID", id)
		}
		req2 := tracedToolsRequest(protocol.ModeStrict, "read a.go", "Read")
		a2 := newFakeACP(t, "strict-tool")
		parts2, _, err := answerParts(t, a2, req2, false)
		if err != nil || len(parts2) != 1 || parts2[0].FunctionCall.ID != id {
			t.Fatalf("second parse ID = %+v err=%v, want %q", parts2, err, id)
		}
	})

	t.Run("parallel tools distinct IDs", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool-parallel")
		req := tracedToolsRequest(protocol.ModeStrict, "read both", "Read")
		parts, _, err := answerParts(t, a, req, false)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		var ids []string
		for _, part := range parts {
			if part.FunctionCall != nil {
				ids = append(ids, part.FunctionCall.ID)
			}
		}
		if len(ids) != 2 || !strings.HasPrefix(ids[0], "acp_tool_0_") || !strings.HasPrefix(ids[1], "acp_tool_1_") || ids[0] == ids[1] {
			t.Fatalf("parallel IDs = %v", ids)
		}
	})

	t.Run("unoffered tool", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool")
		req := tracedACPRequest(protocol.ModeStrict, "read a.go", "high", genai.ThinkingLevelHigh)
		_, _, err := answerParts(t, a, req, false)
		assertProtocolError(t, err, protocol.ReasonToolNotOffered, protocol.StageTool)

		req2 := tracedToolsRequest(protocol.ModeStrict, "run", "Bash")
		a2 := newFakeACP(t, "strict-tool")
		_, _, err = answerParts(t, a2, req2, false)
		assertProtocolError(t, err, protocol.ReasonToolNotOffered, protocol.StageTool)
	})

	t.Run("tool choice mismatch", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool")
		req := tracedToolsRequest(protocol.ModeStrict, "write", "Read", "Write")
		req.Config.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode: genai.FunctionCallingConfigModeAny, AllowedFunctionNames: []string{"Write"},
		}}
		_, _, err := answerParts(t, a, req, false)
		assertProtocolError(t, err, protocol.ReasonToolChoiceViolation, protocol.StageTool)
		if got := snapshotAttempts(req); len(got) != 1 {
			t.Fatalf("attempts = %+v", got)
		}
	})

	t.Run("schema mismatch", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool")
		req := tracedToolsRequest(protocol.ModeStrict, "read a.go", "Read")
		req.Config.Tools[0].FunctionDeclarations[0].ParametersJsonSchema = map[string]any{
			"type":       "object",
			"properties": map[string]any{"count": map[string]any{"type": "integer"}},
			"required":   []any{"count"},
		}
		parts, _, err := answerParts(t, a, req, false)
		if err == nil {
			t.Fatalf("schema violation must not deliver tools: %+v", parts)
		}
		assertProtocolError(t, err, protocol.ReasonToolBatchRejected, protocol.StageTool)
	})

	t.Run("deterministic tail repair recorded locally", func(t *testing.T) {
		a := newFakeACP(t, "strict-tail-fix-extra-bracket")
		req := tracedToolsRequest(protocol.ModeStrict, "read a.go", "Read")
		parts, _, err := answerParts(t, a, req, false)
		if err != nil {
			t.Fatalf("deterministic tail repair must succeed: %v", err)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Read" {
			t.Fatalf("parts = %+v", parts)
		}
		if !hasDiagnosticCode(req.Trace, "local_repair") {
			t.Fatalf("missing local_repair diagnostic: %+v", req.Trace.Diagnostics())
		}
		snap := req.Trace.Snapshot()
		foundLocal := false
		for _, attempt := range snap.Attempts {
			if attempt.Origin == "local" && strings.Contains(attempt.RepairType, "extra_bracket") {
				foundLocal = true
				if attempt.BeforeDigest == "" || attempt.AfterDigest == "" {
					t.Fatalf("local repair attempt must keep digests: %+v", attempt)
				}
			}
		}
		if !foundLocal {
			t.Fatalf("missing local deterministic_tail:extra_bracket attempt: %+v", snap.Attempts)
		}
		if snap.Usage.UpstreamAttempts != 1 {
			t.Fatalf("local repair must not count as upstream attempt: %+v", snap.Usage)
		}
	})

	t.Run("write-like model repair denied", func(t *testing.T) {
		a := newFakeACP(t, "strict-tool-malformed-large-unfixable")
		req := tracedToolsRequest(protocol.ModeStrict, "write doc.md", "Write")
		parts, _, err := answerParts(t, a, req, false)
		if err == nil {
			t.Fatalf("write-like malformed batch must not be delivered: %+v", parts)
		}
		assertProtocolError(t, err, protocol.ReasonParamRepairDenied, protocol.StageTool)
		if got := snapshotAttempts(req); len(got) != 1 {
			t.Fatalf("strict must not add a model repair attempt: %+v", got)
		}
		if !hasDiagnosticCode(req.Trace, protocol.ReasonParamRepairDenied) {
			t.Fatalf("missing param_repair_denied diagnostic: %+v", req.Trace.Diagnostics())
		}
	})
}

func TestACPStrictAttachmentPreflightRejectsBeforeSending(t *testing.T) {
	t.Run("images disabled", func(t *testing.T) {
		a := newFakeACP(t, "strict-no-image")
		req := extraLayeredRequest(imageRequest(), protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
		_, err := a.Generate(context.Background(), req)
		assertProtocolError(t, err, protocol.ReasonAttachmentUnsupported, protocol.StageValidation)
		msg := err.Error()
		for _, want := range []string{
			"#1 attachment-1 type=image/png reason=image_prompt_capability_disabled",
			"#2 attachment-2 type=application/pdf reason=text_document_not_transferable",
			"#3 attachment-3 type=image/jpeg reason=image_prompt_capability_disabled",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
		if len(snapshotAttempts(req)) != 0 {
			t.Fatalf("rejected attachment request must send no prompt: %+v", snapshotAttempts(req))
		}
		snap := req.Trace.Snapshot()
		if len(snap.Attachments) != 3 || len(snap.InputPlan) != 3 {
			t.Fatalf("rejected plan not recorded: attachments=%d blocks=%d", len(snap.Attachments), len(snap.InputPlan))
		}
		for _, b := range snap.InputPlan {
			if b.Disposition != "not_sent" {
				t.Fatalf("rejected block = %+v, want not_sent", b)
			}
		}
		for _, att := range snap.Attachments {
			if att.Disposition != "omitted" || att.Reason == "" {
				t.Fatalf("rejected attachment = %+v, want omitted with reason", att)
			}
		}
	})

	t.Run("text document and binary", func(t *testing.T) {
		a := newFakeACP(t, "strict-ok")
		req := textRequest("check files")
		req.Contents = []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{
			{Text: "check files"},
			{InlineData: &genai.Blob{MIMEType: "text/plain", Data: []byte("hello")}},
			{InlineData: &genai.Blob{MIMEType: "application/octet-stream", Data: []byte{1, 2, 3}}},
			{InlineData: &genai.Blob{MIMEType: "image/png", Data: nil}},
		}}}
		req = extraLayeredRequest(req, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
		_, err := a.Generate(context.Background(), req)
		assertProtocolError(t, err, protocol.ReasonAttachmentUnsupported, protocol.StageValidation)
		msg := err.Error()
		for _, want := range []string{
			"#1 attachment-1 type=text/plain reason=text_document_not_transferable",
			"#2 attachment-2 type=application/octet-stream reason=binary_not_transferable",
			"#3 attachment-3 type=image/png reason=missing_attachment_data",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
		if len(snapshotAttempts(req)) != 0 {
			t.Fatalf("rejected attachment request must send no prompt: %+v", snapshotAttempts(req))
		}
	})
}

func TestACPCompatAttachmentAccounting(t *testing.T) {
	t.Run("images disabled", func(t *testing.T) {
		a := newFakeACP(t, "no-image")
		req := extraLayeredRequest(imageRequest(), protocol.ModeCompat, "high", genai.ThinkingLevelHigh)
		resp, err := a.Generate(context.Background(), req)
		if err != nil {
			t.Fatalf("compat must keep answering: %v", err)
		}
		if got := generatedText(t, resp); got != "text" {
			t.Fatalf("answer = %q, want text", got)
		}
		snap := req.Trace.Snapshot()
		if len(snap.Attachments) != 3 {
			t.Fatalf("attachments = %+v", snap.Attachments)
		}
		wantReasons := []string{"image_prompt_capability_disabled", "text_document_not_transferable", "image_prompt_capability_disabled"}
		for i, att := range snap.Attachments {
			if att.Disposition != "omitted" || att.Reason != wantReasons[i] {
				t.Fatalf("attachment %d = %+v, want omitted reason %q", i+1, att, wantReasons[i])
			}
		}
		if msgs := diagnosticMessages(req.Trace, protocol.ReasonAttachmentUnsupported); len(msgs) != 3 {
			t.Fatalf("attachment_unsupported diagnostics = %v, want 3", msgs)
		}
	})

	t.Run("images accepted", func(t *testing.T) {
		a := newFakeACP(t, "ok")
		req := extraLayeredRequest(imageRequest(), protocol.ModeCompat, "high", genai.ThinkingLevelHigh)
		if _, err := a.Generate(context.Background(), req); err != nil {
			t.Fatalf("generate: %v", err)
		}
		snap := req.Trace.Snapshot()
		if len(snap.Attachments) != 3 {
			t.Fatalf("attachments = %+v", snap.Attachments)
		}
		if snap.Attachments[0].Disposition != "delivered" || snap.Attachments[0].Segment != 1 {
			t.Fatalf("png attachment = %+v", snap.Attachments[0])
		}
		if snap.Attachments[1].Disposition != "omitted" || snap.Attachments[1].Reason != "text_document_not_transferable" {
			t.Fatalf("pdf attachment = %+v", snap.Attachments[1])
		}
		if snap.Attachments[2].Disposition != "delivered" || snap.Attachments[2].Segment != 1 {
			t.Fatalf("jpeg attachment = %+v", snap.Attachments[2])
		}
		if msgs := diagnosticMessages(req.Trace, protocol.ReasonAttachmentUnsupported); len(msgs) != 1 || !strings.Contains(msgs[0], "application/pdf") {
			t.Fatalf("attachment diagnostics = %v", msgs)
		}
	})
}

func TestACPStrictAttachmentPromptOwnershipAndTimeline(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "prompts.log")
	t.Setenv("FAKE_ACP_PROMPT_LOG", logPath)
	a := newFakeACP(t, "strict-ok")
	req := translate.Request{Contents: []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{
			{Text: "describe"},
			{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte("png")}},
		}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "Read", Args: map[string]any{"file_path": "a.jpg"}}}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID: "c1", Name: "Read", Response: map[string]any{"output": ""},
			Parts: []*genai.FunctionResponsePart{{InlineData: &genai.FunctionResponseBlob{MIMEType: "image/jpeg", Data: []byte("jpg")}}},
		}}}},
	}}
	req = extraLayeredRequest(req, protocol.ModeStrict, "high", genai.ThinkingLevelHigh)
	if _, err := a.Generate(context.Background(), req); err != nil {
		t.Fatalf("generate: %v", err)
	}
	ref := shortToolRef("c1", "Read")
	snap := req.Trace.Snapshot()
	if len(snap.Attachments) != 2 {
		t.Fatalf("attachments = %+v", snap.Attachments)
	}
	if snap.Attachments[0].Ownership != "message:M0001" || snap.Attachments[0].MIMEType != "image/png" ||
		snap.Attachments[0].Disposition != "delivered" || snap.Attachments[0].Segment != 1 || snap.Attachments[0].SizeBytes != 3 {
		t.Fatalf("first attachment = %+v", snap.Attachments[0])
	}
	if snap.Attachments[1].Ownership != "tool_result:"+ref || snap.Attachments[1].MIMEType != "image/jpeg" ||
		snap.Attachments[1].Disposition != "delivered" || snap.Attachments[1].Segment != 1 || snap.Attachments[1].SizeBytes != 3 {
		t.Fatalf("second attachment = %+v", snap.Attachments[1])
	}
	if len(snap.InputPlan) != 3 {
		t.Fatalf("input plan = %+v", snap.InputPlan)
	}
	if snap.InputPlan[0].Kind != "mixed" || len(snap.InputPlan[0].AttachmentRefs) != 1 || snap.InputPlan[0].AttachmentRefs[0] != "A0001" || snap.InputPlan[0].Disposition != "sent" {
		t.Fatalf("block 1 = %+v", snap.InputPlan[0])
	}
	if snap.InputPlan[1].Kind != "tool_call" || len(snap.InputPlan[1].ToolRefs) != 1 || snap.InputPlan[1].ToolRefs[0] != ref {
		t.Fatalf("block 2 = %+v", snap.InputPlan[1])
	}
	if snap.InputPlan[2].Kind != "tool_result" || len(snap.InputPlan[2].ToolRefs) != 1 || snap.InputPlan[2].ToolRefs[0] != ref ||
		len(snap.InputPlan[2].AttachmentRefs) != 1 || snap.InputPlan[2].AttachmentRefs[0] != "A0002" {
		t.Fatalf("block 3 = %+v", snap.InputPlan[2])
	}
	if len(snap.Segments) != 1 {
		t.Fatalf("segments = %+v", snap.Segments)
	}
	seg := snap.Segments[0]
	if seg.Terminal != "stop" || seg.ReasonCode != "" || len(seg.Refs) != 3 || len(seg.AttachmentRefs) != 2 || len(seg.ToolRefs) != 1 || seg.ToolRefs[0] != ref {
		t.Fatalf("segment = %+v", seg)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("prompt log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("prompt log lines = %v, want 1", lines)
	}
	wantTimeline := "img:image/png|call:" + ref + "|result:" + ref + "|img:image/jpeg"
	if !strings.HasSuffix(lines[0], " "+wantTimeline) {
		t.Fatalf("prompt log = %q, want suffix %q", lines[0], wantTimeline)
	}
}

func TestACPInputPlanMarkUnsentKeepsSentAndOmittedDistinct(t *testing.T) {
	plan := &acpInputPlan{
		blocks: []protocol.InputBlockRecord{
			{Order: 1, Ref: "M0001", Disposition: "sent"},
			{Order: 2, Ref: "M0002", Disposition: "sent"},
		},
		attachments: []protocol.AttachmentRecord{
			{Index: 1, Ref: "A0001", Segment: 1, Disposition: "delivered"},
			{Index: 2, Ref: "A0002", Segment: 2, Disposition: "planned"},
			{Index: 3, Ref: "A0003", Segment: 0, Disposition: "omitted", Reason: "image_prompt_capability_disabled"},
		},
	}
	segments := []protocol.SegmentRecord{
		{Index: 1, Refs: []string{"M0001"}, AttachmentRefs: []string{"A0001"}},
		{Index: 2, Refs: []string{"M0002"}, AttachmentRefs: []string{"A0002"}},
	}
	plan.markUnsent(segments, 2, "not_sent")
	if plan.blocks[0].Disposition != "sent" || plan.blocks[1].Disposition != "not_sent" {
		t.Fatalf("blocks = %+v", plan.blocks)
	}
	if plan.attachments[0].Disposition != "delivered" {
		t.Fatalf("sent attachment changed: %+v", plan.attachments[0])
	}
	if plan.attachments[1].Disposition != "not_delivered" || plan.attachments[1].Reason != "not_sent" || plan.attachments[1].Segment != 2 {
		t.Fatalf("unsent attachment = %+v", plan.attachments[1])
	}
	if plan.attachments[2].Disposition != "omitted" || plan.attachments[2].Reason != "image_prompt_capability_disabled" {
		t.Fatalf("omitted attachment changed: %+v", plan.attachments[2])
	}
}

func TestACPStrictIntermediateSegmentTerminalFailuresStopReplay(t *testing.T) {
	long := strings.Repeat("长对话 line\n", 30_000)
	cases := []struct {
		name      string
		mode      string
		reason    string
		segTerm   string
		segReason string
	}{
		{"refused", "strict-segment-reject-second", protocol.ReasonSegmentRejected, "refusal", protocol.ReasonUpstreamRefused},
		{"truncated", "strict-segment-truncated-second", protocol.ReasonSegmentTruncated, "max_tokens", protocol.ReasonUpstreamTruncated},
		{"missing terminal", "strict-segment-missing-terminal-second", protocol.ReasonMissingTerminal, "missing", protocol.ReasonMissingTerminal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			req := tracedACPRequest(protocol.ModeStrict, long, "high", genai.ThinkingLevelHigh)
			parts, _, err := answerParts(t, a, req, false)
			if err == nil {
				t.Fatalf("segment failure must not deliver an answer: %+v", parts)
			}
			assertProtocolError(t, err, tc.reason, protocol.StageTermination)
			if !strings.Contains(err.Error(), "context segment 2/") {
				t.Fatalf("error = %v, want context segment 2 message", err)
			}
			snap := req.Trace.Snapshot()
			if len(snap.Segments) < 3 {
				t.Fatalf("segments = %d, want at least 3 to make segment 2 intermediate: %+v", len(snap.Segments), snap.Segments)
			}
			if snap.Segments[0].Terminal != "stop" || snap.Segments[0].ReasonCode != "" {
				t.Fatalf("segment 1 = %+v", snap.Segments[0])
			}
			if snap.Segments[1].Terminal != tc.segTerm || snap.Segments[1].ReasonCode != tc.segReason {
				t.Fatalf("segment 2 = %+v, want %s/%s", snap.Segments[1], tc.segTerm, tc.segReason)
			}
			for i := 2; i < len(snap.Segments); i++ {
				if snap.Segments[i].Terminal != "not_sent" || snap.Segments[i].ReasonCode != "not_sent" {
					t.Fatalf("segment %d = %+v, want not_sent", i+1, snap.Segments[i])
				}
			}
			attempts := snap.Attempts
			if len(attempts) != 2 {
				t.Fatalf("attempts = %+v, want 2 (no prompt after failed segment)", attempts)
			}
			if attempts[0].Purpose != "replay" || attempts[0].Termination != "stop" || attempts[0].Segment != 1 {
				t.Fatalf("attempt 1 = %+v", attempts[0])
			}
			if attempts[1].Purpose != "replay" || attempts[1].Segment != 2 || attempts[1].Termination != tc.segTerm || attempts[1].ReasonCode != tc.segReason {
				t.Fatalf("attempt 2 = %+v, want segment 2 %s/%s", attempts[1], tc.segTerm, tc.segReason)
			}
			// Intermediate blocks/attachments after the failed segment are not
			// counted as delivered.
			for _, seg := range snap.Segments[2:] {
				for _, attRef := range seg.AttachmentRefs {
					for _, att := range snap.Attachments {
						if att.Ref == attRef && att.Disposition == "delivered" {
							t.Fatalf("attachment %s in unsent segment is marked delivered: %+v", attRef, snap.Attachments)
						}
					}
				}
			}
		})
	}
}

func TestACPStrictHistoryKeysIncludeNormalizedArguments(t *testing.T) {
	decl := &genai.FunctionDeclaration{
		Name: "Edit",
		ParametersJsonSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path":   map[string]any{"type": "string"},
				"old_string":  map[string]any{"type": "string"},
				"new_string":  map[string]any{"type": "string"},
				"replace_all": map[string]any{"type": "boolean", "default": false},
			},
		},
	}
	call := func(args map[string]any) []*genai.Content {
		return []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "edit"}}},
			{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "Edit", Args: args}}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "Edit", Response: map[string]any{"output": "ok"}}}}},
		}
	}
	strict := historyKeyOptions{strict: true, decls: map[string]*genai.FunctionDeclaration{"Edit": decl}}
	compat := historyKeyOptions{}
	keyOf := func(contents []*genai.Content, opts historyKeyOptions) string {
		keys := historyKeysWithOptions(contents, opts)
		return keys[len(keys)-1]
	}
	baseArgs := map[string]any{"file_path": "a.go", "old_string": "x", "new_string": "y"}
	baseKey := keyOf(call(baseArgs), strict)
	defaultFalse := map[string]any{"file_path": "a.go", "old_string": "x", "new_string": "y", "replace_all": false}
	if got := keyOf(call(defaultFalse), strict); got != baseKey {
		t.Fatalf("strict key must treat schema default false as equivalent to omission")
	}
	replaceTrue := map[string]any{"file_path": "a.go", "old_string": "x", "new_string": "y", "replace_all": true}
	if got := keyOf(call(replaceTrue), strict); got == baseKey {
		t.Fatalf("strict key ignored replace_all=true")
	}
	for name, args := range map[string]map[string]any{
		"file_path":  {"file_path": "b.go", "old_string": "x", "new_string": "y"},
		"old_string": {"file_path": "a.go", "old_string": "x2", "new_string": "y"},
		"new_string": {"file_path": "a.go", "old_string": "x", "new_string": "y2"},
	} {
		if got := keyOf(call(args), strict); got == baseKey {
			t.Fatalf("strict key ignored changed %s", name)
		}
	}
	// Compat keeps its historical behavior: a call with an explicit ID is
	// keyed by ID and name only, so replay-changed arguments still match.
	if keyOf(call(baseArgs), compat) != keyOf(call(defaultFalse), compat) {
		t.Fatalf("compat key must ignore call arguments with an explicit ID")
	}
	if keyOf(call(baseArgs), compat) != keyOf(call(replaceTrue), compat) {
		t.Fatalf("compat key must ignore changed arguments with an explicit ID")
	}
}

func TestACPStrictSessionClaimRequiresOwnerProtocolAndUniqueMatch(t *testing.T) {
	newSession := func(id, owner, protocolKey string) *acpSession {
		return &acpSession{
			id: acp.SessionId(id), owner: owner, model: "m", key: "k1", protocolKey: protocolKey,
			idleSince: time.Now(), main: true,
		}
	}
	keys := []string{"k0", "k1", "k2"}

	t.Run("owner mismatch strict", func(t *testing.T) {
		c := &acpConn{idle: []*acpSession{newSession("s1", "owner-a", "pk")}}
		got, _, _, miss, _ := c.claimWithOptions(keys, nil, roleMain, "owner-b", "m", sessionClaimOptions{strict: true, protocolKey: "pk"})
		if got != nil {
			t.Fatalf("strict owner mismatch claimed %+v", got)
		}
		if miss != "key_matches_other_owner" {
			t.Fatalf("miss = %q", miss)
		}
		got, _, _, miss, _ = c.claimWithOptions(keys, nil, roleMain, "owner-a", "m", sessionClaimOptions{strict: true, protocolKey: "pk"})
		if miss != "" || got == nil || got.id != "s1" {
			t.Fatalf("strict owner match = %+v miss=%q", got, miss)
		}
	})

	t.Run("protocol mismatch strict", func(t *testing.T) {
		c := &acpConn{idle: []*acpSession{newSession("s1", "owner-a", "old")}}
		got, _, _, miss, _ := c.claimWithOptions(keys, nil, roleMain, "owner-a", "m", sessionClaimOptions{strict: true, protocolKey: "new"})
		if got != nil || miss != "policy_mismatch" {
			t.Fatalf("protocol mismatch = %+v miss=%q", got, miss)
		}
		if len(c.idle) != 1 {
			t.Fatalf("idle session must be kept after policy_mismatch: %d", len(c.idle))
		}
		// Compat still reuses the session without a strict protocol match.
		got, _, _, miss, _ = c.claimWithOptions(keys, nil, roleMain, "owner-a", "m", sessionClaimOptions{})
		if got == nil || miss != "" {
			t.Fatalf("compat claim = %+v miss=%q", got, miss)
		}
	})

	t.Run("ambiguous strict", func(t *testing.T) {
		c := &acpConn{idle: []*acpSession{newSession("s1", "owner-a", "pk"), newSession("s2", "owner-a", "pk")}}
		got, _, _, miss, _ := c.claimWithOptions(keys, nil, roleMain, "owner-a", "m", sessionClaimOptions{strict: true, protocolKey: "pk"})
		if got != nil || miss != "ambiguous_session" {
			t.Fatalf("ambiguous claim = %+v miss=%q", got, miss)
		}
		if len(c.idle) != 2 {
			t.Fatalf("ambiguous claim must not remove sessions: %d", len(c.idle))
		}
	})
}

func TestACPSessionProtocolKeyIsStableAndSensitive(t *testing.T) {
	req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
	req.RequiredConstraints = map[string]bool{"tools": true, "sampling_params": true, "domains": false}
	base := acpSessionProtocolKey(req)

	same := req
	same.RequiredConstraints = map[string]bool{"sampling_params": true, "tools": true, "max_output_tokens": false}
	if got := acpSessionProtocolKey(same); got != base {
		t.Fatalf("constraint map order and false entries must not change key: %q vs %q", got, base)
	}
	diff := req
	diff.RequiredConstraints = map[string]bool{"tools": true, "sampling_params": true, "domains": true}
	if got := acpSessionProtocolKey(diff); got == base {
		t.Fatalf("adding a required constraint must change protocol key")
	}
	mode := req
	mode.Mode = protocol.ModeCompat
	if got := acpSessionProtocolKey(mode); got == base {
		t.Fatalf("mode change must change protocol key")
	}
	policy := req
	policy.PolicyRev = "protocol-v2"
	if got := acpSessionProtocolKey(policy); got == base {
		t.Fatalf("policy revision change must change protocol key")
	}
	task := req
	task.TaskID = "task-1"
	if got := acpSessionProtocolKey(task); got == base {
		t.Fatalf("task id change must change protocol key")
	}
}

func TestACPTurnBudgetFailureReleasesReservedBytes(t *testing.T) {
	global := protocol.NewGlobalBudget(1 << 20)
	budget := global.NewTurn(5)
	a := newFakeACP(t, "strict-ok")
	req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
	req.Origin = translate.Origin{Session: "budget-session", Class: "main"}
	req.Budget = budget
	req.Trace.SetBudget(budget)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := a.Generate(ctx, req)
	assertProtocolError(t, err, protocol.ReasonBudgetExceeded, protocol.StageStream)
	snap := budget.Snapshot()
	if snap.Limit != 5 || snap.Used != 0 || snap.Peak > snap.Limit || snap.Released == 0 || snap.Rejected == 0 {
		t.Fatalf("budget snapshot = %+v", snap)
	}
	if snap.ReleaseReasons["budget_exceeded"] == 0 {
		t.Fatalf("budget release reasons = %+v, want budget_exceeded", snap.ReleaseReasons)
	}
	traceBudget := req.Trace.Snapshot().Budget
	if traceBudget == nil || traceBudget.Limit != 5 || traceBudget.Used != 0 {
		t.Fatalf("trace budget = %+v", traceBudget)
	}
	if got := global.Snapshot(); got.Used != 0 {
		t.Fatalf("global budget leaked retained bytes: %+v", got)
	}
	if turns := turnCount(a); turns != 0 {
		t.Fatalf("failed turn must be removed: %d", turns)
	}
}

func TestACPEvictOldReplayCachesFreesOnlyUnattendedFinishedTurns(t *testing.T) {
	a := &AntigravityACP{turns: map[[32]byte]*acpTurn{}}
	global := protocol.NewGlobalBudget(100)
	oldBudget := global.NewTurn(100)
	if err := oldBudget.Reserve(acpBudgetReplay, 60); err != nil {
		t.Fatal(err)
	}
	activeBudget := global.NewTurn(100)
	if err := activeBudget.Reserve(acpBudgetReplay, 20); err != nil {
		t.Fatal(err)
	}
	oldKey, activeKey := [32]byte{1}, [32]byte{2}
	old := &acpTurn{key: oldKey, started: time.Now().Add(-time.Minute), finished: true, budget: oldBudget, replayBytes: 60}
	active := &acpTurn{key: activeKey, started: time.Now(), finished: true, attached: 1, budget: activeBudget, replayBytes: 20}
	a.turns[oldKey] = old
	a.turns[activeKey] = active

	freed := a.evictOldReplayCaches(60)
	if freed != 60 {
		t.Fatalf("freed = %d, want 60", freed)
	}
	if a.turns[oldKey] != nil {
		t.Fatalf("evicted turn still registered")
	}
	if a.turns[activeKey] != active {
		t.Fatalf("attended active turn must not be evicted")
	}
	if !old.dropped || !old.ended || !old.budgetClosed {
		t.Fatalf("evicted turn state dropped=%t ended=%t budgetClosed=%t", old.dropped, old.ended, old.budgetClosed)
	}
	oldSnap := oldBudget.Snapshot()
	if oldSnap.Used != 0 || oldSnap.Released != 60 || oldSnap.ReleaseReasons["cache_evicted"] != 60 {
		t.Fatalf("evicted budget = %+v", oldSnap)
	}
	if activeSnap := activeBudget.Snapshot(); activeSnap.Used != 20 || active.dropped {
		t.Fatalf("active budget = %+v dropped=%t", activeSnap, active.dropped)
	}
	if again := a.evictOldReplayCaches(10); again != 0 {
		t.Fatalf("second eviction freed %d, want 0", again)
	}
}

func TestACPStrictTaskIDReplaysAnswerAcrossIndependentTasks(t *testing.T) {
	a := newFakeACP(t, "slow")
	a.turnGrace = 5 * time.Second
	req := tracedACPRequest(protocol.ModeStrict, "write the doc", "high", genai.ThinkingLevelHigh)
	req.TaskID = "task-1"
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := streamUntil(ctx, a, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first attempt err = %v, want deadline", err)
	}
	first := onlyTurn(t, a)

	retry := tracedACPRequest(protocol.ModeStrict, "write the doc", "high", genai.ThinkingLevelHigh)
	retry.TaskID = "task-1"
	retry.Trace = nil
	resp, err := a.Generate(context.Background(), retry)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	fields := strings.Fields(generatedText(t, resp))
	if len(fields) != 2 || fields[1] != "1" {
		t.Fatalf("retry answer = %q, want the first attempt's answer from the only prompt", generatedText(t, resp))
	}
	if onlyTurn(t, a) != first {
		t.Fatal("strict task retry started a new turn instead of joining the first")
	}
	if key := turnKeyFor(retry); key != first.key {
		t.Fatalf("strict retry key differs from first turn key")
	}

	other := tracedACPRequest(protocol.ModeStrict, "write the doc", "high", genai.ThinkingLevelHigh)
	other.TaskID = "task-2"
	resp2, err := a.Generate(context.Background(), other)
	if err != nil {
		t.Fatalf("independent task: %v", err)
	}
	fields2 := strings.Fields(generatedText(t, resp2))
	if len(fields2) != 2 || fields2[1] != "2" {
		t.Fatalf("independent task answer = %q, want a new upstream prompt (2)", generatedText(t, resp2))
	}
	a.turnsMu.Lock()
	otherTurn := a.turns[turnKeyFor(other)]
	total := len(a.turns)
	a.turnsMu.Unlock()
	if otherTurn == nil || otherTurn == first || total != 2 {
		t.Fatalf("independent task turn = %p (first %p), total=%d", otherTurn, first, total)
	}
}

func TestACPStrictEffortCompatibilitySanity(t *testing.T) {
	// Compat stays the default path and still answers ordinary ACP requests
	// without strict preflight rejections.
	a := newFakeACP(t, "ok")
	req := textRequest("hi")
	req.Mode = protocol.ModeCompat
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("compat default: %v", err)
	}
	if generatedText(t, resp) != "text" {
		t.Fatalf("compat answer = %q", generatedText(t, resp))
	}
}
