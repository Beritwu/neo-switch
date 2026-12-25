package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// turnReplayLedger links same-key HTTP requests (retries/refetches of the same
// logical answer) to one protocol.Turn so diagnostics and upstream attempt
// evidence describe the logical turn rather than each download separately. An
// entry stays joinable while a request is active or within the replay grace
// window; different content or task IDs produce different keys.
type turnReplayLedger struct {
	mu      sync.Mutex
	grace   time.Duration
	now     func() time.Time
	entries map[[32]byte]*turnReplayEntry
}

type turnReplayEntry struct {
	turn    *protocol.Turn
	active  int
	expires time.Time
}

func newTurnReplayLedger(grace time.Duration) *turnReplayLedger {
	return &turnReplayLedger{grace: grace, now: time.Now, entries: map[[32]byte]*turnReplayEntry{}}
}

// acquire returns the shared turn for key when a live entry exists, attaching a
// new request record and copying any request-level diagnostics. Otherwise the
// fresh turn becomes the entry. The returned release function must be called
// once the HTTP handler has finished.
func (l *turnReplayLedger) acquire(key [32]byte, fresh *protocol.Turn, model string, stream bool, purpose string, diags []protocol.Diagnostic) (turn *protocol.Turn, requestID string, release func()) {
	if l == nil || fresh == nil {
		return fresh, fresh.RequestID(), func() {}
	}
	l.mu.Lock()
	now := l.now()
	for k, e := range l.entries {
		if e.active == 0 && !now.Before(e.expires) {
			delete(l.entries, k)
		}
	}
	e := l.entries[key]
	if e == nil {
		e = &turnReplayEntry{turn: fresh, active: 1}
		l.entries[key] = e
		l.mu.Unlock()
		return fresh, fresh.RequestID(), func() { l.release(key) }
	}
	e.active++
	shared := e.turn
	links := fresh.Snapshot().ToolLinks
	l.mu.Unlock()
	for _, d := range diags {
		shared.AddDiagnostic(d)
	}
	shared.AddToolLinks(links...)
	requestID = shared.AddRequest(model, stream, purpose)
	return shared, requestID, func() { l.release(key) }
}

func (l *turnReplayLedger) release(key [32]byte) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		return
	}
	if e.active > 0 {
		e.active--
	}
	if e.active == 0 {
		e.expires = l.now().Add(l.grace)
	}
}

// unstableDeliveryLedger tracks anonymous requests that have no stable session
// or task identifier. A repeated identical request while an answer is still in
// flight, or within the replay grace after a response delivered tool actions, is
// refused with execution_status_pending_verification instead of blindly
// generating a second action batch. Entries expire after the replay grace; the
// proxy does not claim cross-process exactly-once execution.
type unstableDeliveryLedger struct {
	mu      sync.Mutex
	grace   time.Duration
	now     func() time.Time
	entries map[[32]byte]*unstableDeliveryEntry
}

type unstableDeliveryEntry struct {
	active    int
	delivered bool
	expires   time.Time
}

func newUnstableDeliveryLedger(grace time.Duration) *unstableDeliveryLedger {
	return &unstableDeliveryLedger{grace: grace, now: time.Now, entries: map[[32]byte]*unstableDeliveryEntry{}}
}

func (l *unstableDeliveryLedger) pruneLocked(now time.Time) {
	for k, e := range l.entries {
		if e.active == 0 && !now.Before(e.expires) {
			delete(l.entries, k)
		}
	}
}

// claim reports whether the request may proceed. A duplicate is refused while
// another identical anonymous request is active or while an earlier delivery's
// execution status is still pending verification within the grace window.
func (l *unstableDeliveryLedger) claim(key [32]byte) bool {
	if l == nil || l.grace <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(now)
	if e := l.entries[key]; e != nil {
		if e.active > 0 {
			return false
		}
		if e.delivered && now.Before(e.expires) {
			return false
		}
	}
	l.entries[key] = &unstableDeliveryEntry{active: 1}
	return true
}

// release finishes a claim. If the response delivered tool actions, the
// pending-verification window starts now and lasts for the replay grace.
func (l *unstableDeliveryLedger) release(key [32]byte, delivered bool) {
	if l == nil || l.grace <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		return
	}
	if e.active > 0 {
		e.active--
	}
	if delivered {
		e.delivered = true
		e.expires = l.now().Add(l.grace)
	}
	if e.active == 0 && !e.delivered {
		delete(l.entries, key)
	}
}

func requestPurpose(class, kind string, autoCheck bool) string {
	if autoCheck {
		return "auto_check"
	}
	switch strings.ToLower(strings.TrimSpace(class)) {
	case "auxiliary":
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "summary-extraction":
			return "summary"
		case "followup-generation":
			return "background"
		case "title", "title-generation", "session-title":
			return "title"
		default:
			return "auxiliary"
		}
	case "side_reply":
		return "auxiliary"
	case "compaction":
		return "compaction"
	case "":
		return "main"
	default:
		return class
	}
}

func requestedEffortLabel(req anthropic.MessagesRequest) string {
	if req.OutputConfig != nil && strings.TrimSpace(req.OutputConfig.Effort) != "" {
		return strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort))
	}
	if req.Thinking != nil && strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "enabled") && req.Thinking.BudgetTokens > 0 {
		return fmt.Sprintf("budget_tokens:%d", req.Thinking.BudgetTokens)
	}
	return ""
}

func setTraceHeaders(w http.ResponseWriter, turn *protocol.Turn, mode protocol.Mode) {
	if turn == nil {
		return
	}
	w.Header().Set(protocol.TraceHeader, turn.ID())
	w.Header().Set(protocol.ModeHeader, string(mode))
	w.Header().Set("X-NeoSwitch-Policy-Rev", turn.Policy())
}

func traceInfo(turn *protocol.Turn, model string) map[string]any {
	if turn == nil {
		return nil
	}
	info := map[string]any{
		"turn_id":         turn.ID(),
		"policy_rev":      turn.Policy(),
		"mode":            string(turn.Mode()),
		"requested_model": model,
	}
	if diags := turn.Diagnostics(); len(diags) > 0 {
		info["diagnostics"] = diags
	}
	if snap := turn.Snapshot(); snap.Budget != nil {
		info["budget"] = *snap.Budget
	}
	return info
}

func updateDiagnosticsHeader(w http.ResponseWriter, turn *protocol.Turn) {
	if turn == nil {
		return
	}
	if value := protocol.DiagnosticsHeaderValue(turn.Diagnostics()); value != "" {
		w.Header().Set(protocol.DiagnosticsHeader, value)
	}
}

func persistTrace(store *protocol.TraceStore, turn *protocol.Turn) {
	if store == nil || turn == nil {
		return
	}
	// Records are metadata only; failures to persist must not change the
	// client-visible response, but are surfaced through the trace CLI as missing.
	_ = store.Save(turn.Snapshot())
}

func boolPtr(v bool) *bool { return &v }

// writeProtocolFailure writes an Anthropic-shaped error with stable reason
// code, stage and retryability either as a pre-stream HTTP response or, when
// already in an SSE stream, as an SSE error event.
func writeProtocolFailure(w http.ResponseWriter, turn *protocol.Turn, err error) {
	status, typ, message, reason, stage, retryable := protocolErrorDetails(err)
	if rateLimited := (*translate.RateLimitError)(nil); errors.As(err, &rateLimited) && rateLimited.Retried {
		// Claude Code honors this on a 429: it shows the message once instead of retrying up to ten times.
		w.Header().Set("x-should-retry", "false")
	}
	w.Header().Set(protocol.ReasonHeader, reason)
	w.Header().Set(protocol.StageHeader, stage)
	retry := "false"
	if retryable {
		retry = "true"
	}
	w.Header().Set(protocol.RetryableHeader, retry)
	if turn != nil {
		if purpose := turn.Purpose(); purpose != "" && purpose != "main" {
			turn.AddDiagnostic(protocol.Diagnostic{Code: protocol.ReasonAuxiliaryFailure, Stage: protocol.StageAuxiliary, Message: fmt.Sprintf("auxiliary request (%s) failed: %s", purpose, message), Severity: "error", ReasonCode: reason})
		}
		turn.AddDiagnostic(protocol.Diagnostic{Code: reason, Stage: stage, Message: message, Severity: "error", ReasonCode: reason, Retryable: boolPtr(retryable)})
		updateDiagnosticsHeader(w, turn)
	}
	writeAPIErrorDetails(w, status, typ, message, reason, stage, retryable)
}

func protocolErrorDetails(err error) (status int, typ, message, reason, stage string, retryable bool) {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		status = pe.Status
		if status == 0 {
			status = http.StatusBadGateway
		}
		typ = pe.Type
		if typ == "" {
			typ = "api_error"
		}
		message = pe.Message
		if message == "" {
			message = err.Error()
		}
		reason = pe.ReasonCode
		if reason == "" {
			reason = protocol.ReasonUpstreamError
		}
		stage = pe.Stage
		if stage == "" {
			stage = protocol.StageUpstream
		}
		return status, typ, message, reason, stage, pe.Retryable
	}
	status, typ, message = upstreamStatus(err)
	reason, stage, retryable = inferReason(err, status)
	return
}

func inferReason(err error, status int) (string, string, bool) {
	var unavailable *translate.UnavailableError
	if errors.As(err, &unavailable) {
		return protocol.ReasonUpstreamError, protocol.StageUpstream, false
	}
	var retryable *translate.RetryableError
	if errors.As(err, &retryable) {
		return protocol.ReasonUpstreamError, protocol.StageUpstream, true
	}
	var rate *translate.RateLimitError
	if errors.As(err, &rate) {
		return protocol.ReasonRateLimited, protocol.StageUpstream, true
	}
	var unsupported *translate.UnsupportedError
	if errors.As(err, &unsupported) {
		return protocol.ReasonInvalidRequest, protocol.StageRequest, false
	}
	var up *translate.UpstreamError
	if errors.As(err, &up) {
		lower := strings.ToLower(up.Reason)
		switch {
		case strings.Contains(lower, "empty stream"):
			return protocol.ReasonMissingTerminal, protocol.StageTermination, false
		case strings.Contains(lower, "finish reason"):
			return protocol.ReasonUpstreamRefused, protocol.StageTermination, false
		case strings.Contains(lower, "no candidates"):
			return protocol.ReasonMissingTerminal, protocol.StageTermination, false
		default:
			return protocol.ReasonUpstreamError, protocol.StageUpstream, false
		}
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Code == http.StatusTooManyRequests:
			return protocol.ReasonRateLimited, protocol.StageUpstream, true
		case apiErr.Code >= 500 || apiErr.Code == http.StatusServiceUnavailable:
			return protocol.ReasonUpstreamError, protocol.StageUpstream, true
		default:
			return protocol.ReasonUpstreamError, protocol.StageUpstream, false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return protocol.ReasonTimeout, protocol.StageUpstream, true
	}
	if errors.Is(err, context.Canceled) {
		return protocol.ReasonUpstreamCancelled, protocol.StageUpstream, false
	}
	return protocol.ReasonUpstreamError, protocol.StageUpstream, status == http.StatusTooManyRequests || status == 529 || status >= 500
}

// CapabilityTable returns the backend's declared constraint capabilities, or
// the permissive fallback for embedded/test backends.
func CapabilityTable(backend Backend) protocol.CapabilityTable {
	return capabilityTable(backend)
}

// capabilityTable returns the backend's declared constraint capabilities, or a
// permissive table for test/embedded backends that do not implement the
// reporter (their path is the direct in-process one, which carries the request
// fields untouched).
func capabilityTable(backend Backend) protocol.CapabilityTable {
	if reporter, ok := backend.(protocol.CapabilityReporter); ok {
		if table := reporter.ProtocolCapabilities(); len(table) > 0 {
			return table
		}
	}
	searchCapability := protocol.Capability{Level: protocol.SupportUnsupported, Note: "this backend does not implement web search"}
	if _, ok := backend.(WebSearcher); ok {
		searchCapability = protocol.Capability{Level: protocol.SupportApproximate, Note: "only returned links can be filtered by domain"}
	}
	return protocol.CapabilityTable{
		protocol.ConstraintMaxTokens:        {Level: protocol.SupportNative},
		protocol.ConstraintStopSequences:    {Level: protocol.SupportNative},
		protocol.ConstraintSampling:         {Level: protocol.SupportNative},
		protocol.ConstraintStructuredOutput: {Level: protocol.SupportUnsupported, Note: "the generic translation path does not translate output_config.format"},
		protocol.ConstraintParallelToolUse:  {Level: protocol.SupportUnsupported, Note: "the generic translation path cannot disable parallel tool calls"},
		protocol.ConstraintSearchDomains:    searchCapability,
	}
}

func presentConstraints(req anthropic.MessagesRequest, translated translate.Request) map[string]bool {
	present := map[string]bool{}
	present[protocol.ConstraintMaxTokens] = req.MaxTokens > 0
	if len(req.Stop) > 0 {
		present[protocol.ConstraintStopSequences] = true
	}
	if req.Temperature != nil || req.TopP != nil || req.TopK != nil {
		present[protocol.ConstraintSampling] = true
	}
	if req.OutputConfig != nil {
		trimmed := strings.TrimSpace(string(req.OutputConfig.Format))
		if trimmed != "" && trimmed != "null" {
			present[protocol.ConstraintStructuredOutput] = true
		}
	}
	if req.ToolChoice != nil && req.ToolChoice.DisableParallelToolUse {
		present[protocol.ConstraintParallelToolUse] = true
	}
	if translated.WebSearch != nil && (len(translated.WebSearch.AllowedDomains) > 0 || len(translated.WebSearch.BlockedDomains) > 0) {
		present[protocol.ConstraintSearchDomains] = true
	}
	for _, tool := range req.Tools {
		if strings.HasPrefix(tool.Type, "web_search_") && (len(tool.AllowedDomains) > 0 || len(tool.BlockedDomains) > 0) {
			present[protocol.ConstraintSearchDomains] = true
		}
	}
	return present
}

// checkRequestConstraints records readable diagnostics for optional fields
// that a backend cannot honor and, in strict mode, rejects before generation
// when a required constraint is not satisfied.
func checkRequestConstraints(turn *protocol.Turn, mode protocol.Mode, table protocol.CapabilityTable, required, present map[string]bool) error {
	var missing []string
	for _, name := range protocol.ConstraintNames() {
		if !present[name] {
			continue
		}
		capability, ok := table[name]
		if !ok {
			capability = protocol.Capability{Level: protocol.SupportUnsupported, Note: "capability is not declared for this backend"}
		}
		if capability.Satisfied() {
			continue
		}
		if required[name] {
			missing = append(missing, name)
		}
		message := fmt.Sprintf("%s is %s on this backend", name, capability.Level)
		if capability.Note != "" {
			message += ": " + capability.Note
		}
		if turn != nil {
			turn.AddDiagnostic(protocol.Diagnostic{Code: "constraint_degraded", Stage: protocol.StageValidation, Message: message, Severity: "warning"})
		}
	}
	if mode == protocol.ModeStrict && len(missing) > 0 {
		return protocol.Errorf(protocol.ReasonUnsupportedConstraint, protocol.StageValidation, false, 400, "invalid_request_error",
			fmt.Sprintf("strict mode cannot satisfy required request constraints (%s) on this backend; no request was sent", strings.Join(missing, ", ")))
	}
	return nil
}

// requiredConstraints resolves which request constraints the workflow
// explicitly declared required. Without the header nothing optional is
// upgraded into a hard requirement: Claude Code sends protocol-convention
// fields such as max_tokens, and optional fields it happens to include must
// remain best-effort (reported through constraint_degraded) unless the
// workflow declares them required before the turn starts.
func requiredConstraints(headerValues []string) map[string]bool {
	if len(headerValues) > 0 {
		return protocol.ParseRequiredConstraints(strings.Join(headerValues, ","))
	}
	return map[string]bool{}
}

// validateStrictEvidence checks redacted attempt evidence collected by the
// backend. A mismatch between the selected/sent model and the model the
// upstream reported is a strict-mode failure before any tool action is
// delivered.
func validateStrictEvidence(turn *protocol.Turn) error {
	if turn == nil || turn.Mode() != protocol.ModeStrict {
		return nil
	}
	snap := turn.Snapshot()
	for _, attempt := range snap.Attempts {
		if attempt.Purpose != "main" && attempt.Purpose != "replay" {
			continue
		}
		if attempt.SelectionAck != "" && attempt.SelectionAck != protocol.Unknown && attempt.SentModel != "" && attempt.SentModel != protocol.Unknown && attempt.SelectionAck != attempt.SentModel {
			return protocol.Errorf(protocol.ReasonModelMismatch, protocol.StageUpstream, false, 502, "api_error",
				fmt.Sprintf("upstream selection acknowledgement %q does not match the sent model %q; stopping before tool delivery", attempt.SelectionAck, attempt.SentModel))
		}
		if attempt.ReportedModel != "" && attempt.ReportedModel != protocol.Unknown {
			selected := attempt.SentModel
			if selected == "" || selected == protocol.Unknown {
				selected = attempt.ResolvedModel
			}
			if selected != "" && selected != protocol.Unknown && attempt.ReportedModel != selected {
				return protocol.Errorf(protocol.ReasonModelMismatch, protocol.StageUpstream, false, 502, "api_error",
					fmt.Sprintf("upstream reported model %q but the selected/sent model was %q; stopping before tool delivery", attempt.ReportedModel, selected))
			}
		}
	}
	return nil
}

// modelEvidenceForResponse extracts the main attempt's selected/reported model
// for inclusion in diagnostic headers/body metadata.
func modelEvidenceForResponse(turn *protocol.Turn) map[string]any {
	if turn == nil {
		return nil
	}
	snap := turn.Snapshot()
	var mainAttempt *protocol.AttemptRecord
	var replayAttempt *protocol.AttemptRecord
	for i := range snap.Attempts {
		a := &snap.Attempts[i]
		if a.Origin == "local" {
			continue
		}
		switch a.Purpose {
		case "main":
			mainAttempt = a
		case "replay":
			replayAttempt = a
		}
	}
	if mainAttempt == nil {
		mainAttempt = replayAttempt
	}
	if mainAttempt == nil {
		return nil
	}
	return map[string]any{
		"resolved_model":  mainAttempt.ResolvedModel,
		"sent_model":      mainAttempt.SentModel,
		"selection_ack":   mainAttempt.SelectionAck,
		"reported_model":  mainAttempt.ReportedModel,
		"sent_effort":     mainAttempt.SentEffort,
		"reported_effort": mainAttempt.ReportedEffort,
	}
}

// writeUpstreamErrorWithTrace writes a pre-stream upstream error and records
// its reason code/stage on the turn.
func writeUpstreamErrorWithTrace(w http.ResponseWriter, turn *protocol.Turn, err error) {
	writeProtocolFailure(w, turn, err)
}

// JSONResponseMetadata builds the optional redacted metadata object attached
// to non-streaming responses.
func JSONResponseMetadata(turn *protocol.Turn, model string) map[string]any {
	info := traceInfo(turn, model)
	if info == nil {
		return nil
	}
	if evidence := modelEvidenceForResponse(turn); evidence != nil {
		info["evidence"] = evidence
	}
	return info
}

// encodeDiagnosticsField returns diagnostics for SSE message_delta when any
// exist, or nil.
func encodeDiagnosticsField(turn *protocol.Turn) any {
	if turn == nil {
		return nil
	}
	diags := turn.Diagnostics()
	if len(diags) == 0 {
		return nil
	}
	return diags
}

// jsonRawOrEmpty returns raw or a JSON null.
// markExecutionUnknown records that generated tool actions were handed to the
// client but their external execution result is not known to the proxy. It is
// never presented as success of the tool action itself.
func markExecutionUnknown(turn *protocol.Turn, delivery string) {
	if turn == nil {
		return
	}
	for _, a := range turn.Snapshot().Actions {
		if a.Origin == "upstream" && a.Delivery == delivery {
			turn.UpdateAction(a.Ref, func(rec *protocol.ActionRecord) {
				rec.Result = "unknown"
			})
		}
	}
	turn.AddDiagnostic(protocol.Diagnostic{
		Code: protocol.ReasonExecutionUnknown, Stage: protocol.StageDelivery,
		Message:  "tool execution status pending verification: NeoSwitch delivered tool actions to the client but does not execute tools or observe their acceptance; verify with the external executor/workflow",
		Severity: "info", ReasonCode: protocol.ReasonExecutionUnknown,
	})
}

func jsonRawOrEmpty(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}
