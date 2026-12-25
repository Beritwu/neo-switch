package translate

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/protocol"
)

func protoReason(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected a protocol error, got nil")
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *protocol.Error", err)
	}
	return pe.ReasonCode
}

func strictOptions(t *testing.T, trace *protocol.Turn, approvals protocol.Approvals) Options {
	t.Helper()
	return Options{Mode: protocol.ModeStrict, Trace: trace, Approvals: approvals}
}

func TestStrictEffortValidationAndEvidence(t *testing.T) {
	base := `{"model":"claude-opus","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("missing effort rejected before generation", func(t *testing.T) {
		_, err := ToGeminiWithOptions(mustDecode(t, base), strictOptions(t, nil, protocol.Approvals{}))
		if got := protoReason(t, err); got != protocol.ReasonMissingEffort {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonMissingEffort)
		}
	})

	t.Run("unknown effort rejected in strict", func(t *testing.T) {
		req := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"output_config":{"effort":"ultra"},"messages":[{"role":"user","content":"hi"}]}`)
		_, err := ToGeminiWithOptions(req, strictOptions(t, nil, protocol.Approvals{}))
		if got := protoReason(t, err); got != protocol.ReasonUnknownEffort {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonUnknownEffort)
		}
	})

	t.Run("max approximation requires explicit approval", func(t *testing.T) {
		req := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`)
		_, err := ToGeminiWithOptions(req, strictOptions(t, nil, protocol.Approvals{}))
		if got := protoReason(t, err); got != protocol.ReasonEffortApproximationDenied {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonEffortApproximationDenied)
		}
		approved := Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{Effort: map[string]bool{"max": true}}}
		got, err := ToGeminiWithOptions(req, approved)
		if err != nil {
			t.Fatalf("approved max effort: %v", err)
		}
		if got.ThinkingLevel != genai.ThinkingLevelXhigh || !got.EffortApproximate || got.EffortSource != "approximate" {
			t.Fatalf("max effort mapping = level %q approx=%v source=%q", got.ThinkingLevel, got.EffortApproximate, got.EffortSource)
		}
		if got.RequestedEffort != "max" || got.RequestedModel != "claude-opus" {
			t.Fatalf("requested evidence = effort %q model %q", got.RequestedEffort, got.RequestedModel)
		}
	})

	t.Run("thinking budget approximation requires approval", func(t *testing.T) {
		req := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":14000},"messages":[{"role":"user","content":"hi"}]}`)
		_, err := ToGeminiWithOptions(req, strictOptions(t, nil, protocol.Approvals{}))
		if got := protoReason(t, err); got != protocol.ReasonEffortApproximationDenied {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonEffortApproximationDenied)
		}
		approved := Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{Effort: map[string]bool{"budget_tokens": true}}}
		got, err := ToGeminiWithOptions(req, approved)
		if err != nil {
			t.Fatalf("approved budget effort: %v", err)
		}
		if got.ThinkingLevel != genai.ThinkingLevelHigh || !got.EffortApproximate || got.EffortSource != "approximate" {
			t.Fatalf("budget mapping = level %q approx=%v source=%q", got.ThinkingLevel, got.EffortApproximate, got.EffortSource)
		}
		if got.RequestedEffort != "budget_tokens:14000" {
			t.Fatalf("requested effort = %q", got.RequestedEffort)
		}
	})

	t.Run("exact effort is native", func(t *testing.T) {
		req := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`)
		got, err := ToGeminiWithOptions(req, strictOptions(t, nil, protocol.Approvals{}))
		if err != nil {
			t.Fatal(err)
		}
		if got.ThinkingLevel != genai.ThinkingLevelHigh || got.EffortApproximate || got.EffortSource != "native" {
			t.Fatalf("high effort = %+v", got)
		}
	})

	t.Run("compat keeps old behavior and records source", func(t *testing.T) {
		got, err := ToGeminiWithOptions(mustDecode(t, base), Options{})
		if err != nil {
			t.Fatalf("compat missing effort must not fail: %v", err)
		}
		if got.EffortSource != "missing" || got.ThinkingLevel != "" {
			t.Fatalf("compat missing effort = source %q level %q", got.EffortSource, got.ThinkingLevel)
		}
		unknown := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"output_config":{"effort":"ultra"},"messages":[{"role":"user","content":"hi"}]}`)
		got, err = ToGeminiWithOptions(unknown, Options{})
		if err != nil {
			t.Fatalf("compat unknown effort must not fail: %v", err)
		}
		if got.EffortSource != "unknown" || got.ThinkingLevel != "" {
			t.Fatalf("compat unknown effort = source %q level %q", got.EffortSource, got.ThinkingLevel)
		}
		maxReq := mustDecode(t, `{"model":"claude-opus","max_tokens":64,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`)
		got, err = ToGeminiWithOptions(maxReq, Options{})
		if err != nil {
			t.Fatalf("compat max must not fail: %v", err)
		}
		if !got.EffortApproximate || got.EffortSource != "approximate" || got.ThinkingLevel != genai.ThinkingLevelXhigh {
			t.Fatalf("compat max mapping = %+v", got)
		}
	})
}

func TestToolDefinitionAndReceiptValidation(t *testing.T) {
	dupTools := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"tools":[
		{"name":"Read","input_schema":{"type":"object"}},
		{"name":"Read","input_schema":{"type":"object","properties":{"p":{"type":"string"}}}}
	],"messages":[{"role":"user","content":"hi"}]}`

	t.Run("strict rejects duplicate tool definitions", func(t *testing.T) {
		_, err := ToGeminiWithOptions(mustDecode(t, dupTools), Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{}})
		if got := protoReason(t, err); got != protocol.ReasonDuplicateToolDefinition {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonDuplicateToolDefinition)
		}
	})

	t.Run("compat keeps legacy replacement and records diagnostic", func(t *testing.T) {
		trace := protocol.NewTurn(protocol.ModeCompat, protocol.PolicyRev, "m", "", "main")
		got, err := ToGeminiWithOptions(mustDecode(t, dupTools), Options{Trace: trace})
		if err != nil {
			t.Fatalf("compat duplicate definition must not fail: %v", err)
		}
		if len(got.Config.Tools) != 1 || len(got.Config.Tools[0].FunctionDeclarations) != 1 {
			t.Fatalf("declarations = %+v", got.Config.Tools)
		}
		found := false
		for _, d := range trace.Diagnostics() {
			if d.Code == "duplicate_tool_definition_replaced" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing duplicate replacement diagnostic: %+v", trace.Diagnostics())
		}
	})

	t.Run("duplicate tool_use ids rejected", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call-1","name":"Read","input":{}},
				{"type":"tool_use","id":"call-1","name":"Read","input":{"p":"b"}}
			]}]}`
		_, err := ToGemini(mustDecode(t, body))
		if got := protoReason(t, err); got != protocol.ReasonDuplicateToolUseID {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonDuplicateToolUseID)
		}
	})

	t.Run("unknown tool_result rejected", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-missing","content":"x"}]}]}`
		_, err := ToGemini(mustDecode(t, body))
		if got := protoReason(t, err); got != protocol.ReasonUnknownToolResult {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonUnknownToolResult)
		}
	})

	t.Run("exact duplicate receipt counted once", func(t *testing.T) {
		trace := protocol.NewTurn(protocol.ModeStrict, protocol.PolicyRev, "m", "high", "main")
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call-1","content":"same"},
				{"type":"tool_result","tool_use_id":"call-1","content":"same"}
			]}]}`
		got, err := ToGeminiWithOptions(mustDecode(t, body), Options{Mode: protocol.ModeStrict, Trace: trace})
		if err != nil {
			t.Fatalf("exact duplicate receipt: %v", err)
		}
		responses := 0
		for _, part := range got.Contents[2].Parts {
			if part.FunctionResponse != nil {
				responses++
			}
		}
		if responses != 1 {
			t.Fatalf("duplicate receipt produced %d responses, want 1", responses)
		}
		found := false
		for _, d := range trace.Diagnostics() {
			if d.Code == "duplicate_tool_result_deduplicated" {
				found = true
			}
		}
		if !found {
			t.Fatalf("dedup diagnostic missing: %+v", trace.Diagnostics())
		}
	})

	t.Run("conflicting receipts rejected", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call-1","content":"first"},
				{"type":"tool_result","tool_use_id":"call-1","content":"second"}
			]}]}`
		_, err := ToGemini(mustDecode(t, body))
		if got := protoReason(t, err); got != protocol.ReasonConflictingToolResult {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonConflictingToolResult)
		}
	})

	t.Run("legal partial batch remains pending", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call-1","name":"Read","input":{"p":"a"}},
				{"type":"tool_use","id":"call-2","name":"Read","input":{"p":"b"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"A"}]}]}`
		got, err := ToGemini(mustDecode(t, body))
		if err != nil {
			t.Fatalf("partial batch must translate: %v", err)
		}
		responses := 0
		for _, part := range got.Contents[2].Parts {
			if part.FunctionResponse != nil {
				responses++
				if part.FunctionResponse.Name != "Read" {
					t.Fatalf("unexpected response for %q", part.FunctionResponse.Name)
				}
			}
		}
		if responses != 1 {
			t.Fatalf("partial batch responses = %d, want 1", responses)
		}
	})
}

func TestStrictToolChoicePreGeneration(t *testing.T) {
	t.Run("any requires an offered tool in strict", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`
		_, err := ToGeminiWithOptions(mustDecode(t, body), Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{}})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonToolChoiceViolation)
		}
	})
	t.Run("tool target must exist in effective definitions", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object"}}],
			"tool_choice":{"type":"tool","name":"Write"},"messages":[{"role":"user","content":"hi"}]}`
		_, err := ToGeminiWithOptions(mustDecode(t, body), Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{}})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceTargetMissing {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonToolChoiceTargetMissing)
		}
	})
	t.Run("none with offered tools is valid pre-generation", func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"tools":[{"name":"Read","input_schema":{"type":"object"}}],
			"tool_choice":{"type":"none"},"messages":[{"role":"user","content":"hi"}]}`
		got, err := ToGeminiWithOptions(mustDecode(t, body), Options{Mode: protocol.ModeStrict, Approvals: protocol.Approvals{}})
		if err != nil {
			t.Fatalf("none tool_choice must be accepted: %v", err)
		}
		fc := got.Config.ToolConfig.FunctionCallingConfig
		if fc == nil || fc.Mode != genai.FunctionCallingConfigModeNone {
			t.Fatalf("tool config = %+v", fc)
		}
	})
	t.Run("compat any without tools dropped with diagnostic", func(t *testing.T) {
		trace := protocol.NewTurn(protocol.ModeCompat, protocol.PolicyRev, "m", "", "main")
		body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`
		got, err := ToGeminiWithOptions(mustDecode(t, body), Options{Trace: trace})
		if err != nil {
			t.Fatalf("compat any without tools must not fail: %v", err)
		}
		if got.Config.ToolConfig != nil {
			t.Fatalf("tool config should be dropped, got %+v", got.Config.ToolConfig)
		}
		if len(trace.Diagnostics()) == 0 || trace.Diagnostics()[0].Code != "tool_choice_dropped_no_tools" {
			t.Fatalf("diagnostics = %+v", trace.Diagnostics())
		}
	})
}

func TestToolResultPrecisionAndFidelity(t *testing.T) {
	// Big integer beyond float64's exact range, CJK, backslash, newline, empty
	// string, empty array and null must round-trip without loss.
	body := `{"model":"m","max_tokens":10,"output_config":{"effort":"high"},"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[
			{"type":"tool_use","id":"call-1","name":"Edit","input":{
				"big":9007199254740993,"cjk":"中文内容","slash":"a\\b","newline":"line1\nline2",
				"empty":"","list":[],"nil":null
			}}
		]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"ok"}]}]}`
	got, err := ToGemini(mustDecode(t, body))
	if err != nil {
		t.Fatal(err)
	}
	call := got.Contents[1].Parts[0].FunctionCall
	if call == nil {
		t.Fatalf("missing function call: %+v", got.Contents[1].Parts)
	}
	big, ok := call.Args["big"].(json.Number)
	if !ok || string(big) != "9007199254740993" {
		t.Fatalf("big integer lost precision: %#v", call.Args["big"])
	}
	raw, err := json.Marshal(call.Args)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["cjk"] != "中文内容" || decoded["slash"] != `a\b` || decoded["newline"] != "line1\nline2" {
		t.Fatalf("string fidelity lost: %#v", decoded)
	}
	if v, ok := decoded["empty"]; !ok || v != "" {
		t.Fatalf("empty string lost: %#v", decoded["empty"])
	}
	if list, ok := decoded["list"].([]any); !ok || len(list) != 0 {
		t.Fatalf("empty array lost: %#v", decoded["list"])
	}
	if v, ok := decoded["nil"]; !ok || v != nil {
		t.Fatalf("null lost: %#v", decoded["nil"])
	}
	if string(big) != "9007199254740993" {
		t.Fatalf("json.Number marshaled=%s", big)
	}
}

func TestValidateToolChoiceResult(t *testing.T) {
	toolBlock := []anthropic.ContentBlock{{Type: "tool_use", ID: "C1", Name: "Read"}}
	textBlock := []anthropic.ContentBlock{{Type: "text", Text: "done"}}

	t.Run("none forbids any tool call", func(t *testing.T) {
		err := ValidateToolChoiceResult(toolBlock, "tool_use", ResponseOptions{ToolChoiceType: "none"})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("reason = %q", got)
		}
		if err := ValidateToolChoiceResult(textBlock, "end_turn", ResponseOptions{ToolChoiceType: "none"}); err != nil {
			t.Fatalf("none with text should pass: %v", err)
		}
	})
	t.Run("any requires at least one tool unless truncated", func(t *testing.T) {
		err := ValidateToolChoiceResult(textBlock, "end_turn", ResponseOptions{ToolChoiceType: "any"})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("reason = %q", got)
		}
		if err := ValidateToolChoiceResult(textBlock, "max_tokens", ResponseOptions{ToolChoiceType: "any"}); err != nil {
			t.Fatalf("truncation must be reported as truncation, not tool_choice violation: %v", err)
		}
		if err := ValidateToolChoiceResult(toolBlock, "tool_use", ResponseOptions{ToolChoiceType: "any"}); err != nil {
			t.Fatalf("any with tool passes: %v", err)
		}
	})
	t.Run("tool allows only the targeted tool", func(t *testing.T) {
		err := ValidateToolChoiceResult(toolBlock, "tool_use", ResponseOptions{ToolChoiceType: "tool", ToolChoiceName: "Write"})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("reason = %q", got)
		}
		err = ValidateToolChoiceResult(textBlock, "end_turn", ResponseOptions{ToolChoiceType: "tool", ToolChoiceName: "Read"})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("missing forced tool reason = %q", got)
		}
		if err := ValidateToolChoiceResult(toolBlock, "tool_use", ResponseOptions{ToolChoiceType: "tool", ToolChoiceName: "Read"}); err != nil {
			t.Fatalf("targeted tool call passes: %v", err)
		}
	})
	t.Run("unoffered tool rejected", func(t *testing.T) {
		err := ValidateToolChoiceResult(toolBlock, "tool_use", ResponseOptions{ToolChoiceType: "auto", ToolNames: map[string]struct{}{"Write": {}}})
		if got := protoReason(t, err); got != protocol.ReasonToolNotOffered {
			t.Fatalf("reason = %q", got)
		}
	})
}

func TestStrictResponseTerminationAndToolChoice(t *testing.T) {
	textPart := &genai.Part{Text: "hello"}
	callPart := &genai.Part{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"p": "a"}}}

	t.Run("strict missing terminal rejected", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{textPart}}}}}
		_, err := FromGeminiWithProtocolOptions(resp, "m", ResponseOptions{Mode: protocol.ModeStrict})
		if got := protoReason(t, err); got != protocol.ReasonMissingTerminal {
			t.Fatalf("reason = %q, want %q", got, protocol.ReasonMissingTerminal)
		}
		// Compat still accepts it.
		if _, err := FromGeminiWithProtocolOptions(resp, "m", ResponseOptions{Mode: protocol.ModeCompat}); err != nil {
			t.Fatalf("compat missing terminal must not fail: %v", err)
		}
	})
	t.Run("strict tool_choice none with tool call rejected", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
			Content: &genai.Content{Parts: []*genai.Part{callPart}}, FinishReason: genai.FinishReasonStop,
		}}}
		_, err := FromGeminiWithProtocolOptions(resp, "m", ResponseOptions{Mode: protocol.ModeStrict, ToolChoiceType: "none"})
		if got := protoReason(t, err); got != protocol.ReasonToolChoiceViolation {
			t.Fatalf("reason = %q", got)
		}
	})
	t.Run("truncation is distinct from tool-choice rejection", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
			Content: &genai.Content{Parts: []*genai.Part{textPart}}, FinishReason: genai.FinishReasonMaxTokens,
		}}}
		got, err := FromGeminiWithProtocolOptions(resp, "m", ResponseOptions{Mode: protocol.ModeStrict, ToolChoiceType: "any"})
		if err != nil {
			t.Fatalf("truncation with tool_choice any must not be tool-choice violation: %v", err)
		}
		if got.StopReason != "max_tokens" {
			t.Fatalf("stop reason = %q, want max_tokens", got.StopReason)
		}
	})
	t.Run("refusal mapped distinctly", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
			Content: &genai.Content{Parts: []*genai.Part{textPart}}, FinishReason: genai.FinishReasonSafety,
		}}}
		got, err := FromGeminiWithProtocolOptions(resp, "m", ResponseOptions{Mode: protocol.ModeStrict})
		if err != nil {
			t.Fatalf("refusal response: %v", err)
		}
		if got.StopReason != "refusal" {
			t.Fatalf("stop reason = %q, want refusal", got.StopReason)
		}
	})
}

func TestScopedToolIDsStableAcrossCopies(t *testing.T) {
	part := &genai.Part{FunctionCall: &genai.FunctionCall{Name: "Read", Args: map[string]any{"p": "a"}}}
	convert := func(scope string) string {
		blocks, err := BlocksWithProtocolOptions([]*genai.Part{part}, ResponseOptions{ToolIDScope: scope})
		if err != nil {
			t.Fatal(err)
		}
		if len(blocks) != 1 || blocks[0].Type != "tool_use" {
			t.Fatalf("blocks = %+v", blocks)
		}
		return blocks[0].ID
	}
	first := convert("turn-key-1")
	second := convert("turn-key-1")
	if first != second {
		t.Fatalf("same scope produced different IDs: %q vs %q", first, second)
	}
	if other := convert("turn-key-2"); other == first {
		t.Fatalf("different scope must produce different ID: %q", other)
	}
	// Distinct calls with identical arguments in the same scope are distinct.
	blocks, err := BlocksWithProtocolOptions([]*genai.Part{part, part}, ResponseOptions{ToolIDScope: "turn-key-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 || blocks[0].ID == blocks[1].ID {
		t.Fatalf("distinct identical-args calls collide: %+v", blocks)
	}
	// Without a scope, the legacy random ID behavior remains.
	random1 := convert("")
	random2 := convert("")
	if random1 == random2 {
		t.Fatalf("unscoped IDs should remain per-call")
	}
	if !strings.HasPrefix(first, toolIDPrefix) {
		t.Fatalf("tool ID prefix changed: %q", first)
	}
}

func TestToolArgumentSchemaConformanceAndPrecision(t *testing.T) {
	schemaJSON := `{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"additionalProperties": false,
		"required": ["count", "nested", "text"],
		"$defs": {"positive": {"type": "integer", "minimum": 1}},
		"properties": {
			"count": {"$ref": "#/$defs/positive"},
			"nullable": {"anyOf": [{"type": "string"}, {"type": "null"}]},
			"text": {"type": "string", "minLength": 0},
			"emptyList": {"type": "array", "items": {"type": "string"}},
			"flags": {"type": "array", "items": {"type": "boolean"}},
			"mode": {"type": "string", "enum": ["read", "write"]},
			"nested": {
				"type": "object",
				"additionalProperties": false,
				"required": ["big", "cjk", "slash", "newline", "blank", "list", "nil"],
				"properties": {
					"big": {"type": "integer"},
					"cjk": {"type": "string"},
					"slash": {"type": "string"},
					"newline": {"type": "string"},
					"blank": {"type": "string"},
					"list": {"type": "array", "items": {"type": "number"}},
					"nil": {"type": ["string", "null"]}
				}
			}
		}
	}`
	var schema any
	dec := json.NewDecoder(strings.NewReader(schemaJSON))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		t.Fatal(err)
	}
	valid := json.RawMessage(`{
		"count": 9007199254740993,
		"nullable": null,
		"text": "中文\\路径\n第二行",
		"emptyList": [],
		"flags": [true, false],
		"mode": "read",
		"nested": {
			"big": 9007199254740993,
			"cjk": "中文",
			"slash": "a\\b",
			"newline": "line1\nline2",
			"blank": "",
			"list": [1, 2.5, -3],
			"nil": null
		}
	}`)
	if err := ValidateToolBlockInput("fixture_update", valid, schema); err != nil {
		t.Fatalf("valid nested arguments rejected: %v", err)
	}

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"missing required", `{"count":1,"text":"x"}`, `required property "nested" is missing`},
		{"wrong nested type", `{"count":1,"text":"x","nested":{"big":"9007199254740993","cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `at /nested/big: expected integer, got string`},
		{"fractional integer", `{"count":1.5,"text":"x","nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `at /count: expected integer, got number`},
		{"below minimum", `{"count":0,"text":"x","nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `below the minimum`},
		{"additional property", `{"count":1,"text":"x","extra":true,"nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `additional property "extra" is not allowed`},
		{"enum mismatch", `{"count":1,"text":"x","mode":"delete","nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `not one of the allowed enum values`},
		{"null not allowed", `{"count":1,"text":null,"nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `at /text: expected string, got null`},
		{"array item type", `{"count":1,"text":"x","flags":[true,"no"],"nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":[],"nil":null}}`, `at /flags/1: expected boolean, got string`},
		{"null missing is not empty", `{"count":1,"text":"x","nested":{"big":1,"cjk":"","slash":"","newline":"","blank":"","list":null,"nil":null}}`, `at /nested/list: expected array, got null`},
		{"top-level not object", `[]`, `must be a JSON object`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateToolBlockInput("fixture_update", json.RawMessage(tc.raw), schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "9007199254740993") || strings.Contains(err.Error(), "line1") {
				t.Fatalf("schema error leaked argument content: %v", err)
			}
		})
	}

	// Tool schemas come from the final declarations; updating the same tool name
	// changes validation for the next response.
	config := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{{
			FunctionDeclarations: []*genai.FunctionDeclaration{{
				Name: "fixture_update",
				ParametersJsonSchema: map[string]any{
					"type": "object", "additionalProperties": false, "required": []any{"value"},
					"properties": map[string]any{"value": map[string]any{"type": "string"}},
				},
			}},
		}},
	}
	schemas := ToolInputSchemas(config)
	if len(schemas) != 1 {
		t.Fatalf("schemas = %+v", schemas)
	}
	block := []anthropic.ContentBlock{{Type: "tool_use", ID: "C1", Name: "fixture_update", Input: json.RawMessage(`{"value":123}`)}}
	err := ValidateToolChoiceResult(block, "tool_use", ResponseOptions{Mode: protocol.ModeStrict, ToolSchemas: schemas, ToolNames: map[string]struct{}{"fixture_update": {}}})
	if got := protoReason(t, err); got != protocol.ReasonToolBatchRejected {
		t.Fatalf("reason = %q, want %q", got, protocol.ReasonToolBatchRejected)
	}
	okBlock := []anthropic.ContentBlock{{Type: "tool_use", ID: "C1", Name: "fixture_update", Input: json.RawMessage(`{"value":"9007199254740993"}`)}}
	if err := ValidateToolChoiceResult(okBlock, "tool_use", ResponseOptions{Mode: protocol.ModeStrict, ToolSchemas: schemas}); err != nil {
		t.Fatalf("updated schema must accept current shape: %v", err)
	}
}
