// Package protocol holds the mode, traceability, diagnostics and reliability
// primitives shared by the HTTP server, the translation layer and providers.
// It deliberately contains no prompt, tool argument or raw model output: turn
// records are redacted metadata only.
package protocol

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"time"
)

// Mode selects how strictly the proxy enforces protocol guarantees.
// Compatibility mode keeps the historical client contract and reports every
// degradation as a readable diagnostic. Strict mode refuses to start a turn
// when a required guarantee cannot be provided.
type Mode string

const (
	ModeCompat Mode = "compat"
	ModeStrict Mode = "strict"

	// PolicyRev identifies the semantics implemented by this build. It is part
	// of the turn and session match keys so a policy change starts fresh state.
	PolicyRev = "protocol-v1"

	ModeHeader            = "X-NeoSwitch-Mode"
	TraceHeader           = "X-NeoSwitch-Turn-Id"
	RequestHeader         = "X-NeoSwitch-Request-Id"
	DiagnosticsHeader     = "X-NeoSwitch-Diagnostics"
	ReasonHeader          = "X-NeoSwitch-Reason-Code"
	StageHeader           = "X-NeoSwitch-Stage"
	RetryableHeader       = "X-NeoSwitch-Retryable"
	TaskHeader            = "X-NeoSwitch-Task-Id"
	RequiredHeader        = "X-NeoSwitch-Required-Constraints"
	ApprovalsHeader       = "X-NeoSwitch-Approvals"
	ModeEnv               = "NEOSWITCH_PROTOCOL_MODE"
	ApprovalsEnv          = "NEOSWITCH_STRICT_APPROVALS"
	TraceDirEnv           = "NEOSWITCH_TRACE_DIR"
	AuxiliaryEnv          = "NEOSWITCH_AUXILIARY_PURPOSES"
	AuxiliaryModelsEnv    = "NEOSWITCH_AUXILIARY_MODELS"
	AuxiliaryFallbacksEnv = "NEOSWITCH_AUXILIARY_FALLBACKS"
	TurnByteBudgetEnv     = "NEOSWITCH_TURN_BYTE_BUDGET"
	GlobalByteBudgetEnv   = "NEOSWITCH_GLOBAL_BYTE_BUDGET"
	ReplayPickupEnv       = "NEOSWITCH_RETRY_PICKUP"
)

// DefaultTurnReplayGrace is how long a completed logical turn record remains
// joinable by a same-key retry/refetch. It matches the provider replay pickup
// window so HTTP traceability and provider answer reuse expire together.
const DefaultTurnReplayGrace = 2 * time.Minute

// TurnReplayGrace returns the configured replay pickup window. Values
// 0/false/no/off disable cross-request replay sharing; malformed values fall
// back to the default.
func TurnReplayGrace() time.Duration {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ReplayPickupEnv))) {
	case "0", "false", "no", "off":
		return 0
	case "":
		return DefaultTurnReplayGrace
	}
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv(ReplayPickupEnv))); err == nil && d >= 0 {
		return d
	}
	return DefaultTurnReplayGrace
}

var ErrInvalidMode = errors.New("invalid protocol mode")

// ParseMode accepts compat/strict; an empty value means compat.
func ParseMode(raw string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "compat", "compatible":
		return ModeCompat, true
	case "strict":
		return ModeStrict, true
	default:
		return "", false
	}
}

// ResolveMode implements the explicit pre-turn selection: a per-request
// X-NeoSwitch-Mode header overrides the daemon-wide NEOSWITCH_PROTOCOL_MODE
// setting. Unknown values are rejected rather than silently treated as compat.
func ResolveMode(header string) (Mode, error) {
	raw := strings.TrimSpace(header)
	if raw == "" {
		raw = os.Getenv(ModeEnv)
	}
	mode, ok := ParseMode(raw)
	if !ok {
		return "", ErrInvalidMode
	}
	return mode, nil
}

// Approvals records degradations a strict-mode workflow has explicitly allowed
// before starting a turn. It never weakens validation of required constraints.
type Approvals struct {
	Effort map[string]bool
}

// ParseApprovals parses comma-separated approval tokens such as "effort:max".
func ParseApprovals(raw string) Approvals {
	a := Approvals{Effort: map[string]bool{}}
	for _, token := range strings.Split(raw, ",") {
		token = strings.ToLower(strings.TrimSpace(token))
		if token == "" {
			continue
		}
		if effort, ok := strings.CutPrefix(token, "effort:"); ok && effort != "" {
			a.Effort[effort] = true
		}
	}
	return a
}

// ResolveApprovals merges daemon-wide approvals with per-request ones.
func ResolveApprovals(header string) Approvals {
	a := ParseApprovals(os.Getenv(ApprovalsEnv))
	extra := ParseApprovals(header)
	for effort := range extra.Effort {
		a.Effort[effort] = true
	}
	return a
}

// AllowsEffort reports whether an approximate effort mapping was approved.
func (a Approvals) AllowsEffort(requested string) bool {
	return a.Effort[strings.ToLower(strings.TrimSpace(requested))]
}

// ApproximateEffort reports whether the requested effort maps onto an upstream
// level only approximately. It returns the canonical mapping name and reason.
func ApproximateEffort(requested string, fromBudget bool) (string, bool) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if fromBudget {
		if requested == "" {
			requested = "budget_tokens"
		}
		return requested, true
	}
	if requested == "max" {
		return "max", true
	}
	return requested, false
}

// NewID returns a short, local, non-secret identifier with prefix.
func NewID(prefix string) string {
	return prefix + "_" + strings.ToLower(rand.Text())
}

// Digest returns a redacted stable digest of bytes for repair evidence.
func Digest(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:16])
}

// ---- reason codes and stages ----

const (
	StageRequest     = "request"
	StageTranslate   = "translate"
	StageValidation  = "validation"
	StageUpstream    = "upstream"
	StageStream      = "stream"
	StageDelivery    = "delivery"
	StageAuxiliary   = "auxiliary"
	StageConfig      = "config"
	StageTool        = "tool"
	StageTermination = "termination"
)

const (
	ReasonInvalidRequest            = "invalid_request"
	ReasonInvalidMode               = "invalid_protocol_mode"
	ReasonMissingEffort             = "missing_effort"
	ReasonUnknownEffort             = "unknown_effort"
	ReasonEffortUnavailable         = "effort_unavailable"
	ReasonEffortApproximationDenied = "effort_approximation_unapproved"
	ReasonModelUnavailable          = "model_unavailable"
	ReasonModelMismatch             = "model_mismatch"
	ReasonUnsupportedConstraint     = "unsupported_constraint"
	ReasonConstraintUnavailable     = "constraint_unavailable"
	ReasonDuplicateToolDefinition   = "duplicate_tool_definition"
	ReasonDuplicateToolUseID        = "duplicate_tool_use_id"
	ReasonUnknownToolResult         = "unknown_tool_result"
	ReasonConflictingToolResult     = "conflicting_tool_result"
	ReasonToolNotOffered            = "tool_not_offered"
	ReasonToolChoiceViolation       = "tool_choice_violation"
	ReasonToolChoiceTargetMissing   = "tool_choice_target_missing"
	ReasonToolBatchRejected         = "tool_batch_rejected"
	ReasonToolBatchIncomplete       = "tool_batch_incomplete"
	ReasonStreamedTextConflict      = "streamed_text_conflict"
	ReasonAttachmentUnsupported     = "attachment_unsupported"
	ReasonSegmentRejected           = "context_segment_rejected"
	ReasonSegmentTruncated          = "context_segment_truncated"
	ReasonMissingTerminal           = "missing_terminal"
	ReasonUpstreamError             = "upstream_error"
	ReasonUpstreamRefused           = "upstream_refused"
	ReasonUpstreamTruncated         = "upstream_truncated"
	ReasonUpstreamCancelled         = "upstream_cancelled"
	ReasonRateLimited               = "rate_limited"
	ReasonTimeout                   = "timeout"
	ReasonExecutionUnknown          = "execution_status_pending_verification"
	ReasonBudgetExceeded            = "context_budget_exceeded"
	ReasonAuxiliaryUnavailable      = "auxiliary_unavailable"
	ReasonSafeguardUnavailable      = "safeguard_unavailable"
	ReasonEffortDegraded            = "effort_degraded"
	ReasonDuplicateToolCall         = "duplicate_tool_call"
	ReasonMultipleEnvelopes         = "multiple_tool_envelopes"
	ReasonTrailingContent           = "unexplained_trailing_content"
	ReasonParamRepairDenied         = "param_repair_denied"
	ReasonEmptyAnswer               = "empty_answer"
	ReasonAuxiliaryFailure          = "auxiliary_failure"
	ReasonAuxiliaryPolicyDenied     = "auxiliary_policy_denied"
	ReasonAuditRecordUnavailable    = "trace_unavailable"
)

// Error is a protocol failure with a stable reason code, stage and retryability.
// HTTP/SSE mapping happens at the server boundary.
type Error struct {
	ReasonCode string
	Stage      string
	Retryable  bool
	Status     int
	Type       string
	Message    string
	Cause      error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Errorf builds a protocol error with a stable code and stage.
func Errorf(code, stage string, retryable bool, status int, typ, message string) *Error {
	if stage == "" {
		stage = StageRequest
	}
	if typ == "" {
		typ = "api_error"
	}
	return &Error{ReasonCode: code, Stage: stage, Retryable: retryable, Status: status, Type: typ, Message: message}
}
