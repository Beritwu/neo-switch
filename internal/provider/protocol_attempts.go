package provider

import (
	"errors"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// tracePurpose returns the attempt purpose for req, falling back to main.
func tracePurpose(req translate.Request) string {
	if strings.TrimSpace(req.Purpose) != "" {
		return strings.ToLower(strings.TrimSpace(req.Purpose))
	}
	if req.Trace != nil {
		return req.Trace.Purpose()
	}
	return "main"
}

// attemptOrigin renders the redacted origin name for an attempt.
func attemptOrigin(req translate.Request) string {
	if req.Origin.AutoModeCheck {
		return "auto_check"
	}
	switch strings.ToLower(strings.TrimSpace(req.Origin.Class)) {
	case "auxiliary":
		return "auxiliary"
	case "compaction":
		return "compaction"
	case "side_reply":
		return "auxiliary"
	case "workflow", "subagent":
		return strings.ToLower(strings.TrimSpace(req.Origin.Class))
	case "":
		return "main"
	default:
		return strings.ToLower(strings.TrimSpace(req.Origin.Class))
	}
}

func modelOrUnknown(model string) string {
	if strings.TrimSpace(model) == "" {
		return protocol.Unknown
	}
	return strings.TrimSpace(model)
}

func effortOrUnknown(effort string) string {
	if strings.TrimSpace(effort) == "" {
		return protocol.Unknown
	}
	return strings.ToLower(strings.TrimSpace(effort))
}

// modelEvidenceSourceFor names the evidence backing the sent model selection on
// a direct provider request (the provider HTTP request itself; no session ack).
func modelEvidenceSourceFor(sentModel string) string {
	if strings.TrimSpace(sentModel) == "" || strings.TrimSpace(sentModel) == protocol.Unknown {
		return "none"
	}
	return "provider_request"
}

// effortEvidenceSourceFor names the evidence backing the effort sent on a
// direct provider request. "default" means no thinking configuration was sent.
func effortEvidenceSourceFor(sentEffort string) string {
	switch strings.ToLower(strings.TrimSpace(sentEffort)) {
	case "", protocol.Unknown, "default":
		return "none"
	default:
		return "provider_request"
	}
}

// genaiUsageRecord converts a genai usage snapshot into a redacted protocol
// usage record. meta == nil produces an explicit unknown record rather than
// silently counting the attempt as free.
func genaiUsageRecord(meta *genai.GenerateContentResponseUsageMetadata, source string) *protocol.UsageRecord {
	if meta == nil {
		return protocol.NormalizeUsage(0, 0, 0, false, false, false, protocol.Unknown)
	}
	// genai reports PromptTokenCount including cached content, while
	// CandidatesTokenCount omits thoughts. Output counts both.
	hasPrompt := meta.PromptTokenCount > 0 || meta.CachedContentTokenCount > 0
	hasOutput := meta.CandidatesTokenCount > 0 || meta.ThoughtsTokenCount > 0
	hasCached := meta.CachedContentTokenCount > 0
	if source == "" {
		source = protocol.Unknown
		if hasPrompt || hasOutput {
			source = "upstream"
		}
	}
	return protocol.NormalizeUsage(
		int64(meta.PromptTokenCount),
		int64(meta.CandidatesTokenCount)+int64(meta.ThoughtsTokenCount),
		int64(meta.CachedContentTokenCount),
		hasPrompt, hasOutput, hasCached, source,
	)
}

func genaiUsageFromUsageMetadata(meta *genai.GenerateContentResponseUsageMetadata, source string) *protocol.UsageRecord {
	return genaiUsageRecord(meta, source)
}

// genaiTermination maps a finish reason to a short terminal label for traces.
func genaiTermination(reason genai.FinishReason) string {
	switch reason {
	case "":
		return ""
	case genai.FinishReasonStop:
		return "stop"
	case genai.FinishReasonMaxTokens, genai.FinishReasonContinuation:
		return "max_tokens"
	case genai.FinishReasonSafety, genai.FinishReasonRecitation, genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent, genai.FinishReasonSPII, genai.FinishReasonLanguage,
		genai.FinishReasonImageSafety, genai.FinishReasonImageProhibitedContent, genai.FinishReasonImageRecitation,
		genai.FinishReasonModelArmor:
		return "refusal"
	default:
		return strings.ToLower(string(reason))
	}
}

func genaiResponseTermination(resp *genai.GenerateContentResponse) string {
	if resp == nil {
		return ""
	}
	if len(resp.Candidates) > 0 && resp.Candidates[0] != nil {
		if r := genaiTermination(resp.Candidates[0].FinishReason); r != "" {
			return r
		}
	}
	if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
		return "refusal"
	}
	return ""
}

// classifyAttemptError gives a stable reason code for a failed provider call.
func classifyAttemptError(err error) string {
	if err == nil {
		return ""
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.ReasonCode
	}
	var up *translate.UpstreamError
	if errors.As(err, &up) {
		lower := strings.ToLower(up.Reason)
		switch {
		case strings.Contains(lower, "empty stream"), strings.Contains(lower, "finish reason"), strings.Contains(lower, "no candidates"):
			return protocol.ReasonMissingTerminal
		case strings.Contains(lower, "refus"), strings.Contains(lower, "safety"):
			return protocol.ReasonUpstreamRefused
		case strings.Contains(lower, "cancel"):
			return protocol.ReasonUpstreamCancelled
		case strings.Contains(lower, "truncat"):
			return protocol.ReasonUpstreamTruncated
		}
		return protocol.ReasonUpstreamError
	}
	var rate *translate.RateLimitError
	if errors.As(err, &rate) {
		return protocol.ReasonRateLimited
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code == 429 {
			return protocol.ReasonRateLimited
		}
		return protocol.ReasonUpstreamError
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "cancel"):
		return protocol.ReasonUpstreamCancelled
	case strings.Contains(lower, "deadline"), strings.Contains(lower, "timeout"):
		return protocol.ReasonTimeout
	case strings.Contains(lower, "429"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "resource_exhausted"):
		return protocol.ReasonRateLimited
	}
	return protocol.ReasonUpstreamError
}

// recordProviderAttempt appends an attempt to req.Trace and returns its ID and
// an updater that fills model/effort/usage/termination evidence as it arrives.
func recordProviderAttempt(req translate.Request, backend, purpose, purposeTrigger, repairType string, sentModel, sentEffort string, extra ...func(*protocol.AttemptRecord)) (string, func(func(*protocol.AttemptRecord))) {
	if req.Trace == nil {
		return "", func(func(*protocol.AttemptRecord)) {}
	}
	if purpose == "" {
		purpose = tracePurpose(req)
	}
	if sentEffort == "" {
		sentEffort = protocol.Unknown
	}
	record := protocol.AttemptRecord{
		Purpose:              purpose,
		Trigger:              purposeTrigger,
		Origin:               attemptOrigin(req),
		Backend:              backend,
		RequestedModel:       modelOrUnknown(req.RequestedModel),
		ResolvedModel:        modelOrUnknown(sentModel),
		SentModel:            modelOrUnknown(sentModel),
		SelectionAck:         protocol.Unknown,
		ReportedModel:        protocol.Unknown,
		RequestedEffort:      effortOrUnknown(req.RequestedEffort),
		SentEffort:           effortOrUnknown(sentEffort),
		ReportedEffort:       protocol.Unknown,
		UsageSource:          protocol.Unknown,
		RepairType:           repairType,
		ModelEvidenceSource:  modelEvidenceSourceFor(sentModel),
		EffortEvidenceSource: effortEvidenceSourceFor(sentEffort),
	}
	for _, fn := range extra {
		if fn != nil {
			fn(&record)
		}
	}
	id := req.Trace.AddAttempt(record)
	return id, func(fn func(*protocol.AttemptRecord)) {
		req.Trace.UpdateAttempt(id, fn)
	}
}

// modelMismatchDiagnostic returns a diagnostic when upstream reported a model
// that differs from the selected/sent model; empty strings mean no evidence.
func modelMismatchDiagnostic(selected, reported string) *protocol.Diagnostic {
	selected = strings.TrimSpace(selected)
	reported = strings.TrimSpace(reported)
	if reported == "" || selected == "" || reported == protocol.Unknown || selected == protocol.Unknown || reported == selected {
		return nil
	}
	message := "upstream reported model " + reported + " but the selected/sent model was " + selected
	return &protocol.Diagnostic{Code: protocol.ReasonModelMismatch, Stage: protocol.StageUpstream, Message: message, Severity: "warning", ReasonCode: protocol.ReasonModelMismatch}
}

// parseRejectTTL parses NEOSWITCH_THINKING_REJECT_TTL; empty or invalid uses def.
func parseRejectTTL(raw string, def time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return def
	}
	return d
}

// finishUsageSummary returns source "upstream" if any chunk carried usage.
func usageSourceFor(metaPresent bool) string {
	if metaPresent {
		return "upstream"
	}
	return protocol.Unknown
}
