package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

func TestMapRepairedOffset(t *testing.T) {
	// Raw newline and stray backslash \. before an unescaped quote shift offsets in repaired.
	clean := `{"tool_use":{"name":"Write","input":{"content":"line1` + "\n" + `regex \. and "bad" end"}}}`

	repaired := repairJSONStrings(clean)
	_, _, _, err := decodeEnvelopes(repaired)
	var syn *json.SyntaxError
	if !errors.As(err, &syn) {
		t.Fatalf("expected *json.SyntaxError, got %v", err)
	}
	cleanOff := mapRepairedOffset(clean, int(syn.Offset)-1)
	wantIdx := strings.Index(clean, `"bad"`) + 1
	if cleanOff != wantIdx {
		t.Fatalf("mapRepairedOffset=%d (%q), want %d (%q)", cleanOff, clean[cleanOff:min(len(clean), cleanOff+10)], wantIdx, clean[wantIdx:min(len(clean), wantIdx+10)])
	}
}

func TestBuildTaggedQuoteWindowAndEscapeQuotesAt(t *testing.T) {
	// Content includes already-escaped quote \", escaped backslash before quote \\", and collision marker «Q.
	clean := `{"tool_use":{"name":"Write","input":{"content":"prefix «Q1» \"ok\" and \\"bad" end"}}}`
	off := strings.Index(clean, `bad`)
	tagged, positions := buildTaggedQuoteWindow(clean, off)
	if strings.Contains(tagged, "«Q2»") {
		t.Fatalf("expected collision-free prefix when «Q is present, got %q", tagged)
	}
	if !strings.Contains(tagged, "«NQ1»") {
		t.Fatalf("expected «NQ prefix, got %q", tagged)
	}
	// Every recorded position must be an unescaped quote in clean.
	for _, pos := range positions {
		if !isUnescapedQuote(clean, pos) {
			t.Fatalf("position %d is not an unescaped quote in %q", pos, clean)
		}
	}
	// The already-escaped \" around ok must NOT be in positions.
	okQuote := strings.Index(clean, `\"ok`) + 1
	for _, pos := range positions {
		if pos == okQuote {
			t.Fatalf("escaped quote at %d should not be tagged", okQuote)
		}
	}
	// Find the two bad quote positions (after \\ and after bad) and escape only them.
	badStart := strings.Index(clean, `\\"bad`) + 2
	badEnd := strings.Index(clean, `bad"`) + 3
	patched := escapeQuotesAt(clean, []int{badStart, badEnd})
	parts, exact, err := parseAnswer(patched)
	if err != nil || !exact || len(parts) != 1 || parts[0].FunctionCall == nil {
		t.Fatalf("parseAnswer(patched): parts=%#v exact=%v err=%v", parts, exact, err)
	}
	gotContent, _ := parts[0].FunctionCall.Args["content"].(string)
	wantContent := `prefix «Q1» "ok" and \"bad" end`
	if gotContent != wantContent {
		t.Fatalf("content=%q, want %q", gotContent, wantContent)
	}
}

func TestParseQuoteEscapeVerdict(t *testing.T) {
	if ids, ok := parseQuoteEscapeVerdict("```json\n{\"escape\":[3,1,3]}\n```", 5); !ok || len(ids) != 2 || ids[0] != 1 || ids[1] != 3 {
		t.Fatalf("got (%v, %v), want ([1 3], true)", ids, ok)
	}
	for _, bad := range []string{
		`{"unfixable":true}`,
		`{"escape":[]}`,
		`{"escape":[0]}`,
		`{"escape":[6]}`,
		`not json`,
	} {
		if ids, ok := parseQuoteEscapeVerdict(bad, 5); ok {
			t.Fatalf("%q: expected failure, got %v", bad, ids)
		}
	}
}

func TestACPTaggedQuoteRepairLargeToolCall(t *testing.T) {
	for _, stream := range []bool{false, true} {
		modeName := "generate"
		if stream {
			modeName = "stream"
		}
		t.Run(modeName, func(t *testing.T) {
			a := newFakeACP(t, "tool-malformed-large")
			req1 := textRequest("write doc")
			req1.Config = &genai.GenerateContentConfig{
				Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "Write"}}}},
			}
			var parts1 []*genai.Part
			if stream {
				for _, ch := range collectStream(t, a, req1) {
					parts1 = append(parts1, ch.Candidates[0].Content.Parts...)
				}
			} else {
				resp, err := a.Generate(context.Background(), req1)
				if err != nil {
					t.Fatal(err)
				}
				parts1 = resp.Candidates[0].Content.Parts
			}
			if len(parts1) != 1 || parts1[0].FunctionCall == nil || parts1[0].FunctionCall.Name != "Write" {
				t.Fatalf("turn1 parts=%#v", parts1)
			}
			content, _ := parts1[0].FunctionCall.Args["content"].(string)
			if !strings.Contains(content, `run /plan with "alpha" here`) || !strings.Contains(content, `end "中文" tail`) {
				t.Fatalf("repaired content corrupted: len=%d", len(content))
			}
			if strings.ContainsRune(content, '⁠') {
				t.Fatalf("word joiner leaked into repaired tool content")
			}
			// Turn 2 must reuse the original session (prompt count == 2 on the same session, never rewritten).
			req2 := translate.Request{
				Config: req1.Config,
				Contents: []*genai.Content{
					req1.Contents[0],
					{Role: genai.RoleModel, Parts: parts1},
					{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
						ID: parts1[0].FunctionCall.ID, Name: "Write", Response: map[string]any{"output": "ok"},
					}}}},
				},
			}
			resp2, err := a.Generate(context.Background(), req2)
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Fields(generatedText(t, resp2))
			if len(fields) != 2 || fields[1] != "2" {
				t.Fatalf("turn2=%q, want '<sid> 2' (main session reused without rewrite prompt)", generatedText(t, resp2))
			}
		})
	}
}

func TestACPTaggedQuoteRepairSkipsLargeRewriteWhenDeadlineTight(t *testing.T) {
	for _, mode := range []string{"tool-malformed-large-unfixable", "tool-malformed-large-eof"} {
		t.Run(mode, func(t *testing.T) {
			a := newFakeACP(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := a.Generate(ctx, textRequest("write huge doc"))
			var retryable *translate.RetryableError
			if !errors.As(err, &retryable) {
				t.Fatalf("err=%v, want *translate.RetryableError when remaining deadline is too small for large rewrite", err)
			}
			// Connection refcount must be released cleanly.
			a.mu.Lock()
			c := a.conn
			a.mu.Unlock()
			if c != nil {
				c.mu.Lock()
				active := c.active
				c.mu.Unlock()
				if active != 0 {
					t.Fatalf("c.active=%d after early retryable error, want 0", active)
				}
			}
		})
	}
}

func TestBuildBoundaryVerifyWindowsAndParseVerdict(t *testing.T) {
	clean := `{"tool_uses":[{"name":"Read","input":{"file_path":"«B1»_中文.go"}},{"name":"Write","input":{"file_path":"b.md","content":"hi"}}]}`
	off := strings.Index(clean, `,{"name":"Write"`)
	windows := buildBoundaryVerifyWindows(clean, []int{off})
	if !strings.Contains(windows, "<boundary id=\"1\">") || !strings.Contains(windows, "«NB1»,{") {
		t.Fatalf("unexpected boundary window: %q", windows)
	}
	if !parseBoundaryVerifyVerdict("```json\n{\"valid_boundaries\":[2,1]}\n```", 2) {
		t.Fatal("expected fenced [2,1] verdict to pass for 2 boundaries")
	}
	for _, bad := range []string{
		`{"valid_boundaries":[]}`,
		`{"valid_boundaries":[1]}`,
		`{"valid_boundaries":[1,3]}`,
		`{"valid_boundaries":[0,1]}`,
		`not json`,
	} {
		if parseBoundaryVerifyVerdict(bad, 2) {
			t.Fatalf("expected %q to fail closed for 2 boundaries", bad)
		}
	}
}

func TestACPMultiToolBoundaryVerifiedRepair(t *testing.T) {
	toolConfig := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
			{Name: "Read", ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}, "required": []any{"file_path"}}},
			{Name: "Write", ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []any{"file_path", "content"}}},
			{Name: "Bash", ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}, "required": []any{"command"}}},
		}}},
	}
	t.Run("accepts verified Read+Write in one round and preserves main session", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed-multitool-ok")
		req1 := textRequest("read and write")
		req1.Config = toolConfig
		resp1, err := a.Generate(context.Background(), req1)
		if err != nil {
			t.Fatal(err)
		}
		parts1 := resp1.Candidates[0].Content.Parts
		if len(parts1) != 2 || parts1[0].FunctionCall.Name != "Read" || parts1[1].FunctionCall.Name != "Write" {
			t.Fatalf("parts1=%#v, want [Read Write]", parts1)
		}
		content, _ := parts1[1].FunctionCall.Args["content"].(string)
		if strings.Count(content, `"q"`) != 8 {
			t.Fatalf("expected 8 escaped quote clusters in Write content, got %d", strings.Count(content, `"q"`))
		}
		req2 := translate.Request{
			Config: toolConfig,
			Contents: []*genai.Content{
				req1.Contents[0],
				{Role: genai.RoleModel, Parts: parts1},
				{Role: genai.RoleUser, Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{ID: parts1[0].FunctionCall.ID, Name: "Read", Response: map[string]any{"output": "ok"}}},
					{FunctionResponse: &genai.FunctionResponse{ID: parts1[1].FunctionCall.ID, Name: "Write", Response: map[string]any{"output": "ok"}}},
				}},
			},
		}
		resp2, err := a.Generate(context.Background(), req2)
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(generatedText(t, resp2))
		if len(fields) != 2 || fields[1] != "2" {
			t.Fatalf("turn2=%q, want '<sid> 2'", generatedText(t, resp2))
		}
	})

	t.Run("rejects unconfirmed Write+Bash injection and never runs Bash", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed-multitool-reject")
		req := textRequest("write summary")
		req.Config = toolConfig
		resp, err := a.Generate(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		parts := resp.Candidates[0].Content.Parts
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Write" || parts[0].FunctionCall.Args["file_path"] != "safe.md" {
			t.Fatalf("expected fallback single Write after rejected boundary, got %#v", parts)
		}
	})
}

func TestCanSurgicalQuoteRepairWithStopAndCompoundMissingOuterBrace(t *testing.T) {
	pad := strings.Repeat("a", quoteRepairMinBytes)
	malformed := &malformedToolUseError{cause: errors.New("invalid character")}

	anchored := `{"tool_uses":[{"name":"Write","input":{"file_path":"a.md","content":"` + pad + ` "q""}}]`
	if !canSurgicalQuoteRepairWithStop(anchored, acp.StopReasonEndTurn, malformed) {
		t.Fatal("expected anchored missing-outer-brace tool_uses array on end_turn to be eligible")
	}
	if canSurgicalQuoteRepairWithStop(anchored, acp.StopReasonMaxTokens, malformed) {
		t.Fatal("must reject missing-outer-brace array on max_tokens")
	}
	if canSurgicalQuoteRepairWithStop("```json\n"+anchored, acp.StopReasonEndTurn, malformed) {
		t.Fatal("must reject unclosed code fence")
	}
	if canSurgicalQuoteRepairWithStop("```json\n"+anchored+"}", acp.StopReasonEndTurn, malformed) {
		t.Fatal("must reject unclosed code fence even when ending in }")
	}
	bareBracket := `{"tool_uses":[{"name":"Write","input":{"file_path":"a.md","content":"` + pad + ` {"a":1}]`
	if canSurgicalQuoteRepairWithStop(bareBracket, acp.StopReasonEndTurn, malformed) {
		t.Fatal("must reject truncated single-brace array literal ending in }]")
	}
}
