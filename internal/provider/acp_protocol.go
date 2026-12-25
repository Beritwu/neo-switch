package provider

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	acp "github.com/coder/acp-go-sdk"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// ProtocolCapabilities describes the request constraints the Antigravity ACP
// path can honor. ACP carries the prompt, tool definitions and tool choice in
// text, but max output tokens, stop sequences, sampling parameters, response
// format, parallel-tool disabling and search domain limits are not enforced by
// agy through this path.
func (a *AntigravityACP) ProtocolCapabilities() protocol.CapabilityTable {
	return protocol.CapabilityTable{
		protocol.ConstraintMaxTokens:        {Level: protocol.SupportUnsupported, Note: "Antigravity ACP does not accept max output tokens; agy applies its own per-model limit"},
		protocol.ConstraintStopSequences:    {Level: protocol.SupportUnsupported, Note: "Antigravity ACP has no stop-sequence control"},
		protocol.ConstraintSampling:         {Level: protocol.SupportUnsupported, Note: "Antigravity ACP does not accept temperature/top_p/top_k"},
		protocol.ConstraintStructuredOutput: {Level: protocol.SupportUnsupported, Note: "Antigravity ACP has no structured-output mode; the JSON envelope is a prompt convention only"},
		protocol.ConstraintParallelToolUse:  {Level: protocol.SupportUnsupported, Note: "Antigravity ACP does not accept parallel_tool_calls=false"},
		protocol.ConstraintSearchDomains:    {Level: protocol.SupportApproximate, Note: "Google search cannot be site-limited; only returned links are filtered and the summary is replaced with an omission note"},
	}
}

func acpStrict(req translate.Request) bool {
	return req.Mode == protocol.ModeStrict
}

// acpRequestPurpose classifies the request's role for auxiliary policy,
// accounting and diagnostics.
func acpRequestPurpose(req translate.Request) string {
	if p := strings.ToLower(strings.TrimSpace(req.Purpose)); p != "" {
		return p
	}
	if req.Trace != nil {
		if p := req.Trace.Purpose(); p != "" {
			return p
		}
	}
	if req.Origin.AutoModeCheck {
		return "auto_check"
	}
	switch strings.ToLower(strings.TrimSpace(req.Origin.Class)) {
	case "auxiliary":
		switch strings.ToLower(strings.TrimSpace(req.Origin.Kind)) {
		case "followup-generation":
			return "background"
		case "summary-extraction":
			return "summary"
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
		return strings.ToLower(strings.TrimSpace(req.Origin.Class))
	}
}

// acpRequestedEffort returns the effort label from the request, folding a
// mapped thinking level when the translated request did not carry the label.
func acpRequestedEffort(req translate.Request) string {
	if e := strings.ToLower(strings.TrimSpace(req.RequestedEffort)); e != "" {
		return e
	}
	if req.ThinkingLevel != "" {
		return strings.ToLower(string(req.ThinkingLevel))
	}
	return ""
}

func acpRequestedModel(req translate.Request) string {
	if m := strings.TrimSpace(req.RequestedModel); m != "" {
		return m
	}
	return ""
}

func acpEffortValue(level acp.SessionConfigValueId) string {
	if strings.TrimSpace(string(level)) == "" {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(level)))
}

func acpSentEffortLabel(level acp.SessionConfigValueId, explicit bool) string {
	if explicit {
		if v := acpEffortValue(level); v != "" {
			return v
		}
	}
	if v := acpEffortValue(level); v != "" {
		return v
	}
	return "default"
}

func acpStopReasonLabel(reason acp.StopReason) string {
	switch reason {
	case "":
		return "missing"
	case acp.StopReasonEndTurn:
		return "stop"
	case acp.StopReasonMaxTokens:
		return "max_tokens"
	case acp.StopReasonRefusal:
		return "refusal"
	case acp.StopReasonCancelled:
		return "cancelled"
	default:
		return strings.ToLower(string(reason))
	}
}

// acpUsageFromResult converts one ACP prompt response's usage snapshot into
// the redacted per-attempt usage record. InputTokens in ACP excludes cache
// reads; promptTokens includes them as the context size.
func acpUsageFromResult(u *acp.Usage) *protocol.UsageRecord {
	if u == nil {
		return protocol.NormalizeUsage(0, 0, 0, false, false, false, protocol.Unknown)
	}
	cached := int64(0)
	hasCached := u.CachedReadTokens != nil
	if hasCached {
		cached = *u.CachedReadTokens
	}
	return protocol.NormalizeUsage(promptTokens(u), u.OutputTokens, cached, true, true, hasCached, "upstream")
}

func acpTerminationReason(stop acp.StopReason) string {
	switch stop {
	case acp.StopReasonMaxTokens:
		return protocol.ReasonUpstreamTruncated
	case acp.StopReasonCancelled:
		return protocol.ReasonUpstreamCancelled
	case acp.StopReasonRefusal:
		return protocol.ReasonUpstreamRefused
	case "":
		return protocol.ReasonMissingTerminal
	default:
		return ""
	}
}

// shortToolRef renders a stable, short local reference for a tool call/result
// seen in the ACP prompt text. Call and result with the same ID map to the
// same reference; structured paths keep the full ID association.
func shortToolRef(id, name string) string {
	key := id
	if key == "" {
		key = "\x00name:" + name
	}
	h := uint64(14695981039346656037)
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	var buf [8]byte
	binary.BigEndian.PutUint32(buf[:4], uint32(h>>32))
	binary.BigEndian.PutUint32(buf[4:], uint32(h))
	return "C" + hex.EncodeToString(buf[:4])
}

const shortToolRefRunes = 9 // "C" + 8 hex characters

// promptTraceOptions describes one ACP prompt call for redacted turn tracing.
type promptTraceOptions struct {
	req             translate.Request
	purpose         string
	originOverride  string
	parentAttemptID string
	trigger         string
	repairType      string
	beforeDigest    string
	afterDigest     string
	segment         int
	segments        int
	generation      int
	historyReuse    string
	historyRef      string
	// writeLike marks a malformed tool call involving write parameters, used
	// to forbid automatic model-based repair in strict mode.
	writeLike bool
	// degradeAllowed is shared across the prompts of one request so compat uses
	// at most one pre-output effort degradation.
	degradeAllowed *bool
}

type promptAck struct {
	model      string
	effort     string
	sentEffort string
	AttemptID  string
}

// acpAuxiliaryConfig returns the configured auxiliary-call policy.
func acpAuxiliaryConfig() protocol.AuxiliaryConfig {
	return protocol.AuxiliaryConfigFromEnv()
}

// acpLastAttemptID returns the most recent recorded attempt matching one of
// purposes, used to attach auxiliary calls to the main attempt that triggered
// them.
func acpLastAttemptID(trace *protocol.Turn, purposes ...string) string {
	if trace == nil {
		return ""
	}
	match := func(p string) bool {
		if len(purposes) == 0 {
			return true
		}
		for _, want := range purposes {
			if p == want {
				return true
			}
		}
		return false
	}
	attempts := trace.Snapshot().Attempts
	for i := len(attempts) - 1; i >= 0; i-- {
		if match(attempts[i].Purpose) && attempts[i].Origin != "local" {
			return attempts[i].AttemptID
		}
	}
	return ""
}

// acpAuxiliaryFallbackModel chooses a deterministic allowed fallback for an
// auxiliary call whose configured model is restricted. Explicitly configured
// fallback models are preferred over other listed models.
func acpAuxiliaryFallbackModel(cfg protocol.AuxiliaryConfig, mainModel string) (string, bool) {
	var candidates []string
	for m := range cfg.Fallbacks {
		candidates = append(candidates, m)
	}
	for m := range cfg.Models {
		candidates = append(candidates, m)
	}
	slicesSort(candidates)
	seen := map[string]bool{}
	for _, m := range candidates {
		if seen[m] || m == mainModel {
			continue
		}
		seen[m] = true
		if len(cfg.Models) > 0 && !cfg.AllowsModel(m) {
			continue
		}
		if len(cfg.Models) == 0 && len(cfg.Fallbacks) > 0 && !cfg.Fallbacks[m] {
			continue
		}
		return m, true
	}
	return "", false
}

// acpIsAuxiliaryPurpose reports whether purpose is an auxiliary model call
// governed by auxiliary configuration.
func acpIsAuxiliaryPurpose(purpose string) bool {
	switch purpose {
	case "background", "summary", "title", "auxiliary", "auto_check", "search", "param_repair":
		return true
	}
	return false
}

// acpSafetyPurpose reports whether purpose is a safety check that must never be
// silently skipped because auxiliary models are restricted.
func acpSafetyPurpose(purpose string) bool {
	return purpose == "safeguard" || purpose == "auto_check"
}

// acpCheckStrictEffort preflight validates that the requested effort can be
// honored before any prompt is sent. It returns the level to send and whether
// it is explicitly selected (as opposed to the session default).
func (a *AntigravityACP) acpCheckStrictEffort(req translate.Request, s *acpSession, forcedLow bool, desired acp.SessionConfigValueId, targetRaw string) (acp.SessionConfigValueId, bool, error) {
	if !acpStrict(req) {
		return desired, desired != "", nil
	}
	requested := acpRequestedEffort(req)
	if requested == "" {
		return "", false, protocol.Errorf(protocol.ReasonMissingEffort, protocol.StageValidation, false, 400, "invalid_request_error",
			"strict mode requires an explicit effort for Antigravity ACP; no request was sent")
	}
	if req.EffortApproximate {
		key := requested
		if strings.HasPrefix(key, "budget_tokens") {
			key = "budget_tokens"
		}
		if !req.Approvals.AllowsEffort(key) {
			return "", false, protocol.Errorf(protocol.ReasonEffortApproximationDenied, protocol.StageValidation, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode cannot represent effort %q exactly upstream without approval; no request was sent", requested))
		}
	}
	if targetRaw == "" {
		return "", false, protocol.Errorf(protocol.ReasonUnknownEffort, protocol.StageValidation, false, 400, "invalid_request_error",
			fmt.Sprintf("strict mode cannot map requested effort %q to an Antigravity thought level; no request was sent", requested))
	}
	if forcedLow && requested != "low" {
		return "", false, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
			fmt.Sprintf("strict mode cannot honor requested effort %q for this auxiliary/background request: Antigravity ACP caps it to low; no request was sent", requested))
	}
	if desired == "" {
		return "", false, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
			fmt.Sprintf("strict mode requires effort %q but the Antigravity session offers no thought level; no request was sent", requested))
	}
	if !offersConfigValue(s.options, acpThoughtLevel, desired) {
		return "", false, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
			fmt.Sprintf("strict mode cannot honor effort %q: model %q does not offer thought level %q; no request was sent", requested, s.model, desired))
	}
	return desired, true, nil
}

// acpCheckSelectionAck verifies that the model selection acknowledgement, when
// the upstream provided one, matches the selected model.
func acpCheckSelectionAck(turn *protocol.Turn, s *acpSession) error {
	ack := strings.TrimSpace(s.modelAck)
	if ack == "" || ack == protocol.Unknown {
		return nil
	}
	if ack != s.model {
		if turn != nil {
			turn.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonModelMismatch, Stage: protocol.StageUpstream,
				Message:  fmt.Sprintf("Antigravity acknowledged model %q but %q was selected", ack, s.model),
				Severity: "error", ReasonCode: protocol.ReasonModelMismatch,
			})
		}
		return protocol.Errorf(protocol.ReasonModelMismatch, protocol.StageUpstream, false, 502, "api_error",
			fmt.Sprintf("upstream acknowledged model %q but %q was selected; no tool actions will be delivered", ack, s.model))
	}
	return nil
}

// acpRecordPromptAttempt adds a redacted attempt record for a prompt about to
// be sent and returns its ID and a finish updater.
func acpRecordPromptAttempt(s *acpSession, opt promptTraceOptions, sentLevel acp.SessionConfigValueId, explicitLevel bool, ack promptAck, evict func(int64) int64) (string, func(res *acp.PromptResponse, err error)) {
	req := opt.req
	trace := req.Trace
	if trace == nil {
		return "", func(*acp.PromptResponse, error) {}
	}
	purpose := opt.purpose
	if purpose == "" {
		purpose = acpRequestPurpose(req)
		if purpose == "" {
			purpose = "main"
		}
	}
	origin := opt.originOverride
	if origin == "" {
		origin = attemptOrigin(req)
	}
	requestedModel := modelOrUnknown(acpRequestedModel(req))
	resolved := modelOrUnknown(s.model)
	modelAck := protocol.Unknown
	modelSource := "none"
	if strings.TrimSpace(s.modelAck) != "" {
		modelAck = strings.TrimSpace(s.modelAck)
		modelSource = "acp_session_config_ack"
	}
	reportedEffort := protocol.Unknown
	effortSource := "none"
	if strings.TrimSpace(ack.effort) != "" {
		reportedEffort = strings.ToLower(strings.TrimSpace(ack.effort))
		effortSource = "acp_config_option_ack"
	}
	sentEffort := ack.sentEffort
	if sentEffort == "" {
		sentEffort = acpSentEffortLabel(sentLevel, explicitLevel)
	}
	record := protocol.AttemptRecord{
		Purpose:              purpose,
		Trigger:              opt.trigger,
		Origin:               origin,
		Backend:              "antigravity-acp",
		Segment:              opt.segment,
		Segments:             opt.segments,
		Generation:           opt.generation,
		RequestedModel:       requestedModel,
		ResolvedModel:        resolved,
		SentModel:            resolved,
		SelectionAck:         modelAck,
		ReportedModel:        protocol.Unknown,
		RequestedEffort:      effortOrUnknown(acpRequestedEffort(req)),
		SentEffort:           effortOrUnknown(sentEffort),
		ReportedEffort:       reportedEffort,
		UsageSource:          protocol.Unknown,
		RepairType:           opt.repairType,
		BeforeDigest:         opt.beforeDigest,
		AfterDigest:          opt.afterDigest,
		HistoryReuse:         opt.historyReuse,
		HistoryRef:           opt.historyRef,
		ModelEvidenceSource:  modelSource,
		EffortEvidenceSource: effortSource,
	}
	if opt.parentAttemptID != "" {
		record.ParentAttemptID = opt.parentAttemptID
	}
	id := trace.AddAttempt(record)
	return id, func(res *acp.PromptResponse, err error) {
		trace.UpdateAttempt(id, func(rec *protocol.AttemptRecord) {
			if err != nil {
				rec.Termination = "error"
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					if errors.Is(err, context.DeadlineExceeded) {
						rec.Termination = "timeout"
					}
				}
				rec.ReasonCode = classifyAttemptError(err)
				rec.Usage = protocol.NormalizeUsage(0, 0, 0, false, false, false, protocol.Unknown)
				rec.UsageSource = protocol.Unknown
				return
			}
			if res == nil {
				return
			}
			rec.Termination = acpStopReasonLabel(res.StopReason)
			if reason := acpTerminationReason(res.StopReason); reason != "" && res.StopReason != acp.StopReasonEndTurn {
				rec.ReasonCode = reason
			}
			if res.Usage != nil {
				rec.Usage = acpUsageFromResult(res.Usage)
				rec.UsageSource = "upstream"
			} else {
				rec.Usage = protocol.NormalizeUsage(0, 0, 0, false, false, false, protocol.Unknown)
				rec.UsageSource = protocol.Unknown
			}
		})
	}
}

// acpAuxFingerprint hashes the auxiliary configuration and mode/policy for
// session compatibility checks without retaining user content.
func acpAuxFingerprint(req translate.Request) string {
	h := sha256.New()
	fmt.Fprintf(h, "mode=%s|policy=%s|purpose=%s|effort=%s|task=%s",
		req.Mode, req.PolicyRev, acpRequestPurpose(req), acpRequestedEffort(req), req.TaskID)
	keys := make([]string, 0, len(req.RequiredConstraints))
	for k, v := range req.RequiredConstraints {
		if v {
			keys = append(keys, k)
		}
	}
	slicesSort(keys)
	for _, k := range keys {
		h.Write([]byte("|required=" + k))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func slicesSort(items []string) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j] < items[j-1]; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

// decodeJSONMapUseNumber decodes a JSON object preserving numeric precision.
func decodeJSONMapUseNumber(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// acpReserveBytes reserves bytes in a turn budget, evicting old replay caches
// once when the limit is exceeded.
func acpReserveBytes(budget *protocol.TurnBudget, evict func(int64) int64, kind string, n int64) error {
	if budget == nil || n <= 0 {
		return nil
	}
	if err := budget.Reserve(kind, n); err == nil {
		return nil
	} else if evict == nil {
		return err
	}
	evict(n)
	return budget.Reserve(kind, n)
}

func parseSegmentLabel(i, total int) string {
	return strconv.Itoa(i) + "/" + strconv.Itoa(total)
}

// addACPDecoderDiagnostics surfaces compatibility transformations and omissions
// to the caller without exposing answer content.
func addACPDecoderDiagnostics(trace *protocol.Turn, d *envelopeDecoder) {
	if trace == nil || d == nil {
		return
	}
	keptParts := 0
	for _, part := range d.answer {
		if part != nil && part.FunctionCall != nil {
			keptParts++
		}
	}
	if d.mergedObjects > 0 || d.droppedCalls > 0 {
		trace.AddDiagnostic(protocol.Diagnostic{
			Code: "tool_batch_adjusted", Stage: protocol.StageTool,
			Message:  fmt.Sprintf("compat tool batch handling: input=%d kept=%d dropped_or_undelivered=%d merged_objects=%d", d.inputCalls, keptParts, d.droppedCalls, d.mergedObjects),
			Severity: "warning",
		})
	}
	if d.trailingBytes > 0 || d.inexactReason == "trailing_after_envelope" {
		trace.AddDiagnostic(protocol.Diagnostic{
			Code: "trailing_content_ignored", Stage: protocol.StageTool,
			Message:  fmt.Sprintf("compat ignored %d bytes of trailing content after the answer object (kind %s)", d.trailingBytes, d.trailingKind),
			Severity: "warning",
		})
	}
	if d.streamedMismatch {
		trace.AddDiagnostic(protocol.Diagnostic{
			Code: protocol.ReasonStreamedTextConflict, Stage: protocol.StageStream,
			Message: "compat continued after streamed text conflicted with the final answer; session reuse was disabled", Severity: "warning",
		})
	}
	if d.repairedTail != "" {
		trace.AddDiagnostic(protocol.Diagnostic{
			Code: "local_repair", Stage: protocol.StageTool,
			Message: fmt.Sprintf("deterministic structural repair (%s) applied to the answer envelope", d.repairedTail), Severity: "info",
		})
	}
	if d.inexactReason == "no_envelope" {
		trace.AddDiagnostic(protocol.Diagnostic{
			Code: "unstructured_answer", Stage: protocol.StageUpstream,
			Message: fmt.Sprintf("upstream answer was not a single clean JSON envelope (kind %s); compat passed it through as text", d.noEnvelopeKind), Severity: "warning",
		})
	}
}

// acpWriteLikeRepair reports whether a malformed tool envelope concerns a
// write-like tool or its write parameters, whose values must never be guessed
// or rewritten by a model.
func acpWriteLikeRepair(raw string, names map[string]struct{}) bool {
	for name := range names {
		switch strings.ToLower(name) {
		case "write", "edit", "multiedit", "notebookedit", "write_file", "edit_file":
			if strings.Contains(strings.ToLower(raw), strings.ToLower(name)) {
				return true
			}
		}
	}
	for _, key := range []string{`"old_string"`, `"new_string"`, `"file_path"`, `"replace_all"`, `"edits"`, `"content"`, `"notebook_path"`, `"new_source"`} {
		if strings.Contains(raw, key) {
			return true
		}
	}
	return false
}

// acpStrictEffortMatches rejects sending a standard effort label that differs
// from the requested one in strict mode.
func acpStrictEffortMatches(requested string, level acp.SessionConfigValueId) bool {
	requested = strings.ToLower(strings.TrimSpace(requested))
	switch requested {
	case "low", "medium", "high", "xhigh":
		return strings.ToLower(string(level)) == requested
	case "":
		return false
	}
	return true
}
