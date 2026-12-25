package translate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/protocol"
)

// Request is a translated Anthropic Messages request, ready for genai's Models.GenerateContent / GenerateContentStream / CountTokens.
type Request struct {
	Contents []*genai.Content
	Config   *genai.GenerateContentConfig
	// ThinkingLevel is the request's effort mapped onto Gemini's thinking levels, empty when the request names none or an effort NeoSwitch does not know. It is kept out of Config so each backend decides whether to apply it: the Antigravity ACP route selects agy's thought level from it, and the Gemini API route sends it as thinkingConfig.thinkingLevel, dropping it for the rest of the backend's life if the model rejects it, because per-model support for each level has not been verified against the live API.
	ThinkingLevel genai.ThinkingLevel
	// IncludeThoughts asks the backend and response translator to forward upstream thought summaries as Anthropic thinking blocks. Disabled by default; enabled via NEOSWITCH_SHOW_THINKING.
	IncludeThoughts bool
	// WebSearch is set when the request offers nothing but Anthropic's web search server tool, which is how Claude Code's WebSearch tool asks for one search. A backend that can search answers it with its own search (server.WebSearcher); for the others it stays unsupported (WebSearchUnsupported).
	WebSearch *WebSearch
	// Origin is who in Claude Code sent the request, empty when Claude Code did not say. Backends that keep state per conversation use it to tell the main thread from requests that share its history; the Gemini API route, which keeps none, ignores it.
	Origin Origin
	// Mode and PolicyRev are fixed before the turn starts. Backends and the
	// response translator read them to enforce strict guarantees or report
	// compatibility degradations.
	Mode      protocol.Mode
	PolicyRev string
	// TaskID is an explicit logical-turn identity supplied by the workflow.
	TaskID string
	// RequestedModel is the client-visible model alias, distinct from the
	// model a backend actually selects and sends.
	RequestedModel string
	// RequestedEffort is the effort named by the client (including budget
	// notation); ThinkingLevel is its mapped upstream level.
	RequestedEffort     string
	EffortApproximate   bool
	EffortSource        string
	Approvals           protocol.Approvals
	RequiredConstraints map[string]bool
	// Trace, when non-nil, collects redacted attempt/action records.
	Trace *protocol.Turn
	// Purpose overrides the attempt purpose derived from the trace turn for
	// auxiliary calls such as safeguard, search or parameter repair.
	Purpose string
	// Budget bounds bytes retained by this turn (pending chunks, decoder
	// buffers, replay cache).
	Budget *protocol.TurnBudget
	// ToolIDScope makes response tool IDs deterministic across re-fetches of
	// the same logical turn when set.
	ToolIDScope string
	// ToolChoiceType/Name preserve the client's tool_choice for final response
	// validation, which genai's config alone cannot express for all paths.
	ToolChoiceType string
	ToolChoiceName string
}

// WebSearch is the configuration of a web search request.
type WebSearch struct {
	AllowedDomains []string
	BlockedDomains []string
	// MaxUses is how many searches the request allows, 0 for no limit.
	MaxUses int
}

// SearchResult is what a web search found, for the response NeoSwitch builds in the shape of Anthropic's web search server tool.
type SearchResult struct {
	// Queries are the searches run, in order.
	Queries []string
	Links   []SearchLink
	// Summary is the searching model's account of the results, "" when there is none.
	Summary string
	// ErrorCode is set when the search failed in a way Claude Code reports as a web search error: "unavailable" or "max_uses_exceeded".
	ErrorCode string
	Usage     *genai.GenerateContentResponseUsageMetadata
}

// SearchLink is one page a search found.
type SearchLink struct {
	Title, URL string
}

// WebSearchUnsupported is the error for a web search request on a backend that cannot search.
func WebSearchUnsupported() *UnsupportedError {
	return unsupportedServerTool("web_search").(*UnsupportedError)
}

// Origin is what Claude Code's hint headers say about a request. It sends them only when CLAUDE_CODE_GATEWAY_HINT_HEADERS is set, which NeoSwitch does for the projects it switches.
type Origin struct {
	// Session is the Claude Code session (X-Claude-Code-Session-Id).
	Session string
	// Class is main, subagent, workflow, compaction, auxiliary or side_reply (x-claude-code-request-class).
	Class string
	// Kind narrows a background request down, such as followup-generation or summary-extraction (x-claude-1p-request-class).
	Kind string
	// Agent is the subagent or workflow agent that sent the request (x-claude-code-agent-id).
	Agent string
	// AutoModeCheck is true when the request matches Claude Code's client-side Auto Mode safety check shape (auxiliary, tool-free, <transcript>...</transcript>), so backends can route it to the fast safeguard/background model at low thinking without keeping an ephemeral session in the idle pool.
	AutoModeCheck bool
}

// thinkingLevels maps Claude Code's effort onto Gemini's thinking levels. Gemini has no level above XHIGH, so max shares it.
var thinkingLevels = map[string]genai.ThinkingLevel{
	"low":    genai.ThinkingLevelLow,
	"medium": genai.ThinkingLevelMedium,
	"high":   genai.ThinkingLevelHigh,
	"xhigh":  genai.ThinkingLevelXhigh,
	"max":    genai.ThinkingLevelXhigh,
}

// thinkingBudgetToLevel maps an Anthropic manual thinking.budget_tokens value onto Gemini's thinking levels for clients that send budget_tokens instead of output_config.effort. Thresholds are midpoints between common 4k/8k/16k/32k reasoning tiers.
func thinkingBudgetToLevel(budget int) genai.ThinkingLevel {
	switch {
	case budget <= 0:
		return ""
	case budget >= 24000:
		return genai.ThinkingLevelXhigh
	case budget >= 12000:
		return genai.ThinkingLevelHigh
	case budget >= 6000:
		return genai.ThinkingLevelMedium
	default:
		return genai.ThinkingLevelLow
	}
}

type toolCall struct {
	name   string
	callID string
	// clientID is the caller-visible tool_use id, used only for redacted mapping
	// and diagnostics; it is never sent upstream.
	clientID string
	// order is the position of the call in the conversation, used to put parallel results back in call order.
	order int
}

// internalToolID returns the stable internal/upstream call ID for a historical
// tool_use. Calls minted by NeoSwitch carry the upstream ID; foreign client IDs
// (for example a session started on Anthropic) get a deterministic synthetic ID
// so calls and results pair uniquely even when two calls share a tool name.
func internalToolID(clientID, upstreamID string) string {
	if strings.TrimSpace(upstreamID) != "" {
		return upstreamID
	}
	return "tool_ns_hist_" + protocol.Digest(clientID)[:16]
}

// ProtocolToolLink builds the redacted client/internal/upstream mapping record
// for one tool_use block ID. Raw client and upstream tool IDs are never stored,
// only stable digests, so generated tool blocks and replayed history produce the
// same references.
func ProtocolToolLink(clientID, name string) protocol.ToolLinkRecord {
	meta := parseToolID(clientID)
	internal := internalToolID(clientID, meta.CallID)
	link := protocol.ToolLinkRecord{
		ClientRef:   "client_" + protocol.Digest(clientID)[:16],
		InternalRef: "internal_" + protocol.Digest(internal)[:16],
		Result:      "pending",
		Tool:        name,
	}
	if strings.TrimSpace(meta.CallID) != "" {
		link.UpstreamRef = "upstream_" + protocol.Digest(meta.CallID)[:16]
	}
	return link
}

// Options tunes request translation for Anthropic beta features negotiated via request headers.
type Options struct {
	// MidConversationToolChanges enables mid-conversation-tool-changes semantics: top-level tools marked defer_loading:true stay in the catalog until activated by a role:"system" tool_addition (or tool_result tool_reference) block.
	MidConversationToolChanges bool
	// Mode selects compatibility or strict validation. Empty means compat.
	Mode                protocol.Mode
	PolicyRev           string
	TaskID              string
	RequestedModel      string
	Approvals           protocol.Approvals
	RequiredConstraints map[string]bool
	Trace               *protocol.Turn
	ToolIDScope         string
}

// ToGemini translates an Anthropic Messages request. It does not require max_tokens so that /v1/messages/count_tokens can reuse it; the /v1/messages handler enforces that field itself.
func ToGemini(in anthropic.MessagesRequest) (Request, error) {
	return ToGeminiWithOptions(in, Options{})
}

// ToGeminiWithOptions translates an Anthropic Messages request with optional beta header hints.
func ToGeminiWithOptions(in anthropic.MessagesRequest, opts Options) (Request, error) {
	if len(in.Messages) == 0 {
		return Request{}, fmt.Errorf("messages must not be empty")
	}
	mode := opts.Mode
	if mode == "" {
		mode = protocol.ModeCompat
	}
	policyRev := opts.PolicyRev
	if policyRev == "" {
		policyRev = protocol.PolicyRev
	}
	config := &genai.GenerateContentConfig{
		MaxOutputTokens: int32(in.MaxTokens),
		Temperature:     toFloat32(in.Temperature),
		TopP:            toFloat32(in.TopP),
		StopSequences:   in.Stop,
	}
	if in.TopK != nil {
		k := float32(*in.TopK)
		config.TopK = &k
	}

	// Resolve requested effort separately from the mapped upstream level so
	// the trace can distinguish missing, approximate and exact selections.
	requestedEffort, fromBudget := "", false
	if in.OutputConfig != nil {
		requestedEffort = strings.ToLower(strings.TrimSpace(in.OutputConfig.Effort))
	}
	thinkingEnabled := in.Thinking != nil && strings.EqualFold(strings.TrimSpace(in.Thinking.Type), "enabled") && in.Thinking.BudgetTokens > 0
	if requestedEffort == "" && thinkingEnabled {
		fromBudget = true
		requestedEffort = fmt.Sprintf("budget_tokens:%d", in.Thinking.BudgetTokens)
	}
	if mode == protocol.ModeStrict {
		if requestedEffort == "" {
			return Request{}, protocol.Errorf(protocol.ReasonMissingEffort, protocol.StageValidation, false, 400, "invalid_request_error", "strict mode requires an explicit output_config.effort; no request was sent")
		}
		if !fromBudget {
			if _, ok := thinkingLevels[requestedEffort]; !ok {
				return Request{}, protocol.Errorf(protocol.ReasonUnknownEffort, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("strict mode cannot satisfy unknown effort %q; no request was sent", requestedEffort))
			}
			if requestedEffort == "max" && !opts.Approvals.AllowsEffort("max") {
				return Request{}, protocol.Errorf(protocol.ReasonEffortApproximationDenied, protocol.StageValidation, false, 400, "invalid_request_error", "strict mode cannot represent effort \"max\" exactly upstream (only xhigh is offered); use xhigh or approve effort:max; no request was sent")
			}
		} else if !opts.Approvals.AllowsEffort("budget_tokens") {
			return Request{}, protocol.Errorf(protocol.ReasonEffortApproximationDenied, protocol.StageValidation, false, 400, "invalid_request_error", "strict mode cannot guarantee a manual thinking.budget_tokens value upstream; use output_config.effort or approve effort:budget_tokens; no request was sent")
		}
	}

	system, err := systemInstruction(in.System)
	if err != nil {
		return Request{}, err
	}
	config.SystemInstruction = system

	search := soleWebSearch(in.Tools)
	mctcActive := opts.MidConversationToolChanges || hasMidConversationToolBlocks(in.Messages)
	var ts *toolSet
	if search == nil {
		ts = newToolSet(mode, opts.Trace)
		if err := ts.seed(in.Tools, mctcActive); err != nil {
			return Request{}, err
		}
		if config.ToolConfig, err = toolConfig(in.ToolChoice); err != nil {
			return Request{}, err
		}
	}

	calls := map[string]toolCall{}
	resultsSeen := map[string]string{}
	var toolLinks []protocol.ToolLinkRecord
	linkIndex := map[string]int{}
	var contents []*genai.Content
	for i, message := range in.Messages {
		if message.Role == "system" {
			// Claude Code inserts mid-conversation system messages (environment blocks, reminders, and mid-conversation tool_addition / tool_removal changes). Text parts append to systemInstruction in order; tool changes mutate the active tool set.
			parts, err := midSystemParts(message.Content, ts, search != nil)
			if err != nil {
				return Request{}, fmt.Errorf("messages[%d]: %w", i, err)
			}
			if len(parts) > 0 {
				if config.SystemInstruction == nil {
					config.SystemInstruction = &genai.Content{}
				}
				config.SystemInstruction.Parts = append(config.SystemInstruction.Parts, parts...)
			}
			continue
		}
		if message.Role != "user" && message.Role != "assistant" {
			return Request{}, fmt.Errorf("messages[%d]: unsupported role %q", i, message.Role)
		}
		blocks, err := decodeBlocks(message.Content)
		if err != nil {
			return Request{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		content := &genai.Content{Role: geminiRole(message.Role)}
		var results []toolResultSlot
		for j, block := range blocks {
			if block.Type == "tool_use" {
				if _, duplicate := calls[block.ID]; duplicate {
					return Request{}, protocol.Errorf(protocol.ReasonDuplicateToolUseID, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("messages[%d].content[%d]: duplicate tool_use id; each call must have one definition", i, j))
				}
				link := ProtocolToolLink(block.ID, block.Name)
				linkIndex[block.ID] = len(toolLinks)
				toolLinks = append(toolLinks, link)
			}
			if block.Type == "tool_result" {
				digest := toolResultDigest(block)
				if previous, seen := resultsSeen[block.ToolUseID]; seen {
					if previous != digest {
						return Request{}, protocol.Errorf(protocol.ReasonConflictingToolResult, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("messages[%d].content[%d]: conflicting tool_result receipts for the same tool_use; refusing the request", i, j))
					}
					if opts.Trace != nil {
						opts.Trace.AddDiagnostic(protocol.Diagnostic{Code: "duplicate_tool_result_deduplicated", Stage: protocol.StageTranslate, Message: "An exact duplicate tool_result receipt was counted once"})
					}
					continue
				}
				resultsSeen[block.ToolUseID] = digest
			}
			parts, err := blockToParts(block, message.Role, calls, ts, mctcActive, mode, opts.Trace)
			if err != nil {
				return Request{}, fmt.Errorf("messages[%d].content[%d]: %w", i, j, err)
			}
			if block.Type == "tool_result" {
				if idx, ok := linkIndex[block.ToolUseID]; ok {
					if block.IsError {
						toolLinks[idx].Result = "error"
					} else {
						toolLinks[idx].Result = "ok"
					}
				}
				results = append(results, toolResultSlot{index: len(content.Parts), order: calls[block.ToolUseID].order})
			}
			content.Parts = append(content.Parts, parts...)
		}
		orderToolResults(content.Parts, results)
		if message.Role == "assistant" {
			signUnsignedStep(content.Parts)
		}
		// A message can legitimately translate to nothing (an assistant turn holding only Claude thinking blocks, or an empty text block). Gemini rejects contents without parts, so such turns are dropped rather than sent.
		if len(content.Parts) > 0 {
			contents = append(contents, content)
		}
	}
	if len(toolLinks) > 0 && opts.Trace != nil {
		opts.Trace.SetToolLinks(toolLinks)
	}
	if opts.Trace != nil {
		pending := make([]toolCall, 0)
		for id, call := range calls {
			if _, answered := resultsSeen[id]; !answered {
				pending = append(pending, call)
			}
		}
		if len(pending) > 0 {
			slices.SortFunc(pending, func(a, b toolCall) int { return a.order - b.order })
			parts := make([]string, 0, 8)
			for i, call := range pending {
				if i == 8 {
					parts = append(parts, fmt.Sprintf("and %d more", len(pending)-8))
					break
				}
				parts = append(parts, fmt.Sprintf("#%d %s (client_ref=client_%s)", call.order+1, call.name, protocol.Digest(call.clientID)[:8]))
			}
			opts.Trace.AddDiagnostic(protocol.Diagnostic{
				Code:     "tool_result_pending",
				Stage:    protocol.StageValidation,
				Message:  fmt.Sprintf("%d tool call(s) have no receipt yet and remain pending: %s", len(pending), strings.Join(parts, ", ")),
				Severity: "info",
			})
		}
	}
	if len(contents) == 0 {
		return Request{}, fmt.Errorf("messages contain no content Gemini can accept")
	}
	if search == nil && ts != nil {
		config.Tools = ts.build()
		reconcileToolConfig(config, ts, mode, opts.Trace)
		if mode == protocol.ModeStrict && in.ToolChoice != nil {
			switch in.ToolChoice.Type {
			case "tool":
				if _, ok := ts.active[strings.TrimSpace(in.ToolChoice.Name)]; !ok {
					return Request{}, protocol.Errorf(protocol.ReasonToolChoiceTargetMissing, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("tool_choice requires tool %q, which is not in the effective tool definitions; no request was sent", in.ToolChoice.Name))
				}
			case "any":
				if len(ts.active) == 0 {
					return Request{}, protocol.Errorf(protocol.ReasonToolChoiceViolation, protocol.StageValidation, false, 400, "invalid_request_error", "tool_choice \"any\" requires at least one available tool; no request was sent")
				}
			}
		}
	}
	out := Request{Contents: contents, Config: config, WebSearch: search, Mode: mode, PolicyRev: policyRev, TaskID: opts.TaskID, Approvals: opts.Approvals, RequiredConstraints: opts.RequiredConstraints, Trace: opts.Trace, ToolIDScope: opts.ToolIDScope, RequestedEffort: requestedEffort}
	if opts.RequestedModel != "" {
		out.RequestedModel = opts.RequestedModel
	} else {
		out.RequestedModel = in.Model
	}
	if in.ToolChoice != nil {
		out.ToolChoiceType = in.ToolChoice.Type
		out.ToolChoiceName = in.ToolChoice.Name
	}
	switch {
	case fromBudget:
		out.EffortApproximate = true
		out.EffortSource = "approximate"
		if thinkingEnabled {
			out.ThinkingLevel = thinkingBudgetToLevel(in.Thinking.BudgetTokens)
		}
	case requestedEffort != "":
		if level, ok := thinkingLevels[requestedEffort]; ok {
			out.ThinkingLevel = level
			if requestedEffort == "max" {
				out.EffortApproximate = true
				out.EffortSource = "approximate"
			} else {
				out.EffortSource = "native"
			}
		} else {
			// Compatibility mode keeps unknown effort as an unmapped hint.
			out.EffortSource = "unknown"
		}
	default:
		out.EffortSource = "missing"
	}
	return out, nil
}

func toolResultDigest(block anthropic.ContentBlock) string {
	payload := append([]byte(fmt.Sprintf("err=%t\n", block.IsError)), bytes.TrimSpace(block.Content)...)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func systemInstruction(raw json.RawMessage) (*genai.Content, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	parts, err := systemParts(raw)
	if err != nil {
		return nil, fmt.Errorf("system: %w", err)
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return &genai.Content{Parts: parts}, nil
}

// systemParts decodes system content (a string or text blocks) into non-empty text parts.
func systemParts(raw json.RawMessage) ([]*genai.Part, error) {
	blocks, err := decodeBlocks(raw)
	if err != nil {
		return nil, err
	}
	var parts []*genai.Part
	for i, b := range blocks {
		if b.Type != "text" {
			return nil, fmt.Errorf("system content[%d]: block type %q is not supported", i, b.Type)
		}
		if b.Text != "" {
			parts = append(parts, &genai.Part{Text: b.Text})
		}
	}
	return parts, nil
}

// hasMidConversationToolBlocks reports whether any mid-conversation role:"system" message carries tool_addition or tool_removal blocks.
func hasMidConversationToolBlocks(messages []anthropic.Message) bool {
	for _, m := range messages {
		if m.Role != "system" {
			continue
		}
		blocks, err := decodeBlocks(m.Content)
		if err != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_addition" || b.Type == "tool_removal" {
				return true
			}
		}
	}
	return false
}

// midSystemParts decodes a mid-conversation role:"system" message: text blocks append to systemInstruction while tool_addition and tool_removal blocks mutate ts.
func midSystemParts(raw json.RawMessage, ts *toolSet, isWebSearch bool) ([]*genai.Part, error) {
	blocks, err := decodeBlocks(raw)
	if err != nil {
		return nil, err
	}
	var parts []*genai.Part
	for i, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, &genai.Part{Text: b.Text})
			}
		case "tool_addition":
			if isWebSearch {
				return nil, fmt.Errorf("system content[%d]: cannot add tools to a web search request", i)
			}
			if b.Tool == nil {
				return nil, fmt.Errorf("system content[%d]: tool_addition is missing tool", i)
			}
			switch b.Tool.Type {
			case "tool_reference":
				if err := ts.addReference(firstNonEmpty(b.Tool.Name, b.Tool.ToolName)); err != nil {
					return nil, fmt.Errorf("system content[%d]: %w", i, err)
				}
			case "tool_definition":
				if err := ts.addDefinition(b.Tool.Definition); err != nil {
					return nil, fmt.Errorf("system content[%d]: %w", i, err)
				}
			default:
				return nil, fmt.Errorf("system content[%d]: tool_addition tool type %q is not supported", i, b.Tool.Type)
			}
		case "tool_removal":
			if b.Tool == nil {
				return nil, fmt.Errorf("system content[%d]: tool_removal is missing tool", i)
			}
			if b.Tool.Type != "tool_reference" {
				return nil, fmt.Errorf("system content[%d]: tool_removal tool type %q is not supported", i, b.Tool.Type)
			}
			name := firstNonEmpty(b.Tool.Name, b.Tool.ToolName)
			if strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("system content[%d]: tool_removal requires tool name", i)
			}
			if !isWebSearch && ts != nil {
				ts.remove(name)
			}
		default:
			return nil, fmt.Errorf("system content[%d]: block type %q is not supported", i, b.Type)
		}
	}
	return parts, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// soleWebSearch returns the web search configuration of a request whose only tool is Anthropic's web search server tool, and nil otherwise. A web search offered next to other tools stays unsupported: the model would have to choose between them, and only Anthropic's API runs that tool inside a turn.
func soleWebSearch(in []anthropic.Tool) *WebSearch {
	if len(in) != 1 || !strings.HasPrefix(in[0].Type, "web_search_") {
		return nil
	}
	return &WebSearch{AllowedDomains: in[0].AllowedDomains, BlockedDomains: in[0].BlockedDomains, MaxUses: in[0].MaxUses}
}

// toolSet resolves the effective ordered set of Gemini function declarations across top-level tools and mid-conversation tool_addition / tool_removal blocks.
type toolSet struct {
	order   []string
	active  map[string]*genai.FunctionDeclaration
	catalog map[string]anthropic.Tool
	skipped map[string]struct{}
	removed map[string]bool
	mode    protocol.Mode
	trace   *protocol.Turn
}

func newToolSet(mode protocol.Mode, trace *protocol.Turn) *toolSet {
	if mode == "" {
		mode = protocol.ModeCompat
	}
	return &toolSet{
		active:  map[string]*genai.FunctionDeclaration{},
		catalog: map[string]anthropic.Tool{},
		skipped: map[string]struct{}{},
		removed: map[string]bool{},
		mode:    mode,
		trace:   trace,
	}
}

func (ts *toolSet) checkDuplicateDefinition(name, label string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if _, exists := ts.catalog[name]; exists && !ts.removed[name] {
		if ts.mode == protocol.ModeStrict {
			return protocol.Errorf(protocol.ReasonDuplicateToolDefinition, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("%s: duplicate tool definition %q; no request was sent", label, name))
		}
		if ts.trace != nil {
			ts.trace.AddDiagnostic(protocol.Diagnostic{Code: "duplicate_tool_definition_replaced", Stage: protocol.StageTranslate, Message: fmt.Sprintf("Duplicate tool definition %q was replaced by the later definition (compat mode)", name)})
		}
	}
	return nil
}

func (ts *toolSet) seed(in []anthropic.Tool, mctcActive bool) error {
	for i, tool := range in {
		if strings.HasPrefix(tool.Type, "advisor_") {
			// The advisor tool only offers the model an optional second opinion from another Claude model. Leaving it out keeps every request answerable; the routed model simply never consults an advisor.
			if name := strings.TrimSpace(tool.Name); name != "" {
				ts.skipped[name] = struct{}{}
			}
			continue
		}
		label := fmt.Sprintf("tools[%d]", i)
		if err := ts.checkDuplicateDefinition(tool.Name, label); err != nil {
			return err
		}
		if mctcActive && tool.DeferLoading {
			if strings.TrimSpace(tool.Name) == "" {
				return fmt.Errorf("tools[%d]: name must not be empty", i)
			}
			ts.catalog[tool.Name] = tool
			continue
		}
		decl, err := toolToDeclaration(tool, label)
		if err != nil {
			return err
		}
		ts.catalog[tool.Name] = tool
		ts.upsert(decl)
	}
	return nil
}

func (ts *toolSet) upsert(decl *genai.FunctionDeclaration) {
	if _, exists := ts.active[decl.Name]; !exists {
		ts.order = append(ts.order, decl.Name)
	}
	ts.active[decl.Name] = decl
}

func (ts *toolSet) addReference(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("tool_addition tool_reference requires name")
	}
	if _, skip := ts.skipped[name]; skip {
		return nil
	}
	if _, exists := ts.active[name]; exists {
		return nil
	}
	tool, ok := ts.catalog[name]
	if !ok {
		return fmt.Errorf("tool_addition references unknown tool %q", name)
	}
	decl, err := toolToDeclaration(tool, fmt.Sprintf("tool_addition %q", name))
	if err != nil {
		return err
	}
	delete(ts.removed, name)
	ts.upsert(decl)
	return nil
}

func (ts *toolSet) addDefinition(def *anthropic.Tool) error {
	if def == nil {
		return fmt.Errorf("tool_addition tool_definition requires definition")
	}
	if strings.HasPrefix(def.Type, "advisor_") {
		if name := strings.TrimSpace(def.Name); name != "" {
			ts.skipped[name] = struct{}{}
		}
		return nil
	}
	if err := ts.checkDuplicateDefinition(def.Name, "tool_addition"); err != nil {
		return err
	}
	decl, err := toolToDeclaration(*def, "tool_addition")
	if err != nil {
		return err
	}
	ts.catalog[def.Name] = *def
	delete(ts.removed, def.Name)
	ts.upsert(decl)
	return nil
}

func (ts *toolSet) remove(name string) {
	name = strings.TrimSpace(name)
	if _, exists := ts.active[name]; !exists {
		return
	}
	delete(ts.active, name)
	ts.order = slices.DeleteFunc(ts.order, func(n string) bool { return n == name })
	// A later tool_addition may redefine a removed tool (updated parameters)
	// without that being a duplicate definition.
	ts.removed[name] = true
}

func (ts *toolSet) activateFromToolResult(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if _, skip := ts.skipped[name]; skip {
		return nil
	}
	if _, exists := ts.active[name]; exists {
		return nil
	}
	tool, ok := ts.catalog[name]
	if !ok {
		return nil
	}
	decl, err := toolToDeclaration(tool, fmt.Sprintf("tool_reference %q", name))
	if err != nil {
		return err
	}
	delete(ts.removed, name)
	ts.upsert(decl)
	return nil
}

func (ts *toolSet) build() []*genai.Tool {
	declarations := make([]*genai.FunctionDeclaration, 0, len(ts.order))
	for _, name := range ts.order {
		if decl, ok := ts.active[name]; ok {
			declarations = append(declarations, decl)
		}
	}
	if len(declarations) == 0 {
		return nil
	}
	// All functions go in one Tool: the Gemini API documents function declarations as a list inside a single tool entry.
	return []*genai.Tool{{FunctionDeclarations: declarations}}
}

func toolToDeclaration(tool anthropic.Tool, label string) (*genai.FunctionDeclaration, error) {
	if tool.Type != "" && tool.Type != "custom" {
		return nil, fmt.Errorf("%s: %w", label, unsupportedServerTool(tool.Type))
	}
	if strings.TrimSpace(tool.Name) == "" {
		return nil, fmt.Errorf("%s: name must not be empty", label)
	}
	declaration := &genai.FunctionDeclaration{Name: tool.Name, Description: tool.Description}
	if len(bytes.TrimSpace(tool.InputSchema)) > 0 {
		var schema any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			return nil, fmt.Errorf("%s %q input_schema: %w", label, tool.Name, err)
		}
		// parametersJsonSchema takes JSON Schema as-is. The older `parameters` field only accepts an OpenAPI subset and rejects keywords Claude Code and MCP schemas routinely carry ($schema, additionalProperties, propertyNames, ...).
		declaration.ParametersJsonSchema = schema
	}
	return declaration, nil
}

// reconcileToolConfig drops toolConfig when mid-conversation tool_removal
// leaves no active tools or removes every tool allowed by tool_choice,
// preventing upstream HTTP 400s. Strict mode reports the conflicting forced
// tool instead of silently dropping the constraint.
func reconcileToolConfig(config *genai.GenerateContentConfig, ts *toolSet, mode protocol.Mode, trace *protocol.Turn) {
	if config.ToolConfig == nil {
		return
	}
	if len(config.Tools) == 0 {
		if config.ToolConfig.FunctionCallingConfig != nil && config.ToolConfig.FunctionCallingConfig.Mode != genai.FunctionCallingConfigModeNone {
			if mode == protocol.ModeStrict {
				// Caller validates any/tool after reconciliation against ts.active.
				_ = trace
			} else if trace != nil {
				trace.AddDiagnostic(protocol.Diagnostic{Code: "tool_choice_dropped_no_tools", Stage: protocol.StageTranslate, Message: "tool_choice was dropped because no tool definitions remain after mid-conversation changes (compat mode)"})
			}
		}
		config.ToolConfig = nil
		return
	}
	fc := config.ToolConfig.FunctionCallingConfig
	if fc == nil || len(fc.AllowedFunctionNames) == 0 {
		return
	}
	kept := make([]string, 0, len(fc.AllowedFunctionNames))
	for _, name := range fc.AllowedFunctionNames {
		if _, ok := ts.active[name]; ok {
			kept = append(kept, name)
		}
	}
	if len(kept) == 0 {
		if mode == protocol.ModeCompat && trace != nil {
			trace.AddDiagnostic(protocol.Diagnostic{Code: "tool_choice_dropped_target_removed", Stage: protocol.StageTranslate, Message: "Forced tool_choice was dropped because its target was removed mid-conversation (compat mode)"})
		}
		config.ToolConfig = nil
		return
	}
	fc.AllowedFunctionNames = kept
}

func toolConfig(choice *anthropic.ToolChoice) (*genai.ToolConfig, error) {
	if choice == nil {
		return nil, nil
	}
	config := &genai.FunctionCallingConfig{}
	switch choice.Type {
	case "auto":
		config.Mode = genai.FunctionCallingConfigModeAuto
	case "any":
		config.Mode = genai.FunctionCallingConfigModeAny
	case "none":
		config.Mode = genai.FunctionCallingConfigModeNone
	case "tool":
		if strings.TrimSpace(choice.Name) == "" {
			return nil, fmt.Errorf("tool_choice of type tool requires name")
		}
		config.Mode = genai.FunctionCallingConfigModeAny
		config.AllowedFunctionNames = []string{choice.Name}
	default:
		return nil, fmt.Errorf("tool_choice type %q is not supported", choice.Type)
	}
	return &genai.ToolConfig{FunctionCallingConfig: config}, nil
}

// toolResultSlot is the position of a translated tool_result part in its content and the order of the call it answers.
type toolResultSlot struct {
	index int
	order int
}

// orderToolResults puts function responses into the order of the calls they answer, leaving other parts where they are. Claude Code sends parallel tool results in the order the tools finished; the Gemini Developer API returns calls without IDs, so Gemini pairs responses with same-name calls by position and would otherwise hand the model one file's content as another's.
func orderToolResults(parts []*genai.Part, slots []toolResultSlot) {
	if len(slots) < 2 {
		return
	}
	sorted := slices.Clone(slots)
	slices.SortStableFunc(sorted, func(a, b toolResultSlot) int { return a.order - b.order })
	responses := make([]*genai.Part, len(sorted))
	for i, slot := range sorted {
		responses[i] = parts[slot.index]
	}
	for i, slot := range slots {
		parts[slot.index] = responses[i]
	}
}

func decodeJSONObject(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func blockToParts(block anthropic.ContentBlock, role string, calls map[string]toolCall, ts *toolSet, mctcActive bool, mode protocol.Mode, trace *protocol.Turn) ([]*genai.Part, error) {
	switch block.Type {
	case "text":
		if block.Text == "" {
			// Gemini rejects a part with no data; an empty Anthropic text block carries nothing.
			return nil, nil
		}
		return []*genai.Part{{Text: block.Text}}, nil
	case "thinking", "redacted_thinking":
		// Claude's reasoning is signed for Anthropic and has no Gemini representation. It appears in history only when a session started on Claude is resumed here.
		return nil, nil
	case "advisor_tool_result":
		// Advisor consultations run on Anthropic's servers and show up in history only when a session started on Claude is resumed here. The routed model never had the advisor tool, so the exchange is dropped like Claude's thinking.
		return nil, nil
	case "server_tool_use":
		if block.Name == "advisor" {
			return nil, nil
		}
		return nil, fmt.Errorf("content block type %q is not supported", block.Type)
	case "image", "document":
		part, err := mediaPart(block)
		if err != nil {
			return nil, err
		}
		return []*genai.Part{part}, nil
	case "tool_use":
		if role != "assistant" {
			return nil, fmt.Errorf("tool_use is only valid in assistant messages")
		}
		if strings.TrimSpace(block.ID) == "" || strings.TrimSpace(block.Name) == "" {
			return nil, fmt.Errorf("tool_use requires id and name")
		}
		var args map[string]any
		if len(block.Input) > 0 && string(block.Input) != "null" {
			if err := decodeJSONObject(block.Input, &args); err != nil {
				return nil, fmt.Errorf("tool_use %q input: %w", block.Name, err)
			}
		}
		meta := parseToolID(block.ID)
		callID := internalToolID(block.ID, meta.CallID)
		calls[block.ID] = toolCall{name: block.Name, callID: callID, clientID: block.ID, order: len(calls)}
		return []*genai.Part{{
			FunctionCall:     &genai.FunctionCall{ID: callID, Name: block.Name, Args: args},
			ThoughtSignature: meta.Signature,
		}}, nil
	case "tool_result":
		if role != "user" {
			return nil, fmt.Errorf("tool_result is only valid in user messages")
		}
		if _, ok := calls[block.ToolUseID]; !ok {
			return nil, protocol.Errorf(protocol.ReasonUnknownToolResult, protocol.StageValidation, false, 400, "invalid_request_error", fmt.Sprintf("tool_result references an unknown tool_use_id (client_ref=client_%s); no tool receipt was paired", protocol.Digest(block.ToolUseID)[:8]))
		}
		// A structurally valid partial batch is allowed: results may arrive
		// for a subset of earlier calls and remain pending until provided.
		call := calls[block.ToolUseID]
		text, media, err := toolResultContent(block.Content, ts, mctcActive)
		if err != nil {
			return nil, fmt.Errorf("tool_result %q: %w", block.ToolUseID, err)
		}
		key := "output"
		if block.IsError {
			key = "error"
		}
		return []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID:       call.callID,
			Name:     call.name,
			Response: map[string]any{key: text},
			Parts:    media,
		}}}, nil
	default:
		return nil, fmt.Errorf("content block type %q is not supported", block.Type)
	}
}

func mediaPart(block anthropic.ContentBlock) (*genai.Part, error) {
	if block.Source == nil {
		return nil, fmt.Errorf("%s block is missing source", block.Type)
	}
	switch block.Source.Type {
	case "base64":
		if block.Source.MediaType == "" {
			return nil, fmt.Errorf("%s block is missing media_type", block.Type)
		}
		data, err := base64.StdEncoding.DecodeString(block.Source.Data)
		if err != nil {
			return nil, fmt.Errorf("%s block data is not valid base64: %w", block.Type, err)
		}
		return &genai.Part{InlineData: &genai.Blob{MIMEType: block.Source.MediaType, Data: data}}, nil
	case "text":
		if block.Type != "document" {
			return nil, fmt.Errorf("%s block source type text is not supported", block.Type)
		}
		if block.Source.Data == "" {
			return nil, fmt.Errorf("document block text is empty")
		}
		return &genai.Part{Text: block.Source.Data}, nil
	default:
		// URL sources would make NeoSwitch fetch arbitrary URLs on the caller's behalf; Gemini's fileData only accepts its own file URIs.
		if block.Source.Type == "url" {
			return nil, &UnsupportedError{Message: "NeoSwitch cannot send " + block.Type + "s given as web links to this model. Download the file and attach it instead."}
		}
		return nil, fmt.Errorf("%s source type %q is not supported", block.Type, block.Source.Type)
	}
}

// unsupportedServerTool explains that a tool Anthropic runs on its own servers, such as web search, does not exist on the model NeoSwitch routes to.
func unsupportedServerTool(typ string) error {
	if strings.HasPrefix(typ, "web_search") {
		return &UnsupportedError{Message: "Web search (WebSearch) does not work with NeoSwitch on a Gemini API key. Sign in with /neoswitch:login to search with Google through Antigravity, ask without web search, or run /neoswitch:off to continue this session on Claude."}
	}
	if strings.HasPrefix(typ, "web_fetch") {
		return &UnsupportedError{Message: "Fetching web pages with Claude's built-in web fetch does not work with NeoSwitch. Ask without it, or run /neoswitch:off to continue this session on Claude."}
	}
	return &UnsupportedError{Message: fmt.Sprintf("Claude's built-in %q tool does not work with NeoSwitch. Ask without it, or run /neoswitch:off to continue this session on Claude.", typ)}
}

// toolResultContent splits Anthropic tool_result content into the text Gemini receives in functionResponse.response and the images it receives as multimodal functionResponse parts.
func toolResultContent(raw json.RawMessage, ts *toolSet, mctcActive bool) (string, []*genai.FunctionResponsePart, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return "", nil, nil
	}
	blocks, err := decodeBlocks(raw)
	if err != nil {
		return "", nil, err
	}
	var texts []string
	var media []*genai.FunctionResponsePart
	for i, block := range blocks {
		switch block.Type {
		case "text":
			texts = append(texts, block.Text)
		case "tool_reference":
			if mctcActive && ts != nil {
				if err := ts.activateFromToolResult(firstNonEmpty(block.ToolName, block.Name)); err != nil {
					return "", nil, fmt.Errorf("content[%d]: %w", i, err)
				}
			}
		case "image", "document":
			part, err := mediaPart(block)
			if err != nil {
				return "", nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			if part.InlineData == nil {
				texts = append(texts, part.Text)
				continue
			}
			media = append(media, &genai.FunctionResponsePart{InlineData: &genai.FunctionResponseBlob{
				MIMEType: part.InlineData.MIMEType,
				Data:     part.InlineData.Data,
			}})
		default:
			return "", nil, fmt.Errorf("content[%d]: block type %q is not supported", i, block.Type)
		}
	}
	return strings.Join(texts, "\n"), media, nil
}

func decodeBlocks(raw json.RawMessage) ([]anthropic.ContentBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("content is empty")
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		return []anthropic.ContentBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []anthropic.ContentBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

func geminiRole(role string) string {
	if role == "assistant" {
		return genai.RoleModel
	}
	return genai.RoleUser
}

func toFloat32(v *float64) *float32 {
	if v == nil {
		return nil
	}
	f := float32(*v)
	return &f
}
