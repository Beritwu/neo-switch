package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// upstreamTimeout bounds how long one request waits for its answer. It matches Claude Code's default API timeout (10 minutes): long agent turns that write large files legitimately run for several minutes. The Antigravity backend keeps writing an answer past it for a while, so Claude Code's retry of the request continues that answer instead of starting over (provider.acpTurn).
const upstreamTimeout = 10 * time.Minute

var (
	// streamKeepaliveDelay is how long streamMessage waits before opening the SSE stream with a ping when no chunk has arrived yet.
	// It stays past agy's ~2m20s internal 429 retry so upfront errors keep real HTTP status codes (and x-should-retry: false),
	// while still arriving well before Claude Code/Bun's 5-minute (300s) connection idle timeout and 180s first-byte windows.
	streamKeepaliveDelay = 155 * time.Second
	// streamPingInterval is the cadence of SSE keepalive pings while waiting for the next chunk on an open stream.
	// At 15s it clears Claude Code's 20s stalled indicator while staying under its 30-ping watchdog cap across the 10-minute upstreamTimeout.
	streamPingInterval = 15 * time.Second
	// slowCancelLogThreshold bounds when a client-cancelled request is logged so quick user interrupts stay quiet while long timeouts surface in daemon.log.
	slowCancelLogThreshold = 30 * time.Second
	serverLogger           = slog.New(slog.NewTextHandler(os.Stderr, nil))
)

type Backend interface {
	Generate(context.Context, translate.Request) (*genai.GenerateContentResponse, error)
	Stream(context.Context, translate.Request) iter.Seq2[*genai.GenerateContentResponse, error]
	CountTokens(context.Context, translate.Request) (int, error)
}

// WebSearcher is a backend that can run a web search itself, which answers Claude Code's WebSearch tool. onQuery is called with each query as the search runs it, on the caller's goroutine.
type WebSearcher interface {
	SearchWeb(ctx context.Context, req translate.Request, onQuery func(string)) (translate.SearchResult, error)
}

// ShowThinkingMode controls whether NeoSwitch forwards upstream thought summaries as Anthropic thinking blocks.
type ShowThinkingMode int

const (
	// ThinkingOff suppresses thinking blocks (default, matching upstream NeoSwitch).
	ThinkingOff ShowThinkingMode = iota
	// ThinkingOn forwards thinking blocks unless the request explicitly sets thinking.type="disabled".
	ThinkingOn
	// ThinkingAlways forwards thinking blocks even when the request sets thinking.type="disabled".
	ThinkingAlways
)

func (m ShowThinkingMode) String() string {
	switch m {
	case ThinkingOn:
		return "on"
	case ThinkingAlways:
		return "always"
	default:
		return "off"
	}
}

// ParseShowThinking parses NEOSWITCH_SHOW_THINKING. Unrecognized or empty values default to ThinkingOff.
func ParseShowThinking(raw string) ShowThinkingMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on", "auto":
		return ThinkingOn
	case "always":
		return ThinkingAlways
	default:
		return ThinkingOff
	}
}

// ShowThinkingFromEnv returns the configured thinking display mode from NEOSWITCH_SHOW_THINKING.
func ShowThinkingFromEnv() ShowThinkingMode {
	return ParseShowThinking(os.Getenv("NEOSWITCH_SHOW_THINKING"))
}

// IncludeFor reports whether thinking blocks should be forwarded for req.
func (m ShowThinkingMode) IncludeFor(req anthropic.MessagesRequest) bool {
	switch m {
	case ThinkingAlways:
		return true
	case ThinkingOn:
		return req.Thinking == nil || !strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "disabled")
	default:
		return false
	}
}

type Config struct {
	Backend      Backend
	Model        string
	Token        string
	ShowThinking ShowThinkingMode
	// TraceDir persists sanitized turn records for the trace CLI. Empty
	// disables on-disk records unless NEOSWITCH_TRACE_DIR is set.
	TraceDir string
	// GlobalBudget caps bytes retained across concurrent turns. Nil uses the
	// NEOSWITCH_GLOBAL_BYTE_BUDGET environment setting.
	GlobalBudget *protocol.GlobalBudget
	// replay links retries/refetches of the same request to one logical turn.
	replay *turnReplayLedger
}

func NewHandler(config Config) http.Handler {
	if config.Model == "" {
		config.Model = "gemini-4-neon"
	}
	if config.replay == nil {
		config.replay = newTurnReplayLedger(protocol.TurnReplayGrace())
	}
	unstable := newUnstableDeliveryLedger(config.replay.grace)
	store := protocol.NewTraceStore(protocol.TraceDir(config.TraceDir, ""))
	if config.GlobalBudget == nil {
		config.GlobalBudget = protocol.NewGlobalBudget(protocol.GlobalByteBudgetFromEnv())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []map[string]any{{
			"id": config.Model, "type": "model", "display_name": config.Model, "owned_by": "google",
		}}})
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		decoded, ok := decodeRequest(w, r, config, store, true)
		if !ok {
			return
		}
		defer persistTrace(store, decoded.turn)
		defer releaseTurnBudget(decoded.budget)
		defer decoded.releaseReplay()
		request, translated := decoded.request, decoded.translated
		if request.MaxTokens <= 0 {
			writeProtocolFailure(w, decoded.turn, protocol.Errorf(protocol.ReasonInvalidRequest, protocol.StageRequest, false, http.StatusBadRequest, "invalid_request_error", "max_tokens must be greater than zero"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout)
		defer cancel()
		if translated.WebSearch != nil {
			searchWeb(ctx, w, config.Backend, translated, request, decoded.turn)
			return
		}
		var deliveredActions bool
		if decoded.guardUnstable {
			if !unstable.claim(decoded.unstableKey) {
				writeProtocolFailure(w, decoded.turn, protocol.Errorf(protocol.ReasonExecutionUnknown, protocol.StageDelivery, false, http.StatusConflict, "invalid_request_error",
					"execution status pending verification: this request has no stable session or task identifier and an earlier identical request is still in flight or delivered tool actions whose execution is unverified; verify with the external executor before retrying"))
				return
			}
			defer func() { unstable.release(decoded.unstableKey, deliveredActions) }()
		}
		onToolDelivery := func() {
			if decoded.guardUnstable {
				deliveredActions = true
			}
		}
		if request.Stream {
			streamMessage(ctx, r.Context(), w, config.Backend, translated, request, decoded.turn, onToolDelivery)
			return
		}
		started := time.Now()
		result, err := config.Backend.Generate(ctx, translated)
		if err != nil {
			logSlowAbort(r.Context(), ctx, started, translated.Origin, false, 0)
			writeProtocolFailure(w, decoded.turn, err)
			return
		}
		response, err := translate.FromGeminiWithProtocolOptions(result, request.Model, translate.ResponseOptions{
			IncludeThoughts: translated.IncludeThoughts,
			Mode:            translated.Mode,
			ToolIDScope:     translated.ToolIDScope,
			ToolChoiceType:  translated.ToolChoiceType,
			ToolChoiceName:  translated.ToolChoiceName,
			Trace:           translated.Trace,
			ToolNames:       allowedToolNames(translated),
			ToolSchemas:     translate.ToolInputSchemas(translated.Config),
		})
		if err != nil {
			writeProtocolFailure(w, decoded.turn, err)
			return
		}
		if err := validateStrictEvidence(decoded.turn); err != nil {
			writeProtocolFailure(w, decoded.turn, err)
			return
		}
		recordDeliveredActions(decoded.turn, response.Content, "delivered")
		if hasToolUse(response.Content) {
			markExecutionUnknown(decoded.turn, "delivered")
			onToolDelivery()
		}
		if len(request.Safeguards) > 0 {
			response.SafeguardResults = evaluateSafeguardsWithTurn(r.Context(), config.Backend, request, toolUsesFromContent(response.Content), nil, decoded.turn)
		}
		response.NeoSwitch = JSONResponseMetadata(decoded.turn, request.Model)
		updateDiagnosticsHeader(w, decoded.turn)
		writeJSON(w, http.StatusOK, response)
	})
	mux.HandleFunc("POST /v1/messages/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		decoded, ok := decodeRequest(w, r, config, nil, false)
		if !ok {
			return
		}
		defer releaseTurnBudget(decoded.budget)
		ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout)
		defer cancel()
		count, err := config.Backend.CountTokens(ctx, decoded.translated)
		if err != nil {
			writeProtocolFailure(w, decoded.turn, err)
			return
		}
		writeJSON(w, http.StatusOK, anthropic.CountTokensResponse{InputTokens: count})
	})
	return requestLogger(mux)
}

type decodedRequest struct {
	request       anthropic.MessagesRequest
	translated    translate.Request
	turn          *protocol.Turn
	mode          protocol.Mode
	budget        *protocol.TurnBudget
	releaseFn     func()
	guardUnstable bool
	unstableKey   [32]byte
}

func (d decodedRequest) releaseReplay() {
	if d.releaseFn != nil {
		d.releaseFn()
	}
}

// releaseTurnBudget returns reserved bytes for turns that no provider took
// ownership of. ACP turns mark the budget managed and release it when their
// replay grace ends.
func releaseTurnBudget(budget *protocol.TurnBudget) {
	if budget == nil || budget.Managed() {
		return
	}
	budget.ReleaseAll("request_finished")
}

func hasToolUse(content []anthropic.ContentBlock) bool {
	for _, block := range content {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// decodeRequest authenticates, parses, selects the protocol mode and
// translates a Messages-shaped request, writing the Anthropic error response
// itself when any step fails.
func decodeRequest(w http.ResponseWriter, r *http.Request, config Config, store *protocol.TraceStore, generation bool) (decodedRequest, bool) {
	if config.Token != "" && !authorized(r, config.Token) {
		// Not 401: Claude Code would blame the user's Claude login. A session gets an outdated key when NeoSwitch's local state was recreated after the session applied it.
		writeProtocolFailure(w, nil, protocol.Errorf(protocol.ReasonInvalidRequest, protocol.StageRequest, false, http.StatusBadRequest, "invalid_request_error", "This session's NeoSwitch access key is out of date. Run /neoswitch:on to switch this session again, or run /neoswitch:off and start a new session to go back to Claude."))
		return decodedRequest{}, false
	}
	if config.Backend == nil {
		writeProtocolFailure(w, nil, protocol.Errorf(protocol.ReasonInvalidRequest, protocol.StageRequest, false, http.StatusBadRequest, "invalid_request_error", "NeoSwitch has no model to answer with. Run /neoswitch:login, or run /neoswitch:off to continue this session on Claude."))
		return decodedRequest{}, false
	}
	var request anthropic.MessagesRequest
	body := http.MaxBytesReader(w, r.Body, 32<<20)
	defer body.Close()
	if err := json.NewDecoder(body).Decode(&request); err != nil {
		writeProtocolFailure(w, nil, protocol.Errorf(protocol.ReasonInvalidRequest, protocol.StageRequest, false, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("invalid JSON: %v", err)))
		return decodedRequest{}, false
	}
	mode, modeErr := protocol.ResolveMode(r.Header.Get(protocol.ModeHeader))
	if !generation {
		mode = protocol.ModeCompat
		modeErr = nil
	}
	if modeErr != nil {
		writeProtocolFailure(w, nil, protocol.Errorf(protocol.ReasonInvalidMode, protocol.StageConfig, false, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("invalid protocol mode %q; use compat or strict", r.Header.Get(protocol.ModeHeader))))
		return decodedRequest{}, false
	}
	class := r.Header.Get("X-Claude-Code-Request-Class")
	origin := translate.Origin{
		Session:       r.Header.Get("X-Claude-Code-Session-Id"),
		Class:         class,
		Kind:          r.Header.Get("X-Claude-1p-Request-Class"),
		Agent:         r.Header.Get("X-Claude-Code-Agent-Id"),
		AutoModeCheck: isAutoModeCheckRequest(class, request),
	}
	purpose := requestPurpose(origin.Class, origin.Kind, origin.AutoModeCheck)
	translated := translate.Request{}
	turn := protocol.NewTurn(mode, protocol.PolicyRev, request.Model, requestedEffortLabel(request), purpose)
	turn.SetStream(request.Stream)
	turn.SetSessionRef(origin.Session)
	var turnBudget *protocol.TurnBudget
	if generation {
		global := config.GlobalBudget
		if global == nil {
			global = protocol.NewGlobalBudget(protocol.GlobalByteBudgetFromEnv())
		}
		turnBudget = global.NewTurn(protocol.TurnByteBudgetFromEnv())
		turn.SetBudget(turnBudget)
		turnBudget.SetOnClose(func() {
			// Provider-managed budgets (for example ACP replay grace) are
			// released after the HTTP response; persist the final accounting
			// asynchronously so shared notification goroutines never block on
			// disk I/O. Unmanaged budgets are persisted synchronously by the
			// deferred persistTrace after releaseTurnBudget.
			if turnBudget.Managed() {
				go persistTrace(store, turn)
			}
		})
	}
	setTraceHeaders(w, turn, mode)
	w.Header().Set(protocol.RequestHeader, turn.RequestID())
	approvals := protocol.ResolveApprovals(strings.Join(r.Header.Values(protocol.ApprovalsHeader), ","))
	taskID := strings.TrimSpace(r.Header.Get(protocol.TaskHeader))
	requiredHeader := r.Header.Values(protocol.RequiredHeader)
	translated, err := translate.ToGeminiWithOptions(request, translate.Options{
		MidConversationToolChanges: hasBetaPrefix(r.Header.Values("anthropic-beta"), "mid-conversation-tool-changes"),
		Mode:                       mode,
		PolicyRev:                  protocol.PolicyRev,
		TaskID:                     taskID,
		RequestedModel:             request.Model,
		Approvals:                  approvals,
		Trace:                      turn,
	})
	if err != nil {
		writeProtocolFailure(w, turn, err)
		releaseTurnBudget(turnBudget)
		persistTrace(store, turn)
		return decodedRequest{}, false
	}
	translated.Budget = turnBudget
	translated.IncludeThoughts = config.ShowThinking.IncludeFor(request)
	translated.Origin = origin
	translated.TaskID = taskID
	translated.Mode = mode
	translated.PolicyRev = protocol.PolicyRev
	translated.Trace = turn
	translated.Approvals = approvals
	if generation {
		present := presentConstraints(request, translated)
		translated.RequiredConstraints = requiredConstraints(requiredHeader)
		if err := checkRequestConstraints(turn, mode, capabilityTable(config.Backend), translated.RequiredConstraints, present); err != nil {
			writeProtocolFailure(w, turn, err)
			releaseTurnBudget(turnBudget)
			persistTrace(store, turn)
			return decodedRequest{}, false
		}
	}
	translated.ToolIDScope = toolIDScope(taskID, mode, protocol.PolicyRev, translated, origin, turn.ID())
	releaseReplay := func() {}
	shareable := origin.Session != "" || (mode == protocol.ModeStrict && taskID != "")
	if generation && config.replay != nil && shareable && config.replay.grace > 0 {
		key := translate.ReplayKey(translated)
		sharedTurn, requestID, release := config.replay.acquire(key, turn, request.Model, request.Stream, purpose, turn.Diagnostics())
		if sharedTurn != turn {
			turn = sharedTurn
			translated.Trace = turn
			translated.ToolIDScope = toolIDScope(taskID, mode, protocol.PolicyRev, translated, origin, turn.ID())
		}
		releaseReplay = release
		w.Header().Set(protocol.TraceHeader, turn.ID())
		w.Header().Set(protocol.RequestHeader, requestID)
		w.Header().Set(protocol.ModeHeader, string(mode))
		w.Header().Set("X-NeoSwitch-Policy-Rev", turn.Policy())
	}
	guardUnstable := generation && origin.Session == "" && taskID == ""
	var unstableKey [32]byte
	if guardUnstable {
		unstableKey = translate.ReplayKey(translated)
	}
	return decodedRequest{request: request, translated: translated, turn: turn, mode: mode, budget: turnBudget, releaseFn: releaseReplay, guardUnstable: guardUnstable, unstableKey: unstableKey}, true
}

func toolIDScope(taskID string, mode protocol.Mode, policyRev string, req translate.Request, origin translate.Origin, turnID string) string {
	h := sha256.New()
	if turnID != "" {
		h.Write([]byte("turn:" + turnID + "|"))
	}
	if taskID != "" {
		h.Write([]byte("task:" + taskID + "|"))
	}
	key := translate.ReplayKey(req)
	h.Write(key[:])
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func allowedToolNames(req translate.Request) map[string]struct{} {
	names := map[string]struct{}{}
	if req.Config == nil || len(req.Config.Tools) == 0 {
		return names
	}
	var allowed []string
	if tc := req.Config.ToolConfig; tc != nil && tc.FunctionCallingConfig != nil {
		if tc.FunctionCallingConfig.Mode == genai.FunctionCallingConfigModeNone {
			return names
		}
		allowed = tc.FunctionCallingConfig.AllowedFunctionNames
	}
	for _, tool := range req.Config.Tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl == nil || decl.Name == "" {
				continue
			}
			if len(allowed) == 0 || containsString(allowed, decl.Name) {
				names[decl.Name] = struct{}{}
			}
		}
	}
	return names
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func recordDeliveredActions(turn *protocol.Turn, content []anthropic.ContentBlock, delivery string) {
	if turn == nil {
		return
	}
	var links []protocol.ToolLinkRecord
	for _, block := range content {
		if block.Type == "tool_use" {
			turn.AddAction(protocol.ActionRecord{Origin: "upstream", Delivery: delivery, Result: "unknown"})
			if delivery == "delivered" {
				links = append(links, translate.ProtocolToolLink(block.ID, block.Name))
			}
		}
	}
	if len(links) > 0 {
		turn.AddToolLinks(links...)
	}
}

// decode retains the original helper shape for in-package callers/tests.
func decode(w http.ResponseWriter, r *http.Request, config Config) (anthropic.MessagesRequest, translate.Request, bool) {
	d, ok := decodeRequest(w, r, config, nil, true)
	if !ok {
		return anthropic.MessagesRequest{}, translate.Request{}, false
	}
	return d.request, d.translated, true
}

// isAutoModeCheckRequest reports whether a decoded Messages request matches Claude Code's client-side Auto Mode safety check (CLAUDE_CODE_AUTO_MODE_SERVER=0): an auxiliary request without tools that wraps the conversation in standalone "<transcript>\n" and "</transcript>\n" text blocks.
func isAutoModeCheckRequest(class string, req anthropic.MessagesRequest) bool {
	if class != "auxiliary" || len(req.Tools) > 0 {
		return false
	}
	opened := false
	for _, message := range req.Messages {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type != "text" {
				continue
			}
			switch {
			case block.Text == "<transcript>\n":
				opened = true
			case opened && block.Text == "</transcript>\n":
				return true
			}
		}
	}
	return false
}

// hasBetaPrefix reports whether any comma-separated token in the anthropic-beta headers starts with prefix.
func hasBetaPrefix(headers []string, prefix string) bool {
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			if strings.HasPrefix(strings.TrimSpace(part), prefix) {
				return true
			}
		}
	}
	return false
}

// authorized accepts the token the way Anthropic clients send it: ANTHROPIC_AUTH_TOKEN becomes a Bearer token, ANTHROPIC_API_KEY becomes x-api-key.
func authorized(r *http.Request, token string) bool {
	candidates := []string{r.Header.Get("X-NeoSwitch-Token"), r.Header.Get("X-Api-Key")}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		candidates = append(candidates, strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")))
	}
	for _, candidate := range candidates {
		if candidate != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(token)) == 1 {
			return true
		}
	}
	return false
}

// upstreamStatus maps an upstream failure onto the status and error type Claude Code reacts to: 429 and 529 trigger its backoff, 400 is shown as it is and not retried, and "prompt is too long" triggers its context-compaction hint.
//
// NeoSwitch never answers 401 or 403 for a failure of its own or of the Gemini side: Claude Code reads both as a problem with the user's Claude login and tells them to run /login, which would send them to fix a login that works.
func upstreamStatus(err error) (int, string, string) {
	var unavailable *translate.UnavailableError
	if errors.As(err, &unavailable) {
		return http.StatusBadRequest, "invalid_request_error", unavailable.Message
	}
	var unsupported *translate.UnsupportedError
	if errors.As(err, &unsupported) {
		return http.StatusBadRequest, "invalid_request_error", unsupported.Message
	}
	var retryable *translate.RetryableError
	if errors.As(err, &retryable) {
		return 529, "overloaded_error", retryable.Message
	}
	var rateLimited *translate.RateLimitError
	if errors.As(err, &rateLimited) {
		return http.StatusTooManyRequests, "rate_limit_error", rateLimited.Message
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		message := "upstream returned HTTP " + fmt.Sprint(apiErr.Code) + ": " + apiErr.Message
		switch {
		case apiErr.Code == http.StatusBadRequest:
			lower := strings.ToLower(apiErr.Message)
			if strings.Contains(lower, "input token count") && strings.Contains(lower, "exceeds") {
				message = "prompt is too long: " + apiErr.Message
			}
			if invalidGeminiKey(apiErr) {
				message = "Google rejected the Gemini API key. Check that the key is correct and still active, then start a new Claude Code session."
			}
			return http.StatusBadRequest, "invalid_request_error", message
		case apiErr.Code == http.StatusUnauthorized || apiErr.Code == http.StatusForbidden:
			return http.StatusBadRequest, "invalid_request_error", "The model's provider refused the credentials NeoSwitch uses for it (" + message + "). Check that API key or account, then start a new Claude Code session, or run /neoswitch:off to continue this session on Claude."
		case apiErr.Code == http.StatusNotFound:
			return http.StatusNotFound, "not_found_error", message
		case apiErr.Code == http.StatusRequestEntityTooLarge:
			return http.StatusRequestEntityTooLarge, "request_too_large", message
		case apiErr.Code == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "rate_limit_error", message
		case apiErr.Code == http.StatusServiceUnavailable:
			return 529, "overloaded_error", message
		case apiErr.Code >= 500:
			return apiErr.Code, "api_error", message
		default:
			return http.StatusBadGateway, "api_error", message
		}
	}
	var translationErr *translate.UpstreamError
	if errors.As(err, &translationErr) {
		return http.StatusBadGateway, "api_error", translationErr.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "api_error", fmt.Sprintf("The model did not answer within %d minutes. With Antigravity, a retry of the same request continues the answer still being written. If this keeps happening, ask for the work in smaller steps, or run /neoswitch:off to continue this session on Claude.", int(upstreamTimeout.Minutes()))
	}
	return http.StatusBadGateway, "api_error", "NeoSwitch could not get an answer from the model: " + err.Error()
}

// invalidGeminiKey reports whether Gemini refused the request because of its API key. Gemini answers an invalid key with HTTP 400 and the API_KEY_INVALID reason.
func invalidGeminiKey(e genai.APIError) bool {
	for _, detail := range e.Details {
		if detail["reason"] == "API_KEY_INVALID" {
			return true
		}
	}
	return strings.Contains(strings.ToLower(e.Message), "api key not valid")
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	writeProtocolFailure(w, nil, err)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeAPIError(w http.ResponseWriter, status int, typ, message string) {
	reason := protocol.ReasonInvalidRequest
	stage := protocol.StageRequest
	retryable := status == http.StatusTooManyRequests || status == 529 || status >= 500
	if typ == "api_error" || typ == "overloaded_error" {
		reason = protocol.ReasonUpstreamError
		stage = protocol.StageUpstream
	}
	if typ == "rate_limit_error" {
		reason = protocol.ReasonRateLimited
	}
	writeAPIErrorDetails(w, status, typ, message, reason, stage, retryable)
}

func writeAPIErrorDetails(w http.ResponseWriter, status int, typ, message, reason, stage string, retryable bool) {
	if reason != "" {
		w.Header().Set(protocol.ReasonHeader, reason)
	}
	if stage != "" {
		w.Header().Set(protocol.StageHeader, stage)
	}
	w.Header().Set(protocol.RetryableHeader, fmt.Sprintf("%t", retryable))
	writeJSON(w, status, anthropic.ErrorResponse{Type: "error", Error: anthropic.Error{
		Type: typ, Message: message, ReasonCode: reason, Stage: stage, Retryable: boolPtr(retryable),
	}})
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately no prompt, response, header, or query logging.
		next.ServeHTTP(w, r)
	})
}

// ---- streaming ----

type streamItem struct {
	resp *genai.GenerateContentResponse
	err  error
	ok   bool
}

func logSlowAbort(reqCtx, ctx context.Context, started time.Time, origin translate.Origin, streamOpened bool, chunks int) {
	elapsed := time.Since(started)
	switch {
	case reqCtx != nil && errors.Is(reqCtx.Err(), context.Canceled) && elapsed >= slowCancelLogThreshold:
		serverLogger.Warn("client cancelled request", "elapsed", elapsed.Round(time.Millisecond), "stream_opened", streamOpened, "chunks", chunks, "class", origin.Class, "kind", origin.Kind, "has_agent", origin.Agent != "")
	case ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		serverLogger.Warn("request timed out waiting for upstream", "elapsed", elapsed.Round(time.Millisecond), "stream_opened", streamOpened, "chunks", chunks, "class", origin.Class, "kind", origin.Kind, "has_agent", origin.Agent != "")
	}
}

// streamMessage relays Gemini's server-sent stream as Anthropic SSE. Nothing is written until the first Gemini chunk arrives or streamKeepaliveDelay elapses, so fast failures (and agy's ~2m20s 429 retry) keep a real HTTP status Claude Code can react to; once the SSE stream is open, periodic ping events keep the connection alive across long thinking or buffered tool-call turns, and failures are reported with an SSE error event, as Anthropic does.
func streamMessage(ctx, reqCtx context.Context, w http.ResponseWriter, backend Backend, req translate.Request, request anthropic.MessagesRequest, turn *protocol.Turn, onToolDelivery func()) {
	started := time.Now()
	streamCtx, streamCancel := context.WithCancel(ctx)
	reqCh := make(chan struct{})
	resCh := make(chan streamItem)
	go func() {
		next, stop := iter.Pull2(backend.Stream(streamCtx, req))
		defer stop()
		for range reqCh {
			resp, err, ok := next()
			select {
			case resCh <- streamItem{resp: resp, err: err, ok: ok}:
			case <-streamCtx.Done():
				return
			}
			if !ok || err != nil {
				return
			}
		}
	}()
	// LIFO: streamCancel unblocks next()/resCh before close(reqCh) exits the pull loop.
	defer close(reqCh)
	defer streamCancel()

	s := &sseWriter{w: w, model: request.Model, reqCtx: reqCtx, backend: backend, request: request, includeThoughts: req.IncludeThoughts, turn: turn, strict: req.Mode == protocol.ModeStrict, mode: req.Mode, toolScope: req.ToolIDScope, toolNames: allowedToolNames(req), toolSchemas: translate.ToolInputSchemas(req.Config), onToolDelivery: onToolDelivery}
	s.flusher, _ = w.(http.Flusher)
	if turn != nil && req.Mode == protocol.ModeStrict {
		setTraceHeaders(w, turn, req.Mode)
	}
	updateDiagnosticsHeader(w, turn)

	var (
		delayTimer *time.Timer
		delayCh    <-chan time.Time
		pingTicker *time.Ticker
		pingCh     <-chan time.Time
	)
	defer func() {
		if delayTimer != nil {
			delayTimer.Stop()
		}
		if pingTicker != nil {
			pingTicker.Stop()
		}
	}()
	startPings := func() {
		if pingTicker != nil || streamPingInterval <= 0 {
			return
		}
		pingTicker = time.NewTicker(streamPingInterval)
		pingCh = pingTicker.C
	}
	if streamKeepaliveDelay > 0 {
		delayTimer = time.NewTimer(streamKeepaliveDelay)
		delayCh = delayTimer.C
	}

	pull := func() (streamItem, bool) {
		select {
		case reqCh <- struct{}{}:
		case <-ctx.Done():
			return streamItem{err: ctx.Err()}, true
		}
		for {
			select {
			case item := <-resCh:
				if pingTicker != nil && streamPingInterval > 0 {
					pingTicker.Reset(streamPingInterval)
				}
				return item, true
			case <-delayCh:
				delayCh = nil
				if !s.opened {
					s.open()
					s.event("ping", map[string]any{"type": "ping"})
					startPings()
					if s.broken {
						return streamItem{}, false
					}
				}
			case <-pingCh:
				s.event("ping", map[string]any{"type": "ping"})
				if s.broken {
					return streamItem{}, false
				}
			case <-ctx.Done():
				return streamItem{err: ctx.Err()}, true
			}
		}
	}

	first, active := pull()
	if delayTimer != nil {
		delayTimer.Stop()
		delayCh = nil
	}
	if !active {
		logSlowAbort(reqCtx, ctx, started, req.Origin, s.opened, s.chunks)
		return
	}
	if first.err != nil {
		logSlowAbort(reqCtx, ctx, started, req.Origin, s.opened, s.chunks)
		if s.opened {
			s.fail(first.err)
		} else {
			writeProtocolFailure(w, turn, first.err)
		}
		return
	}
	if !first.ok {
		err := &translate.UpstreamError{Reason: "upstream returned an empty stream"}
		if s.opened {
			s.fail(err)
		} else {
			writeProtocolFailure(w, turn, err)
		}
		return
	}
	s.start(first.resp)
	startPings()
	if s.broken || !s.chunk(first.resp) {
		if s.broken || reqCtx.Err() != nil {
			markStreamDisconnected(turn, s)
		}
		return
	}
	s.chunks++
	for {
		item, active := pull()
		if !active {
			markStreamDisconnected(turn, s)
			logSlowAbort(reqCtx, ctx, started, req.Origin, s.opened, s.chunks)
			return
		}
		if item.err != nil {
			logSlowAbort(reqCtx, ctx, started, req.Origin, s.opened, s.chunks)
			s.fail(item.err)
			return
		}
		if !item.ok {
			break
		}
		if !s.chunk(item.resp) || s.broken {
			if s.broken || reqCtx.Err() != nil {
				markStreamDisconnected(turn, s)
			}
			return
		}
		s.chunks++
	}
	if pingTicker != nil {
		pingTicker.Stop()
		pingCh = nil
	}
	s.finish()
}

type sseWriter struct {
	w               http.ResponseWriter
	flusher         http.Flusher
	model           string
	reqCtx          context.Context
	backend         Backend
	request         anthropic.MessagesRequest
	toolUses        []safeguardTool
	includeThoughts bool
	opened          bool
	broken          bool
	failed          bool
	chunks          int
	index           int
	thinkingOpen    bool
	textOpen        bool
	hasToolUse      bool
	sawCandidate    bool
	hasAnswer       bool
	refused         bool
	finishReason    genai.FinishReason
	usage           anthropic.Usage
	turn            *protocol.Turn
	strict          bool
	mode            protocol.Mode
	toolPending     bool
	pending         []anthropic.ContentBlock
	toolBlocks      []anthropic.ContentBlock
	toolNames       map[string]struct{}
	toolSchemas     map[string]any
	toolScope       string
	onToolDelivery  func()
}

func (s *sseWriter) open() {
	if s.opened {
		return
	}
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	if s.turn != nil {
		h.Set(protocol.TraceHeader, s.turn.ID())
		h.Set(protocol.ModeHeader, string(s.turn.Mode()))
		h.Set("X-NeoSwitch-Policy-Rev", s.turn.Policy())
		updateDiagnosticsHeader(s.w, s.turn)
	}
	s.w.WriteHeader(http.StatusOK)
	s.opened = true
}

func (s *sseWriter) start(first *genai.GenerateContentResponse) {
	s.open()
	s.usage = translate.Usage(first.UsageMetadata)
	message := map[string]any{
		"id": translate.NewMessageID(), "type": "message", "role": "assistant", "model": s.model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": anthropic.Usage{InputTokens: s.usage.InputTokens, CacheReadInputTokens: s.usage.CacheReadInputTokens},
	}
	if s.turn != nil {
		message["neoswitch"] = traceInfo(s.turn, s.model)
	}
	s.event("message_start", map[string]any{"type": "message_start", "message": message})
	s.event("ping", map[string]any{"type": "ping"})
}

// chunk emits the events for one Gemini chunk and reports whether streaming should continue.
func (s *sseWriter) chunk(resp *genai.GenerateContentResponse) bool {
	if resp.UsageMetadata != nil {
		s.usage = translate.Usage(resp.UsageMetadata)
	}
	if len(resp.Candidates) == 0 {
		if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
			s.refused = true
		}
		return true
	}
	s.sawCandidate = true
	candidate := resp.Candidates[0]
	if candidate.Content != nil {
		blocks, err := translate.BlocksWithProtocolOptions(candidate.Content.Parts, translate.ResponseOptions{
			IncludeThoughts: s.includeThoughts,
			Mode:            s.mode,
			ToolIDScope:     s.toolIDScope(),
		})
		if err != nil {
			s.fail(err)
			return false
		}
		for _, block := range blocks {
			if (block.Type == "text" && strings.TrimSpace(block.Text) != "") || block.Type == "tool_use" {
				s.hasAnswer = true
			}
			if s.strict {
				if block.Type == "tool_use" {
					s.toolPending = true
					s.toolBlocks = append(s.toolBlocks, block)
				}
				if s.toolPending {
					s.pending = append(s.pending, block)
					continue
				}
			} else if block.Type == "tool_use" {
				s.toolBlocks = append(s.toolBlocks, block)
			}
			if !s.emitBlock(block) {
				return false
			}
		}
	}
	if candidate.FinishReason != "" {
		s.finishReason = candidate.FinishReason
	}
	return true
}

func (s *sseWriter) toolIDScope() string {
	return s.toolScope
}

func (s *sseWriter) emitBlock(block anthropic.ContentBlock) bool {
	switch block.Type {
	case "thinking":
		if !s.thinkingOpen {
			s.closeText()
			s.event("content_block_start", map[string]any{"type": "content_block_start", "index": s.index, "content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
			s.thinkingOpen = true
		}
		s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": map[string]any{"type": "thinking_delta", "thinking": block.Thinking}})
	case "text":
		if !s.textOpen {
			s.closeThinking()
			s.event("content_block_start", map[string]any{"type": "content_block_start", "index": s.index, "content_block": map[string]any{"type": "text", "text": ""}})
			s.textOpen = true
		}
		s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": map[string]any{"type": "text_delta", "text": block.Text}})
	case "tool_use":
		// Gemini delivers each functionCall whole in one chunk (argument
		// streaming is opt-in and not requested), so a tool call is emitted as
		// one complete block and Claude Code never sees partial arguments.
		s.closeThinking()
		s.closeText()
		s.hasToolUse = true
		s.toolUses = append(s.toolUses, safeguardTool{ID: block.ID, Name: block.Name, Input: block.Input})
		s.event("content_block_start", map[string]any{"type": "content_block_start", "index": s.index, "content_block": map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": map[string]any{}}})
		s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(block.Input)}})
		s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
		s.index++
		if !s.strict {
			recordDeliveredActions(s.turn, []anthropic.ContentBlock{block}, "delivered")
			if s.onToolDelivery != nil {
				s.onToolDelivery()
			}
		}
	}
	return !s.broken
}

func (s *sseWriter) closeThinking() {
	if !s.thinkingOpen {
		return
	}
	s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
	s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
	s.thinkingOpen = false
	s.index++
}

func (s *sseWriter) closeText() {
	if !s.textOpen {
		return
	}
	s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
	s.textOpen = false
	s.index++
}

func (s *sseWriter) finish() {
	if s.failed {
		return
	}
	// Every successful stream needs an explicit upstream terminal state. A
	// stream that only carried usage or heartbeats, or stopped without a finish
	// reason after prose, must never be reported as a normal completion.
	if !s.refused && (s.finishReason == "" || s.finishReason == genai.FinishReasonUnspecified) {
		message := "upstream stream ended after prose without an explicit terminal state; the answer is not reported as normally completed"
		if !s.sawCandidate {
			message = "upstream stream ended with only non-candidate chunks (such as usage); the answer is not reported as normally completed"
		}
		s.fail(protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error", message))
		return
	}
	stopReason := "refusal"
	if !s.refused {
		var stopErr error
		stopReason, stopErr = translate.StopReason(s.finishReason, s.hasToolUse || len(s.toolBlocks) > 0)
		if stopErr != nil {
			s.fail(stopErr)
			return
		}
	}
	// A normal answer with neither text nor tool calls (including a thinking-only
	// turn) is not a completed answer. Refusals remain refusal terminals.
	if !s.refused && stopReason != "refusal" && !s.hasAnswer && !s.hasToolUse && len(s.toolBlocks) == 0 {
		s.fail(protocol.Errorf(protocol.ReasonEmptyAnswer, protocol.StageTermination, false, 502, "api_error",
			"upstream returned an empty answer (no text and no tool call); it is not reported as normally completed"))
		return
	}
	if s.strict {
		if err := validateStrictEvidence(s.turn); err != nil {
			s.fail(err)
			return
		}
		if err := translate.ValidateStrictToolTerminal(s.toolBlocks, stopReason); err != nil {
			s.fail(err)
			return
		}
		if err := translate.ValidateToolChoiceResult(s.toolBlocks, stopReason, translate.ResponseOptions{
			Mode:           s.mode,
			ToolChoiceType: requestToolChoiceType(s.request),
			ToolChoiceName: requestToolChoiceName(s.request),
			ToolNames:      s.toolNames,
			ToolSchemas:    s.toolSchemas,
		}); err != nil {
			s.fail(err)
			return
		}
		emittedTools := 0
		for _, block := range s.pending {
			if !s.emitBlock(block) {
				// The write failed mid-batch: the block being written may have
				// reached the client, so record it as delivered/unknown, and
				// withhold the rest rather than claiming they were sent.
				if block.Type == "tool_use" {
					recordDeliveredActions(s.turn, []anthropic.ContentBlock{block}, "delivered")
					if s.onToolDelivery != nil {
						s.onToolDelivery()
					}
					emittedTools++
				}
				if emittedTools < len(s.toolBlocks) {
					recordDeliveredActions(s.turn, s.toolBlocks[emittedTools:], "withheld")
				}
				if emittedTools > 0 {
					markExecutionUnknown(s.turn, "delivered")
				}
				s.pending = nil
				return
			}
			if block.Type == "tool_use" {
				recordDeliveredActions(s.turn, []anthropic.ContentBlock{block}, "delivered")
				if s.onToolDelivery != nil {
					s.onToolDelivery()
				}
				emittedTools++
			}
		}
		s.pending = nil
		if len(s.toolBlocks) > 0 {
			markExecutionUnknownAfterStream(s.turn, s)
		}
	} else if len(s.toolBlocks) > 0 {
		markExecutionUnknownAfterStream(s.turn, s)
	}
	s.closeThinking()
	s.closeText()
	if s.failed || s.broken {
		return
	}
	delta := map[string]any{"stop_reason": stopReason, "stop_sequence": nil}
	if s.turn != nil {
		if diags := encodeDiagnosticsField(s.turn); diags != nil {
			delta["neoswitch_diagnostics"] = diags
		}
		if meta := JSONResponseMetadata(s.turn, s.model); meta != nil {
			delta["neoswitch"] = meta
		}
		if s.strict {
			delta["neoswitch_turn_id"] = s.turn.ID()
		}
	}
	if len(s.request.Safeguards) > 0 {
		judgeCtx := s.reqCtx
		if judgeCtx == nil {
			judgeCtx = context.Background()
		}
		var onTick func()
		if len(s.toolUses) > 0 {
			onTick = func() { s.event("ping", map[string]any{"type": "ping"}) }
		}
		delta["safeguard_results"] = evaluateSafeguardsWithTurn(judgeCtx, s.backend, s.request, s.toolUses, onTick, s.turn)
	}
	s.event("message_delta", map[string]any{"type": "message_delta", "delta": delta, "usage": s.usage})
	s.event("message_stop", map[string]any{"type": "message_stop"})
}

func requestToolChoiceType(req anthropic.MessagesRequest) string {
	if req.ToolChoice == nil {
		return ""
	}
	return req.ToolChoice.Type
}

func requestToolChoiceName(req anthropic.MessagesRequest) string {
	if req.ToolChoice == nil {
		return ""
	}
	return req.ToolChoice.Name
}

func markStreamDisconnected(turn *protocol.Turn, s *sseWriter) {
	if turn == nil || s == nil {
		return
	}
	if s.strict {
		// Strict mode buffers tool blocks until terminal validation. If the
		// connection ends before they were written, they are withheld, not
		// delivered and not execution-unknown. Blocks written during finish
		// record their own actions before a broken connection is observed.
		if len(s.toolBlocks) > 0 && !s.hasToolUse {
			recordDeliveredActions(turn, s.toolBlocks, "withheld")
			turn.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonUpstreamCancelled, Stage: protocol.StageDelivery,
				Message:  "client connection ended before strict-mode tool blocks were written; the whole batch was withheld",
				Severity: "warning",
			})
			return
		}
		if len(s.toolBlocks) > 0 || len(s.turnActions()) > 0 {
			markExecutionUnknown(turn, "delivered")
		}
		return
	}
	if len(s.toolBlocks) > 0 || s.hasToolUse {
		// Actions already written (or buffered) before the client left: their
		// external execution state is unknown, never automatic success.
		markExecutionUnknown(turn, "delivered")
		return
	}
	if len(s.turnActions()) > 0 {
		markExecutionUnknown(turn, "delivered")
	}
}

func markExecutionUnknownAfterStream(turn *protocol.Turn, s *sseWriter) {
	if turn == nil || s == nil {
		return
	}
	if len(s.toolBlocks) > 0 || len(s.turnActions()) > 0 {
		markExecutionUnknown(turn, "delivered")
	}
}

func (s *sseWriter) turnActions() []protocol.ActionRecord {
	if s.turn == nil {
		return nil
	}
	return s.turn.Snapshot().Actions
}

func (s *sseWriter) fail(err error) {
	if s.failed {
		return
	}
	s.failed = true
	_, typ, message, reason, stage, retryable := protocolErrorDetails(err)
	if s.turn != nil {
		s.turn.AddDiagnostic(protocol.Diagnostic{Code: reason, Stage: stage, Message: message, Severity: "error", ReasonCode: reason, Retryable: boolPtr(retryable)})
	}
	// Strict mode holds tool blocks until terminal validation; a failure
	// withholds the whole batch rather than delivering a partial batch. In
	// compat mode blocks already written remain delivered and their execution
	// result is unknown.
	if s.strict && len(s.toolBlocks) > 0 {
		recordDeliveredActions(s.turn, s.toolBlocks, "withheld")
		s.pending = nil
	} else if !s.strict && len(s.toolBlocks) > 0 {
		markExecutionUnknown(s.turn, "delivered")
	}
	s.event("error", anthropic.ErrorResponse{Type: "error", Error: anthropic.Error{
		Type: typ, Message: message, ReasonCode: reason, Stage: stage, Retryable: boolPtr(retryable),
	}})
}

func (s *sseWriter) event(name string, value any) {
	if s.broken {
		return
	}
	data, _ := json.Marshal(value)
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		s.broken = true
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// ---- web search ----

// searchWeb answers a request for Anthropic's web search server tool with the backend's own search, in the blocks that tool returns: a server_tool_use per query, a web_search_tool_result with the pages found, and the summary as text. Claude Code's WebSearch tool reads exactly these. A streamed answer starts with the first query, so Claude Code shows the search as it runs; a failure before that keeps its HTTP status.
func searchWeb(ctx context.Context, w http.ResponseWriter, backend Backend, req translate.Request, request anthropic.MessagesRequest, turn *protocol.Turn) {
	searcher, ok := backend.(WebSearcher)
	if !ok {
		writeProtocolFailure(w, turn, translate.WebSearchUnsupported())
		return
	}
	var ids []string
	var stream *sseWriter
	begin := func() {
		if stream == nil {
			stream = &sseWriter{w: w, model: request.Model, turn: turn, strict: req.Mode == protocol.ModeStrict, mode: req.Mode, toolScope: req.ToolIDScope}
			stream.flusher, _ = w.(http.Flusher)
			stream.start(&genai.GenerateContentResponse{})
		}
	}
	onQuery := func(query string) {
		ids = append(ids, "srvtoolu_ns_"+rand.Text())
		if !request.Stream {
			return
		}
		begin()
		stream.serverToolUse(ids[len(ids)-1], query)
	}
	result, err := searcher.SearchWeb(ctx, req, onQuery)
	if err != nil {
		if stream != nil {
			stream.fail(err)
			return
		}
		writeProtocolFailure(w, turn, err)
		return
	}
	if err := validateStrictEvidence(turn); err != nil {
		if stream != nil {
			stream.fail(err)
			return
		}
		writeProtocolFailure(w, turn, err)
		return
	}
	for len(ids) < len(result.Queries) {
		ids = append(ids, "srvtoolu_ns_"+rand.Text())
	}
	toolUseID := "srvtoolu_ns_" + rand.Text()
	if len(ids) > 0 {
		toolUseID = ids[len(ids)-1]
	}
	found := searchResultBlock(result, toolUseID)
	usage := translate.Usage(result.Usage)
	usage.ServerToolUse = &anthropic.ServerToolUsage{WebSearchRequests: len(result.Queries)}
	if !request.Stream {
		var content []anthropic.ContentBlock
		for i, query := range result.Queries {
			input, _ := json.Marshal(map[string]string{"query": query})
			content = append(content, anthropic.ContentBlock{Type: "server_tool_use", ID: ids[i], Name: "web_search", Input: input})
		}
		content = append(content, found)
		if result.Summary != "" {
			content = append(content, anthropic.ContentBlock{Type: "text", Text: result.Summary})
		}
		writeJSON(w, http.StatusOK, anthropic.Response{
			ID: translate.NewMessageID(), Type: "message", Role: "assistant", Model: request.Model,
			Content: content, StopReason: "end_turn", Usage: usage,
			SafeguardResults: emptySafeguardResults(request),
			NeoSwitch:        JSONResponseMetadata(turn, request.Model),
		})
		return
	}
	begin()
	// The result arrives whole in content_block_start, as Anthropic sends it.
	stream.event("content_block_start", map[string]any{"type": "content_block_start", "index": stream.index, "content_block": found})
	stream.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": stream.index})
	stream.index++
	if result.Summary != "" {
		stream.event("content_block_start", map[string]any{"type": "content_block_start", "index": stream.index, "content_block": map[string]any{"type": "text", "text": ""}})
		stream.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": stream.index, "delta": map[string]any{"type": "text_delta", "text": result.Summary}})
		stream.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": stream.index})
		stream.index++
	}
	delta := map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}
	if sg := emptySafeguardResults(request); len(sg) > 0 {
		delta["safeguard_results"] = sg
	}
	if diags := encodeDiagnosticsField(turn); diags != nil {
		delta["neoswitch_diagnostics"] = diags
	}
	if meta := JSONResponseMetadata(turn, request.Model); meta != nil {
		delta["neoswitch"] = meta
	}
	stream.event("message_delta", map[string]any{"type": "message_delta", "delta": delta, "usage": usage})
	stream.event("message_stop", map[string]any{"type": "message_stop"})
}

// serverToolUse emits a complete server_tool_use block the way Anthropic streams one: empty input at the start, then the input as one JSON delta.
func (s *sseWriter) serverToolUse(id, query string) {
	input, _ := json.Marshal(map[string]string{"query": query})
	s.event("content_block_start", map[string]any{"type": "content_block_start", "index": s.index, "content_block": map[string]any{"type": "server_tool_use", "id": id, "name": "web_search", "input": map[string]any{}}})
	s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
	s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
	s.index++
}

// searchResultBlock is the web_search_tool_result block for a search: the pages found, or the error Claude Code reports as "Web search error: <code>".
func searchResultBlock(result translate.SearchResult, toolUseID string) anthropic.ContentBlock {
	var content any
	if result.ErrorCode != "" {
		content = map[string]string{"type": "web_search_tool_result_error", "error_code": result.ErrorCode}
	} else {
		pages := make([]map[string]any, 0, len(result.Links))
		for _, link := range result.Links {
			pages = append(pages, map[string]any{"type": "web_search_result", "title": link.Title, "url": link.URL, "encrypted_content": "", "page_age": nil})
		}
		content = pages
	}
	encoded, _ := json.Marshal(content)
	return anthropic.ContentBlock{Type: "web_search_tool_result", ToolUseID: toolUseID, Content: encoded}
}
