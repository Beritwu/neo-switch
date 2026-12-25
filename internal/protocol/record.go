package protocol

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Unknown is the redacted value used whenever upstream evidence is absent.
const Unknown = "unknown"

// Diagnostic is a caller-visible explanation of an omission, inference,
// degradation or partial result. It never contains prompts or tool arguments.
type Diagnostic struct {
	Code       string `json:"code"`
	Stage      string `json:"stage"`
	Message    string `json:"message"`
	Severity   string `json:"severity,omitempty"`
	ReasonCode string `json:"reason_code,omitempty"`
	Retryable  *bool  `json:"retryable,omitempty"`
}

// RequestRecord is one HTTP request observed for a logical turn.
type RequestRecord struct {
	RequestID      string `json:"request_id"`
	RequestedModel string `json:"requested_model"`
	Mode           Mode   `json:"mode"`
	Stream         bool   `json:"stream,omitempty"`
	Purpose        string `json:"purpose,omitempty"`
}

// UsageRecord is one upstream attempt's token accounting. Pointer fields are
// nil when the upstream did not report them; counts are never negative.
type UsageRecord struct {
	// InputTokens is the whole prompt/context size reported by upstream,
	// including cached tokens. UncachedInputTokens is the newly consumed input.
	InputTokens          *int64   `json:"input_tokens"`
	UncachedInputTokens  *int64   `json:"uncached_input_tokens,omitempty"`
	OutputTokens         *int64   `json:"output_tokens"`
	CacheReadTokens      *int64   `json:"cache_read_tokens"`
	ContextTokens        *int64   `json:"context_tokens,omitempty"`
	NewConsumptionTokens *int64   `json:"new_consumption_tokens,omitempty"`
	Source               string   `json:"source"` // upstream | estimate | unknown
	MissingFields        []string `json:"missing_fields,omitempty"`
	Anomalies            []string `json:"anomalies,omitempty"`
}

// AttemptRecord traces one upstream model call. Requested, resolved, sent and
// reported model/effort are kept separate and use Unknown when unsupported.
type AttemptRecord struct {
	AttemptID       string       `json:"attempt_id"`
	ParentAttemptID string       `json:"parent_attempt_id,omitempty"`
	Trigger         string       `json:"trigger,omitempty"`
	Purpose         string       `json:"purpose"`
	Origin          string       `json:"origin,omitempty"`
	Backend         string       `json:"backend,omitempty"`
	Segment         int          `json:"segment,omitempty"`
	Segments        int          `json:"segments,omitempty"`
	Generation      int          `json:"generation,omitempty"`
	RequestedModel  string       `json:"requested_model"`
	ResolvedModel   string       `json:"resolved_model"`
	SentModel       string       `json:"sent_model"`
	SelectionAck    string       `json:"selection_ack"`
	ReportedModel   string       `json:"reported_model"`
	RequestedEffort string       `json:"requested_effort"`
	SentEffort      string       `json:"sent_effort"`
	ReportedEffort  string       `json:"reported_effort"`
	UsageSource     string       `json:"usage_source"`
	Termination     string       `json:"termination,omitempty"`
	ReasonCode      string       `json:"reason_code,omitempty"`
	RepairType      string       `json:"repair_type,omitempty"`
	BeforeDigest    string       `json:"before_digest,omitempty"`
	AfterDigest     string       `json:"after_digest,omitempty"`
	Usage           *UsageRecord `json:"usage,omitempty"`
	// HistoryReuse records which history segment a provider reused (exact,
	// branch, fork, compaction) and its redacted digest/count, when applicable.
	HistoryReuse string `json:"history_reuse,omitempty"`
	HistoryRef   string `json:"history_ref,omitempty"`
	// Evidence sources say where model/effort evidence came from (for example
	// acp_session_config, upstream_usage, client_request, none).
	ModelEvidenceSource  string `json:"model_evidence_source,omitempty"`
	EffortEvidenceSource string `json:"effort_evidence_source,omitempty"`
}

// ActionRecord correlates a generated tool action to delivery and result
// without retaining raw upstream tool IDs or file contents.
type ActionRecord struct {
	Ref      string `json:"ref"`
	Origin   string `json:"origin"`
	Delivery string `json:"delivery"` // pending | withheld | delivered | rejected
	Result   string `json:"result"`   // unknown | pending | ok | error
	Kind     string `json:"kind,omitempty"`
}

// ToolLinkRecord maps one tool call/result pair seen in a request without
// retaining raw tool IDs: client_ref, internal_ref and upstream_ref are stable
// redacted references. Result is pending until a matching receipt arrives; an
// exact duplicate receipt counts once and a missing receipt never becomes ok.
type ToolLinkRecord struct {
	ClientRef   string `json:"client_ref"`
	InternalRef string `json:"internal_ref"`
	UpstreamRef string `json:"upstream_ref,omitempty"`
	Result      string `json:"result"` // pending | ok | error
	Tool        string `json:"tool,omitempty"`
}

// UsageTotals is the aggregate for a turn. When any attempt has unknown usage,
// Complete is false and only known actual usage is included; estimates are
// reported separately and never added to actual snapshots.
type UsageTotals struct {
	Attempts          int   `json:"attempts"`
	UpstreamAttempts  int   `json:"upstream_attempts"`
	ActualAttempts    int   `json:"actual_attempts"`
	EstimatedAttempts int   `json:"estimated_attempts"`
	UnknownAttempts   int   `json:"unknown_attempts"`
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CacheReadTokens   int64 `json:"cache_read_tokens"`
	ContextTokens     int64 `json:"context_tokens"`
	NewConsumption    int64 `json:"new_consumption_tokens"`
	Complete          bool  `json:"complete"`
}

// InputBlockRecord maps one outbound input block (message or context block) to
// a stable reference and its ownership/order before generation starts.
type InputBlockRecord struct {
	Order          int      `json:"order"`
	Ref            string   `json:"ref"`
	Role           string   `json:"role,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	Parts          int      `json:"parts,omitempty"`
	ToolRefs       []string `json:"tool_refs,omitempty"`
	AttachmentRefs []string `json:"attachment_refs,omitempty"`
	Disposition    string   `json:"disposition,omitempty"` // sent | history_reused | omitted | not_sent
}

// AttachmentRecord accounts for one inline attachment in the request. Omitted
// attachments are never counted as delivered.
type AttachmentRecord struct {
	Index       int    `json:"index"`
	Ref         string `json:"ref"`
	Name        string `json:"name,omitempty"`
	MIMEType    string `json:"mime_type"`
	SizeBytes   int    `json:"size_bytes"`
	Ownership   string `json:"ownership,omitempty"`
	Disposition string `json:"disposition"` // delivered | omitted | history_reused | planned | not_delivered | rejected
	Reason      string `json:"reason,omitempty"`
	Segment     int    `json:"segment,omitempty"`
}

// SegmentRecord maps a conversation segment to the stable input and attachment
// references it carries, and records its protocol terminal state.
type SegmentRecord struct {
	Index          int      `json:"index"`
	Total          int      `json:"total,omitempty"`
	Refs           []string `json:"refs,omitempty"`
	AttachmentRefs []string `json:"attachment_refs,omitempty"`
	ToolRefs       []string `json:"tool_refs,omitempty"`
	Bytes          int      `json:"bytes,omitempty"`
	Terminal       string   `json:"terminal,omitempty"`
	ReasonCode     string   `json:"reason_code,omitempty"`
}

// ExternalAcceptance is populated by the external executor/workflow, not by
// the model; nil means acceptance has not been reported.
type ExternalAcceptance struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Record is the redacted, JSON-serializable trace of one logical turn.
type Record struct {
	TurnID             string              `json:"turn_id"`
	PolicyRev          string              `json:"policy_rev"`
	Mode               Mode                `json:"mode"`
	Purpose            string              `json:"purpose,omitempty"`
	SessionRef         string              `json:"session_ref,omitempty"`
	Requests           []RequestRecord     `json:"requests"`
	InputPlan          []InputBlockRecord  `json:"input_plan,omitempty"`
	Attachments        []AttachmentRecord  `json:"attachments,omitempty"`
	Segments           []SegmentRecord     `json:"segments,omitempty"`
	Attempts           []AttemptRecord     `json:"attempts"`
	Actions            []ActionRecord      `json:"actions"`
	ToolLinks          []ToolLinkRecord    `json:"tool_links,omitempty"`
	Diagnostics        []Diagnostic        `json:"diagnostics,omitempty"`
	Usage              UsageTotals         `json:"usage"`
	Budget             *BudgetSnapshot     `json:"budget,omitempty"`
	ExternalAcceptance *ExternalAcceptance `json:"external_acceptance"`
	CreatedAt          string              `json:"created_at"`
	UpdatedAt          string              `json:"updated_at"`
}

// Turn is the concurrent-safe in-memory trace collector for one request/turn.
type Turn struct {
	mu                 sync.Mutex
	turnID             string
	requestID          string
	policyRev          string
	mode               Mode
	purpose            string
	sessionRef         string
	requests           []RequestRecord
	inputPlan          []InputBlockRecord
	attachments        []AttachmentRecord
	segments           []SegmentRecord
	attempts           []AttemptRecord
	actions            []ActionRecord
	toolLinks          []ToolLinkRecord
	diagnostics        []Diagnostic
	nextAttempt        int
	nextAction         int
	externalAcceptance *ExternalAcceptance
	budget             *TurnBudget
	effort             string
	createdAt          time.Time
}

// NewTurn starts a trace collector. requestedModel is the client alias; it is
// intentionally not treated as the model that actually answered.
func NewTurn(mode Mode, policyRev, requestedModel, effort, purpose string) *Turn {
	now := time.Now().UTC()
	if mode == "" {
		mode = ModeCompat
	}
	if policyRev == "" {
		policyRev = PolicyRev
	}
	if strings.TrimSpace(requestedModel) == "" {
		requestedModel = Unknown
	}
	t := &Turn{
		turnID:    NewID("turn"),
		policyRev: policyRev,
		mode:      mode,
		purpose:   normalizePurpose(purpose),
		effort:    strings.ToLower(strings.TrimSpace(effort)),
		createdAt: now,
	}
	t.requests = append(t.requests, RequestRecord{
		RequestID:      NewID("req"),
		RequestedModel: requestedModel,
		Mode:           mode,
		Purpose:        t.purpose,
	})
	return t
}

func normalizePurpose(purpose string) string {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case "", "main":
		return "main"
	case "background", "auxiliary", "summary", "title", "auto_check", "search", "param_repair", "safeguard", "replay":
		return strings.ToLower(strings.TrimSpace(purpose))
	default:
		return strings.ToLower(strings.TrimSpace(purpose))
	}
}

// ID returns the local turn identifier used in X-NeoSwitch-Turn-Id.
func (t *Turn) ID() string {
	if t == nil {
		return ""
	}
	return t.turnID
}

// Policy returns the fixed policy revision of this turn.
func (t *Turn) Policy() string {
	if t == nil {
		return PolicyRev
	}
	return t.policyRev
}

// Mode returns the fixed mode of this turn.
func (t *Turn) Mode() Mode {
	if t == nil {
		return ModeCompat
	}
	return t.mode
}

// RequestID returns the first HTTP request's local ID.
func (t *Turn) RequestID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.requests) == 0 {
		return ""
	}
	return t.requests[0].RequestID
}

// Purpose returns the logical purpose of the turn (main, background, ...).
func (t *Turn) Purpose() string {
	if t == nil || t.purpose == "" {
		return "main"
	}
	return t.purpose
}

// RequestedEffort returns the effort label named by the initial request.
func (t *Turn) RequestedEffort() string {
	if t == nil {
		return ""
	}
	return t.effort
}

// RequestedModel returns the client-visible model alias of the initial request.
func (t *Turn) RequestedModel() string {
	if t == nil {
		return Unknown
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.requests) == 0 || strings.TrimSpace(t.requests[0].RequestedModel) == "" {
		return Unknown
	}
	return t.requests[0].RequestedModel
}

// SetBudget attaches the turn's byte budget so snapshots expose retained,
// peak and release reasons.
func (t *Turn) SetBudget(b *TurnBudget) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.budget = b
}

// SetInputPlan records the pre-generation mapping of input blocks and
// attachments. It replaces any previous plan.
func (t *Turn) SetInputPlan(blocks []InputBlockRecord, attachments []AttachmentRecord) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inputPlan = append([]InputBlockRecord(nil), blocks...)
	t.attachments = append([]AttachmentRecord(nil), attachments...)
}

// SetSegments records the segment plan and its input/attachment ownership.
func (t *Turn) SetSegments(segments []SegmentRecord) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.segments = make([]SegmentRecord, len(segments))
	for i, s := range segments {
		t.segments[i] = s
		t.segments[i].Refs = append([]string(nil), s.Refs...)
		t.segments[i].AttachmentRefs = append([]string(nil), s.AttachmentRefs...)
		t.segments[i].ToolRefs = append([]string(nil), s.ToolRefs...)
	}
}

// UpdateSegment records the terminal state or reason code of one segment.
func (t *Turn) UpdateSegment(index int, terminal, reason string) {
	if t == nil || index <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.segments {
		if t.segments[i].Index == index {
			if terminal != "" {
				t.segments[i].Terminal = terminal
			}
			if reason != "" {
				t.segments[i].ReasonCode = reason
			}
			return
		}
	}
}

// SetPurpose updates the turn purpose before any attempt is recorded.
func (t *Turn) SetPurpose(purpose string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.purpose = normalizePurpose(purpose)
	if len(t.requests) > 0 {
		t.requests[0].Purpose = t.purpose
	}
}

// SetStream marks the first request as streamed.
func (t *Turn) SetStream(stream bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.requests) > 0 {
		t.requests[0].Stream = stream
	}
}

// SetSessionRef stores a hash of the client session ID, never the raw header.
func (t *Turn) SetSessionRef(session string) {
	if t == nil || strings.TrimSpace(session) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessionRef = "session_" + Digest(session)[:16]
}

// AddRequest records a retry/re-fetch attaching to the same logical turn.
func (t *Turn) AddRequest(requestedModel string, stream bool, purpose string) string {
	if t == nil {
		return ""
	}
	if strings.TrimSpace(requestedModel) == "" {
		requestedModel = Unknown
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	id := NewID("req")
	t.requests = append(t.requests, RequestRecord{RequestID: id, RequestedModel: requestedModel, Mode: t.mode, Stream: stream, Purpose: normalizePurpose(purpose)})
	return id
}

// AddAttempt appends an attempt and returns its local attempt ID. Empty
// model/effort evidence is normalized to Unknown.
func (t *Turn) AddAttempt(a AttemptRecord) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextAttempt++
	if a.AttemptID == "" {
		a.AttemptID = fmt.Sprintf("A%d", t.nextAttempt)
	}
	a.Purpose = normalizePurpose(a.Purpose)
	if a.Purpose == "" {
		a.Purpose = "main"
	}
	fillUnknown := func(s *string) {
		if strings.TrimSpace(*s) == "" {
			*s = Unknown
		}
	}
	fillUnknown(&a.RequestedModel)
	fillUnknown(&a.ResolvedModel)
	fillUnknown(&a.SentModel)
	fillUnknown(&a.SelectionAck)
	fillUnknown(&a.ReportedModel)
	fillUnknown(&a.RequestedEffort)
	fillUnknown(&a.SentEffort)
	fillUnknown(&a.ReportedEffort)
	if a.UsageSource == "" {
		a.UsageSource = Unknown
	}
	a.Usage = normalizeUsage(a.Usage)
	t.attempts = append(t.attempts, a)
	return a.AttemptID
}

// UpdateAttempt mutates an existing attempt by local ID.
func (t *Turn) UpdateAttempt(id string, fn func(*AttemptRecord)) {
	if t == nil || id == "" || fn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.attempts {
		if t.attempts[i].AttemptID == id {
			fn(&t.attempts[i])
			if t.attempts[i].UsageSource == "" {
				t.attempts[i].UsageSource = Unknown
			}
			t.attempts[i].Usage = normalizeUsage(t.attempts[i].Usage)
			return
		}
	}
}

// RecordRepair records a deterministic local format repair with digests only;
// raw before/after content is intentionally never stored. It is not an upstream
// model call and is excluded from upstream attempt usage totals.
func (t *Turn) RecordRepair(parentAttemptID, trigger, repairType, before, after string) {
	if t == nil {
		return
	}
	t.AddAttempt(AttemptRecord{
		ParentAttemptID: parentAttemptID,
		Trigger:         trigger,
		Purpose:         "param_repair",
		Origin:          "local",
		Backend:         "local",
		RepairType:      repairType,
		BeforeDigest:    Digest(before),
		AfterDigest:     Digest(after),
		UsageSource:     "not_applicable",
	})
}

// AddDiagnostic attaches a deduplicated, readable diagnostic.
func (t *Turn) AddDiagnostic(d Diagnostic) {
	if t == nil || strings.TrimSpace(d.Message) == "" {
		return
	}
	if d.Stage == "" {
		d.Stage = StageRequest
	}
	if d.Severity == "" {
		d.Severity = "warning"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, existing := range t.diagnostics {
		if existing.Code == d.Code && existing.Message == d.Message {
			return
		}
	}
	t.diagnostics = append(t.diagnostics, d)
}

// AddAction registers a tool action reference for delivery/result correlation.
func (t *Turn) AddAction(a ActionRecord) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextAction++
	if a.Ref == "" {
		a.Ref = fmt.Sprintf("C%d", t.nextAction)
	}
	if a.Origin == "" {
		a.Origin = Unknown
	}
	if a.Delivery == "" {
		a.Delivery = "pending"
	}
	if a.Result == "" {
		a.Result = "unknown"
	}
	t.actions = append(t.actions, a)
	return a.Ref
}

// UpdateAction mutates an action record by ref.
func (t *Turn) UpdateAction(ref string, fn func(*ActionRecord)) {
	if t == nil || ref == "" || fn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.actions {
		if t.actions[i].Ref == ref {
			fn(&t.actions[i])
			return
		}
	}
}

// SetToolLinks replaces the redacted tool call/result mapping table.
func (t *Turn) SetToolLinks(links []ToolLinkRecord) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toolLinks = append([]ToolLinkRecord(nil), links...)
}

// AddToolLinks appends mapping records that are not already present (matched by
// client/internal reference and tool name), so retries sharing a logical turn
// do not duplicate links for the same generated tool call.
func (t *Turn) AddToolLinks(links ...ToolLinkRecord) {
	if t == nil || len(links) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, link := range links {
		duplicate := false
		for _, existing := range t.toolLinks {
			if existing.ClientRef == link.ClientRef && existing.InternalRef == link.InternalRef && existing.Tool == link.Tool {
				duplicate = true
				break
			}
		}
		if !duplicate {
			t.toolLinks = append(t.toolLinks, link)
		}
	}
}

// Diagnostics returns a copy of the diagnostics collected so far.
func (t *Turn) Diagnostics() []Diagnostic {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Diagnostic(nil), t.diagnostics...)
}

// Snapshot returns a deep-enough copy of the redacted record.
func (t *Turn) Snapshot() Record {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if t == nil {
		return Record{PolicyRev: PolicyRev, Requests: []RequestRecord{}, Attempts: []AttemptRecord{}, Actions: []ActionRecord{}, CreatedAt: now, UpdatedAt: now}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := Record{
		TurnID:      t.turnID,
		PolicyRev:   t.policyRev,
		Mode:        t.mode,
		Purpose:     t.purpose,
		SessionRef:  t.sessionRef,
		Requests:    append([]RequestRecord(nil), t.requests...),
		InputPlan:   append([]InputBlockRecord(nil), t.inputPlan...),
		Attachments: append([]AttachmentRecord(nil), t.attachments...),
		Segments:    append([]SegmentRecord(nil), t.segments...),
		Attempts:    append([]AttemptRecord(nil), t.attempts...),
		Actions:     append([]ActionRecord(nil), t.actions...),
		ToolLinks:   append([]ToolLinkRecord(nil), t.toolLinks...),
		Diagnostics: append([]Diagnostic(nil), t.diagnostics...),
		CreatedAt:   t.createdAt.Format(time.RFC3339Nano),
		UpdatedAt:   now,
	}
	if t.budget != nil {
		snap := t.budget.Snapshot()
		rec.Budget = &snap
	}
	if t.externalAcceptance != nil {
		accepted := *t.externalAcceptance
		rec.ExternalAcceptance = &accepted
	}
	if rec.Requests == nil {
		rec.Requests = []RequestRecord{}
	}
	if rec.Attempts == nil {
		rec.Attempts = []AttemptRecord{}
	}
	if rec.Actions == nil {
		rec.Actions = []ActionRecord{}
	}
	rec.Usage = SummarizeUsage(rec.Attempts)
	return rec
}

func normalizeUsage(u *UsageRecord) *UsageRecord {
	if u == nil {
		return nil
	}
	copied := *u
	if copied.Source == "" {
		copied.Source = Unknown
	}
	clamp := func(v *int64) *int64 {
		if v == nil {
			return nil
		}
		if *v < 0 {
			z := int64(0)
			copied.Anomalies = appendUnique(copied.Anomalies, "negative_count_clamped")
			return &z
		}
		return v
	}
	copied.InputTokens = clamp(copied.InputTokens)
	copied.UncachedInputTokens = clamp(copied.UncachedInputTokens)
	copied.OutputTokens = clamp(copied.OutputTokens)
	copied.CacheReadTokens = clamp(copied.CacheReadTokens)
	copied.ContextTokens = clamp(copied.ContextTokens)
	copied.NewConsumptionTokens = clamp(copied.NewConsumptionTokens)
	if copied.InputTokens == nil {
		copied.MissingFields = appendUnique(copied.MissingFields, "input_tokens")
	}
	if copied.OutputTokens == nil {
		copied.MissingFields = appendUnique(copied.MissingFields, "output_tokens")
	}
	if copied.CacheReadTokens == nil {
		copied.MissingFields = appendUnique(copied.MissingFields, "cache_read_tokens")
	}
	if copied.InputTokens == nil && copied.OutputTokens == nil {
		if copied.Source == "upstream" {
			copied.Source = Unknown
		}
	}
	sort.Strings(copied.MissingFields)
	sort.Strings(copied.Anomalies)
	return &copied
}

func appendUnique(items []string, item string) []string {
	for _, existing := range items {
		if existing == item {
			return items
		}
	}
	return append(items, item)
}

// SummarizeUsage computes the turn-wide usage from per-attempt records. An
// estimate is used only when that attempt has no actual record; it is never
// added to an actual snapshot for the same attempt. If any attempt has unknown
// usage, Complete is false and the known subtotal is returned without inventing
// a total for unknown attempts.
func SummarizeUsage(attempts []AttemptRecord) UsageTotals {
	var totals UsageTotals
	for _, a := range attempts {
		// Deterministic local repairs are recorded for audit but are not
		// upstream model calls and carry no usage.
		if a.Origin == "local" {
			continue
		}
		totals.Attempts++
		if a.Purpose == "replay" || a.Purpose == "main" || a.Purpose == "param_repair" || a.Purpose == "auxiliary" || a.Purpose == "background" || a.Purpose == "safeguard" || a.Purpose == "auto_check" || a.Purpose == "summary" || a.Purpose == "search" || a.Purpose == "title" {
			totals.UpstreamAttempts++
		}
		if a.Usage == nil {
			totals.UnknownAttempts++
			continue
		}
		switch a.Usage.Source {
		case "upstream":
			// Input and output tokens are the core of an upstream usage
			// record. When either was not reported, the attempt is not free:
			// count it as unknown and do not fabricate a partial total by
			// treating the missing field as zero.
			if a.Usage.InputTokens == nil || a.Usage.OutputTokens == nil {
				totals.UnknownAttempts++
				continue
			}
			totals.ActualAttempts++
			addUsage(&totals, a.Usage)
		case "estimate":
			totals.EstimatedAttempts++
		default:
			totals.UnknownAttempts++
		}
	}
	totals.Complete = totals.UnknownAttempts == 0 && totals.EstimatedAttempts == 0
	return totals
}

func addUsage(totals *UsageTotals, u *UsageRecord) {
	val := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		if *p < 0 {
			return 0
		}
		return *p
	}
	totals.InputTokens += val(u.InputTokens)
	totals.OutputTokens += val(u.OutputTokens)
	totals.CacheReadTokens += val(u.CacheReadTokens)
	totals.ContextTokens += val(u.ContextTokens)
	totals.NewConsumption += val(u.NewConsumptionTokens)
}

// NormalizeUsage builds a usage record from upstream-facing values. promptTotal
// is the full context token count; cached is the cached portion of it. If cache
// exceeds prompt total, the anomaly is flagged and uncached input is clamped to
// zero instead of producing a negative count.
func NormalizeUsage(promptTotal, output, cached int64, hasPrompt, hasOutput, hasCached bool, source string) *UsageRecord {
	if source == "" {
		source = Unknown
	}
	u := &UsageRecord{Source: source}
	clampedPrompt := promptTotal
	if hasPrompt {
		p := promptTotal
		if p < 0 {
			p = 0
			clampedPrompt = 0
			u.Anomalies = appendUnique(u.Anomalies, "negative_count_clamped")
		}
		u.InputTokens = &p
		u.ContextTokens = &p
	}
	if hasOutput {
		o := output
		if o < 0 {
			o = 0
			u.Anomalies = appendUnique(u.Anomalies, "negative_count_clamped")
		}
		u.OutputTokens = &o
	}
	if hasCached {
		c := cached
		if c < 0 {
			c = 0
			u.Anomalies = appendUnique(u.Anomalies, "negative_count_clamped")
		}
		u.CacheReadTokens = &c
	}
	if hasPrompt {
		prompt := clampedPrompt
		var cachedVal int64
		if hasCached {
			cachedVal = cached
			if cachedVal < 0 {
				cachedVal = 0
			}
		}
		if cachedVal > prompt {
			u.Anomalies = appendUnique(u.Anomalies, "cache_exceeds_input")
		}
		uncached := prompt - cachedVal
		if uncached < 0 {
			uncached = 0
		}
		u.UncachedInputTokens = &uncached
		var outputVal int64
		if hasOutput {
			outputVal = output
			if outputVal < 0 {
				outputVal = 0
			}
		}
		newConsumption := uncached + outputVal
		u.NewConsumptionTokens = &newConsumption
	}
	return normalizeUsage(u)
}

// DiagnosticsHeaderValue renders concise readable diagnostics for a response
// header. Percent-encoding keeps arbitrary error text out of raw header bytes.
func DiagnosticsHeaderValue(diags []Diagnostic) string {
	if len(diags) == 0 {
		return ""
	}
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		label := d.Code
		if label == "" {
			label = ReasonInvalidRequest
		}
		parts = append(parts, label+": "+sanitizeHeader(d.Message))
	}
	return strings.Join(parts, "; ")
}

func sanitizeHeader(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			continue
		case r > 0x7e:
			b.WriteString("?")
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() > 1024 {
		return b.String()[:1024] + "..."
	}
	return b.String()
}

// MarshalJSON keeps nil slices as [] so consumers never need null checks.
func (r Record) MarshalJSON() ([]byte, error) {
	type alias Record
	a := alias(r)
	if a.Requests == nil {
		a.Requests = []RequestRecord{}
	}
	if a.Attempts == nil {
		a.Attempts = []AttemptRecord{}
	}
	if a.Actions == nil {
		a.Actions = []ActionRecord{}
	}
	return json.Marshal(a)
}
