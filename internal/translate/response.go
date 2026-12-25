package translate

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/protocol"
)

// UpstreamError is a Gemini response that completed at the HTTP level but cannot be presented to Claude Code as a successful turn.
type UpstreamError struct {
	Reason string
}

func (e *UpstreamError) Error() string { return e.Reason }

// UnavailableError means the upstream cannot answer any request until the user acts, for example by signing in again. Message is a complete sentence that names the fix; the server passes it to Claude Code unchanged, with a status Claude Code does not retry.
type UnavailableError struct {
	Message string
}

func (e *UnavailableError) Error() string { return e.Message }

// RetryableError means the upstream failed in a way the next attempt is likely to fix, for example a crashed agy that the next request starts again. The server answers with a status Claude Code retries with backoff; Message is shown only if every retry fails.
type RetryableError struct {
	Message string
}

func (e *RetryableError) Error() string { return e.Message }

// RateLimitError means the upstream is limiting how fast requests may come, for a short while. The server answers 429, which Claude Code retries with backoff; Message is shown only if every retry fails.
type RateLimitError struct {
	Message string
	// Retried means the upstream already retried the request itself before giving up, so the server adds x-should-retry: false and Claude Code shows Message at once instead of stacking its own retries on top.
	Retried bool
}

func (e *RateLimitError) Error() string { return e.Message }

// UnsupportedError is a request feature NeoSwitch cannot carry to the model. Message is a complete sentence for the user; the server reports it without the request field path the error is wrapped in.
type UnsupportedError struct {
	Message string
}

func (e *UnsupportedError) Error() string { return e.Message }

// FromGemini translates a complete (non-streaming) Gemini response, skipping thought parts.
func FromGemini(resp *genai.GenerateContentResponse, model string) (anthropic.Response, error) {
	return FromGeminiWithOptions(resp, model, false)
}

// FromGeminiWithOptions translates a complete (non-streaming) Gemini response, optionally emitting Anthropic thinking blocks when includeThoughts is true.
func FromGeminiWithOptions(resp *genai.GenerateContentResponse, model string, includeThoughts bool) (anthropic.Response, error) {
	return FromGeminiWithProtocolOptions(resp, model, ResponseOptions{IncludeThoughts: includeThoughts})
}

// ResponseOptions carries strict-mode response validation and deterministic
// tool-ID scope into response translation.
type ResponseOptions struct {
	IncludeThoughts bool
	Mode            protocol.Mode
	ToolIDScope     string
	ToolChoiceType  string
	ToolChoiceName  string
	Trace           *protocol.Turn
	ToolNames       map[string]struct{}
	// ToolSchemas maps the final offered tool names to their decoded JSON
	// parameter schemas. Strict mode validates every returned tool_use input
	// against this schema before delivery.
	ToolSchemas map[string]any
}

// FromGeminiWithProtocolOptions translates a complete response and enforces
// strict terminal/tool-choice guarantees. Compatibility mode preserves the
// legacy translation; degradations are recorded as diagnostics.
func FromGeminiWithProtocolOptions(resp *genai.GenerateContentResponse, model string, opts ResponseOptions) (anthropic.Response, error) {
	mode := opts.Mode
	if mode == "" {
		mode = protocol.ModeCompat
	}
	out := anthropic.Response{
		ID:      NewMessageID(),
		Type:    "message",
		Role:    "assistant",
		Model:   model,
		Content: []anthropic.ContentBlock{},
		Usage:   Usage(resp.UsageMetadata),
	}
	if opts.Trace != nil && resp != nil && resp.UsageMetadata != nil {
		// Usage accounting is recorded by providers per attempt; this only
		// flags the anomaly for the response translator when cache > input.
		if resp.UsageMetadata.CachedContentTokenCount > resp.UsageMetadata.PromptTokenCount {
			opts.Trace.AddDiagnostic(protocol.Diagnostic{Code: "cache_exceeds_input", Stage: protocol.StageUpstream, Message: "Upstream reported cached tokens greater than the prompt token count; uncached input was clamped to zero"})
		}
	}
	if resp == nil || len(resp.Candidates) == 0 {
		if resp != nil && resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
			out.StopReason = "refusal"
			return out, nil
		}
		return anthropic.Response{}, &UpstreamError{Reason: "upstream returned no candidates"}
	}
	candidate := resp.Candidates[0]
	if candidate.Content != nil {
		blocks, err := blocksWithProtocolOptions(candidate.Content.Parts, opts)
		if err != nil {
			return anthropic.Response{}, err
		}
		out.Content = append(out.Content, blocks...)
	}
	if mode == protocol.ModeStrict && (candidate.FinishReason == "" || candidate.FinishReason == genai.FinishReasonUnspecified) {
		return anthropic.Response{}, protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error", "strict mode requires an explicit upstream terminal state; the response had none")
	}
	stop, err := StopReason(candidate.FinishReason, HasToolUse(out.Content))
	if err != nil {
		return anthropic.Response{}, err
	}
	hasAnswer := false
	for _, block := range out.Content {
		if block.Type == "tool_use" || (block.Type == "text" && block.Text != "") {
			hasAnswer = true
			break
		}
	}
	if stop != "refusal" && !hasAnswer {
		return anthropic.Response{}, protocol.Errorf(protocol.ReasonEmptyAnswer, protocol.StageTermination, false, 502, "api_error",
			"upstream returned an empty answer (no text and no tool call); it is not reported as normally completed")
	}
	if mode == protocol.ModeStrict {
		if err := ValidateStrictToolTerminal(out.Content, stop); err != nil {
			return anthropic.Response{}, err
		}
		if err := ValidateToolChoiceResult(out.Content, stop, opts); err != nil {
			return anthropic.Response{}, err
		}
	}
	out.StopReason = stop
	return out, nil
}

// BlocksWithProtocolOptions exposes response block conversion with strict
// validation metadata and deterministic tool-ID scope for the streaming writer.
func BlocksWithProtocolOptions(parts []*genai.Part, opts ResponseOptions) ([]anthropic.ContentBlock, error) {
	return blocksWithProtocolOptions(parts, opts)
}

// ValidateStrictToolTerminal withholds tool actions when the upstream terminal
// state is a refusal or truncation rather than a completed turn: a truncated or
// refused answer does not confirm that a tool batch is complete.
func ValidateStrictToolTerminal(blocks []anthropic.ContentBlock, stopReason string) error {
	if !HasToolUse(blocks) {
		return nil
	}
	switch stopReason {
	case "max_tokens":
		return protocol.Errorf(protocol.ReasonUpstreamTruncated, protocol.StageTermination, false, 502, "api_error",
			"strict mode withheld the tool batch because the upstream answer was truncated (max_tokens); zero tool calls were delivered")
	case "refusal":
		return protocol.Errorf(protocol.ReasonUpstreamRefused, protocol.StageTermination, false, 502, "api_error",
			"strict mode withheld the tool batch because the upstream refused the answer; zero tool calls were delivered")
	}
	return nil
}

// ValidateToolChoiceResult enforces tool_choice against generated tool blocks.
// A truncated answer is reported as truncation, not as a tool_choice rejection.
func ValidateToolChoiceResult(blocks []anthropic.ContentBlock, stopReason string, opts ResponseOptions) error {
	choice := strings.ToLower(strings.TrimSpace(opts.ToolChoiceType))
	var names []string
	for _, b := range blocks {
		if b.Type == "tool_use" {
			names = append(names, b.Name)
		}
	}
	if choice == "none" && len(names) > 0 {
		return protocol.Errorf(protocol.ReasonToolChoiceViolation, protocol.StageValidation, false, 502, "api_error", "model returned tool_use blocks although tool_choice was none")
	}
	if choice == "tool" {
		for _, name := range names {
			if name != opts.ToolChoiceName {
				return protocol.Errorf(protocol.ReasonToolChoiceViolation, protocol.StageValidation, false, 502, "api_error", fmt.Sprintf("model called tool %q although tool_choice required %q", name, opts.ToolChoiceName))
			}
		}
		if len(names) == 0 && stopReason == "end_turn" {
			return protocol.Errorf(protocol.ReasonToolChoiceViolation, protocol.StageValidation, false, 502, "api_error", fmt.Sprintf("tool_choice required %q but the model returned no tool call", opts.ToolChoiceName))
		}
	}
	if choice == "any" && len(names) == 0 && stopReason == "end_turn" {
		return protocol.Errorf(protocol.ReasonToolChoiceViolation, protocol.StageValidation, false, 502, "api_error", "tool_choice was any but the model returned no tool call")
	}
	// A non-nil map means tool declarations were validated for this request; an
	// empty non-nil map means the request offered no tools at all, so any model
	// tool call is not offered. Nil keeps compatibility behavior unchanged.
	if opts.ToolNames != nil {
		for _, name := range names {
			if _, ok := opts.ToolNames[name]; !ok {
				return protocol.Errorf(protocol.ReasonToolNotOffered, protocol.StageValidation, false, 502, "api_error", fmt.Sprintf("model called tool %q that was not offered for this request", name))
			}
		}
	}
	if len(opts.ToolSchemas) > 0 {
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			schema, ok := opts.ToolSchemas[b.Name]
			if !ok || schema == nil {
				continue
			}
			if err := ValidateToolBlockInput(b.Name, b.Input, schema); err != nil {
				prefix := "tool batch rejected"
				if opts.Mode == protocol.ModeStrict {
					prefix = "strict mode rejected the tool batch"
				}
				return protocol.Errorf(protocol.ReasonToolBatchRejected, protocol.StageValidation, false, 502, "api_error",
					fmt.Sprintf("%s: %v; zero tool calls were delivered", prefix, err))
			}
		}
	}
	return nil
}

// Blocks converts Gemini parts to Anthropic content blocks, skipping thought parts.
func Blocks(parts []*genai.Part) ([]anthropic.ContentBlock, error) {
	return BlocksWithOptions(parts, false)
}

// BlocksWithOptions converts Gemini parts to Anthropic content blocks. It is used for whole responses and for each streamed chunk; consecutive text and thinking blocks from successive chunks are merged by the stream writer.
func BlocksWithOptions(parts []*genai.Part, includeThoughts bool) ([]anthropic.ContentBlock, error) {
	return blocksWithProtocolOptions(parts, ResponseOptions{IncludeThoughts: includeThoughts})
}

func blocksWithProtocolOptions(parts []*genai.Part, opts ResponseOptions) ([]anthropic.ContentBlock, error) {
	var blocks []anthropic.ContentBlock
	toolIndex := 0
	for i, part := range parts {
		switch {
		case part == nil:
		case part.Thought:
			if opts.IncludeThoughts && part.Text != "" {
				sig := ""
				blocks = append(blocks, anthropic.ContentBlock{
					Type:      "thinking",
					Thinking:  part.Text,
					Signature: &sig,
				})
			}
		case part.FunctionCall != nil:
			input, err := json.Marshal(part.FunctionCall.Args)
			if err != nil {
				return nil, fmt.Errorf("marshal function call %d: %w", i, err)
			}
			if part.FunctionCall.Args == nil {
				input = []byte("{}")
			}
			id := newToolID(part.ThoughtSignature, part.FunctionCall.ID)
			if opts.ToolIDScope != "" {
				id = newToolIDScoped(opts.ToolIDScope, toolIndex, part.ThoughtSignature, part.FunctionCall.ID, part.FunctionCall.Name, part.FunctionCall.Args)
			}
			toolIndex++
			blocks = append(blocks, anthropic.ContentBlock{
				Type:  "tool_use",
				ID:    id,
				Name:  part.FunctionCall.Name,
				Input: input,
			})
		case part.Text != "":
			blocks = append(blocks, anthropic.ContentBlock{Type: "text", Text: part.Text})
		case part.InlineData != nil, part.FileData != nil, part.ExecutableCode != nil, part.CodeExecutionResult != nil:
			return nil, &UpstreamError{Reason: fmt.Sprintf("upstream returned part %d with a type Claude Code cannot receive", i)}
		}
	}
	return blocks, nil
}

func HasToolUse(blocks []anthropic.ContentBlock) bool {
	for _, b := range blocks {
		if b.Type == "tool_use" {
			return true
		}
	}
	return false
}

// StopReason maps a Gemini finish reason to an Anthropic stop_reason. Finish reasons that mean the turn failed (a malformed or rejected tool call, a missing thought signature) become errors: reporting them as end_turn would make Claude Code silently treat a broken turn as finished.
func StopReason(reason genai.FinishReason, hasToolUse bool) (string, error) {
	switch reason {
	case "", genai.FinishReasonUnspecified, genai.FinishReasonStop:
		if hasToolUse {
			return "tool_use", nil
		}
		return "end_turn", nil
	case genai.FinishReasonMaxTokens, genai.FinishReasonContinuation:
		return "max_tokens", nil
	case genai.FinishReasonSafety, genai.FinishReasonRecitation, genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent, genai.FinishReasonSPII, genai.FinishReasonLanguage,
		genai.FinishReasonImageSafety, genai.FinishReasonImageProhibitedContent, genai.FinishReasonImageRecitation,
		genai.FinishReasonModelArmor:
		return "refusal", nil
	default:
		return "", &UpstreamError{Reason: "Gemini stopped with finish reason " + strings.ToUpper(string(reason))}
	}
}

// Usage maps Gemini token accounting onto Anthropic's: cached prompt tokens are reported separately, as Anthropic does, and thinking tokens count as output because they are billed as output. An anomalous cache count larger than the prompt total is clamped to zero instead of producing negative input.
func Usage(meta *genai.GenerateContentResponseUsageMetadata) anthropic.Usage {
	if meta == nil {
		return anthropic.Usage{}
	}
	uncached := int(meta.PromptTokenCount - meta.CachedContentTokenCount)
	if uncached < 0 {
		uncached = 0
	}
	return anthropic.Usage{
		InputTokens:          uncached,
		OutputTokens:         int(meta.CandidatesTokenCount + meta.ThoughtsTokenCount),
		CacheReadInputTokens: int(meta.CachedContentTokenCount),
	}
}

func NewMessageID() string {
	return "msg_ns_" + rand.Text()
}
