package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

const DefaultModel = "gemini-4-neon"

// defaultThinkingRejectTTL bounds how long a rejected thinking configuration
// is remembered. Expiry gives the capability evidence a refresh window.
const defaultThinkingRejectTTL = 10 * time.Minute

type thinkingRejectKey struct {
	Model           string
	Level           genai.ThinkingLevel
	IncludeThoughts bool
	Capability      string
}

// Gemini is the upstream backend. Credentials are resolved by genai from the standard environment: GEMINI_API_KEY / GOOGLE_API_KEY for the Gemini Developer API, or GOOGLE_GENAI_USE_VERTEXAI=true with GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_LOCATION and Application Default Credentials for Vertex AI.
type Gemini struct {
	client *genai.Client
	Model  string
	// thinkingLevelRejected records that Model answered a thinking level with HTTP 400, kept for diagnostics/tests. Per-request decisions use the keyed cache below so one effort rejection never poisons another level or model.
	thinkingLevelRejected atomic.Bool
	// rejectMu guards rejections, keyed by backend/model/level/thought-summary/capability version with an expiry.
	rejectMu     sync.Mutex
	rejections   map[thinkingRejectKey]time.Time
	capabilityID string
	now          func() time.Time
}

// ProtocolCapabilities declares how this direct Gemini path carries request constraints.
func (g *Gemini) ProtocolCapabilities() protocol.CapabilityTable {
	return protocol.CapabilityTable{
		protocol.ConstraintMaxTokens:        {Level: protocol.SupportNative, Note: "generationConfig.maxOutputTokens"},
		protocol.ConstraintStopSequences:    {Level: protocol.SupportNative, Note: "generationConfig.stopSequences"},
		protocol.ConstraintSampling:         {Level: protocol.SupportNative, Note: "temperature, topP and topK are forwarded"},
		protocol.ConstraintStructuredOutput: {Level: protocol.SupportUnsupported, Note: "output_config.format is not translated to a Gemini responseSchema"},
		protocol.ConstraintParallelToolUse:  {Level: protocol.SupportUnsupported, Note: "Gemini generationConfig cannot disable parallel tool calls"},
		protocol.ConstraintSearchDomains:    {Level: protocol.SupportUnsupported, Note: "the direct Gemini path does not run server-side web search"},
	}
}

// NewGeminiFromEnv builds the backend from the process environment. GEMINI_BASE_URL overrides the API host; earlier NeoSwitch versions expected the version path in it, so a trailing /v1beta or /v1 is stripped because genai appends the version itself.
func NewGeminiFromEnv(ctx context.Context) (*Gemini, error) {
	config := &genai.ClientConfig{
		// No client-level timeout: responses are streamed and long agent turns legitimately run for minutes. Each request is bounded by its context instead.
		HTTPClient: &http.Client{},
	}
	// genai >= 1.79 defaults the Developer API to v1, where some preview models are not served. NeoSwitch has always called v1beta, so keep it unless the user picks a version with GOOGLE_GENAI_API_VERSION. Vertex AI keeps genai's own default.
	if os.Getenv("GOOGLE_GENAI_API_VERSION") == "" && !usesVertex() {
		config.HTTPOptions.APIVersion = "v1beta"
	}
	if base := strings.TrimSpace(os.Getenv("GEMINI_BASE_URL")); base != "" {
		base = strings.TrimRight(base, "/")
		base = strings.TrimSuffix(strings.TrimSuffix(base, "/v1beta"), "/v1")
		config.HTTPOptions.BaseURL = base + "/"
	}
	if !usesVertex() && strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" && strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) == "" {
		return nil, fmt.Errorf("no Gemini credentials: set GEMINI_API_KEY, or GOOGLE_GENAI_USE_VERTEXAI=true with GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_LOCATION")
	}
	client, err := genai.NewClient(ctx, config)
	if err != nil {
		// genai appends a %#v dump of the ClientConfig to some errors, which can include the API key; keep only the reason.
		reason, _, _ := strings.Cut(err.Error(), " ClientConfig:")
		return nil, fmt.Errorf("configure Gemini client: %s", strings.TrimSpace(reason))
	}
	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = DefaultModel
	}
	g := &Gemini{client: client, Model: model}
	g.capabilityID = g.BackendName() + ":" + config.HTTPOptions.APIVersion
	return g, nil
}

func (g *Gemini) nowTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *Gemini) rejectionTTL() time.Duration {
	return parseRejectTTL(os.Getenv("NEOSWITCH_THINKING_REJECT_TTL"), defaultThinkingRejectTTL)
}

func (g *Gemini) rejectionKey(req translate.Request) thinkingRejectKey {
	capability := g.capabilityID
	if capability == "" {
		backend := "gemini-direct"
		if g.client != nil {
			backend = g.BackendName()
		}
		capability = backend + ":direct"
	}
	return thinkingRejectKey{Model: g.Model, Level: req.ThinkingLevel, IncludeThoughts: req.IncludeThoughts, Capability: capability}
}

// thinkingRejected reports whether the exact backend/model/level/thought/capability
// combination is still inside its rejection window.
func (g *Gemini) thinkingRejected(key thinkingRejectKey) bool {
	g.rejectMu.Lock()
	defer g.rejectMu.Unlock()
	if len(g.rejections) == 0 {
		return false
	}
	now := g.nowTime()
	ttl := g.rejectionTTL()
	for k, until := range g.rejections {
		if !now.Before(until) {
			delete(g.rejections, k)
		}
	}
	until, ok := g.rejections[key]
	if !ok {
		return false
	}
	if ttl <= 0 || !now.Before(until) {
		delete(g.rejections, key)
		return false
	}
	return true
}

func (g *Gemini) rememberRejection(key thinkingRejectKey) {
	ttl := g.rejectionTTL()
	if ttl <= 0 {
		return
	}
	g.rejectMu.Lock()
	defer g.rejectMu.Unlock()
	if g.rejections == nil {
		g.rejections = map[thinkingRejectKey]time.Time{}
	}
	g.rejections[key] = g.nowTime().Add(ttl)
}

// InvalidateThinkingRejections clears cached rejection evidence, for example
// after the user changes the model configuration. The next request probes the
// upstream capability again.
func (g *Gemini) InvalidateThinkingRejections() {
	g.rejectMu.Lock()
	clear(g.rejections)
	g.rejectMu.Unlock()
	g.thinkingLevelRejected.Store(false)
}

func (g *Gemini) effortUnavailable(req translate.Request, detail string) error {
	message := fmt.Sprintf("strict mode requested effort %q but this model rejected the thinking configuration (%s); no compatible fallback is allowed", req.RequestedEffort, detail)
	if req.Trace != nil {
		req.Trace.AddDiagnostic(protocol.Diagnostic{Code: protocol.ReasonEffortUnavailable, Stage: protocol.StageUpstream, Message: message, Severity: "error", ReasonCode: protocol.ReasonEffortUnavailable, Retryable: boolValue(false)})
	}
	return protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, http.StatusBadRequest, "invalid_request_error", message)
}

func (g *Gemini) degradedDiagnostic(req translate.Request, message string) {
	if req.Trace != nil {
		req.Trace.AddDiagnostic(protocol.Diagnostic{Code: protocol.ReasonEffortDegraded, Stage: protocol.StageUpstream, Message: message, Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded, Retryable: boolValue(false)})
	}
}

// compatEffortDiagnostic records how a compatibility-mode request's effort was
// mapped when it is not an exact native level: unknown values are dropped and
// max/budget_tokens are approximate. Strict mode was already validated before
// the provider call and never records a degradation.
func (g *Gemini) compatEffortDiagnostic(req translate.Request) {
	if req.Mode == protocol.ModeStrict || req.RequestedEffort == "" || req.Trace == nil {
		return
	}
	message := ""
	switch {
	case req.ThinkingLevel == "":
		message = fmt.Sprintf("requested effort %q is unknown to NeoSwitch and has no Gemini thinking level; the request was sent without a thinking level (compatibility mode)", req.RequestedEffort)
	case req.EffortApproximate:
		message = fmt.Sprintf("requested effort %q was mapped approximately to Gemini thinking level %q (compatibility mode)", req.RequestedEffort, strings.ToLower(string(req.ThinkingLevel)))
	}
	if message != "" {
		req.Trace.AddDiagnostic(protocol.Diagnostic{Code: protocol.ReasonEffortDegraded, Stage: protocol.StageValidation, Message: message, Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded, Retryable: boolValue(false)})
	}
}

func boolValue(v bool) *bool { return &v }

func sentEffortLabel(req translate.Request, leveled bool) string {
	if !leveled {
		return "default"
	}
	if req.ThinkingLevel != "" {
		return strings.ToLower(string(req.ThinkingLevel))
	}
	return "default"
}

func normalizeReportedModel(model string) string {
	model = strings.TrimSpace(model)
	model = strings.TrimPrefix(model, "models/")
	return model
}

// applyResponseEvidence records model reporting, termination and usage on an
// attempt, and flags a reported-model mismatch for caller-visible diagnostics.
func applyResponseEvidence(req translate.Request, selected string, update func(func(*protocol.AttemptRecord)), resp *genai.GenerateContentResponse, usage *genai.GenerateContentResponseUsageMetadata, termination string) {
	reported := ""
	if resp != nil {
		reported = normalizeReportedModel(resp.ModelVersion)
		if usage == nil {
			usage = resp.UsageMetadata
		}
		if termination == "" {
			termination = genaiResponseTermination(resp)
		}
	}
	applyResponseEvidenceValues(req, selected, update, reported, termination, usage)
}

// applyResponseEvidenceValues is the streaming-capable form of
// applyResponseEvidence: reported model and termination arrive across chunks.
func applyResponseEvidenceValues(req translate.Request, selected string, update func(func(*protocol.AttemptRecord)), reported, termination string, usage *genai.GenerateContentResponseUsageMetadata) {
	reported = normalizeReportedModel(reported)
	source := protocol.Unknown
	if usage != nil {
		source = "upstream"
	}
	recorded := genaiUsageRecord(usage, source)
	update(func(a *protocol.AttemptRecord) {
		if reported != "" {
			a.ReportedModel = reported
			if a.ModelEvidenceSource == "" || a.ModelEvidenceSource == "none" || a.ModelEvidenceSource == "provider_request" {
				a.ModelEvidenceSource = "provider_request+upstream_response"
			}
		}
		if termination != "" {
			a.Termination = termination
		}
		if recorded != nil {
			a.Usage = recorded
			if recorded.Source != "" {
				a.UsageSource = recorded.Source
			} else {
				a.UsageSource = source
			}
		}
	})
	if d := modelMismatchDiagnostic(selected, reported); d != nil && req.Trace != nil {
		req.Trace.AddDiagnostic(*d)
	}
}

func markAttemptError(update func(func(*protocol.AttemptRecord)), err error) {
	update(func(a *protocol.AttemptRecord) {
		a.Termination = "error"
		a.ReasonCode = classifyAttemptError(err)
		a.Usage = protocol.NormalizeUsage(0, 0, 0, false, false, false, protocol.Unknown)
		a.UsageSource = protocol.Unknown
	})
}

// usesVertex mirrors genai's backend selection from the environment (GOOGLE_GENAI_USE_ENTERPRISE takes precedence over GOOGLE_GENAI_USE_VERTEXAI).
func usesVertex() bool {
	truthy := func(v string) bool { v = strings.ToLower(v); return v == "1" || v == "true" }
	if v, ok := os.LookupEnv("GOOGLE_GENAI_USE_ENTERPRISE"); ok {
		return truthy(v)
	}
	return truthy(os.Getenv("GOOGLE_GENAI_USE_VERTEXAI"))
}

// BackendName describes the configured backend for diagnostics without exposing credentials.
func (g *Gemini) BackendName() string {
	if g.client.ClientConfig().Backend == genai.BackendVertexAI {
		return "Vertex AI"
	}
	return "Gemini Developer API"
}

// Generate sends the request with its thinking level. In compatibility mode a model rejection of the level is retried once without it. In strict mode a rejected or known-unavailable level fails with effort_unavailable and no fallback runs.
func (g *Gemini) Generate(ctx context.Context, req translate.Request) (*genai.GenerateContentResponse, error) {
	req = identified(req)
	strict := req.Mode == protocol.ModeStrict
	g.compatEffortDiagnostic(req)
	key := g.rejectionKey(req)
	wantThinking := req.ThinkingLevel != "" || req.IncludeThoughts
	config, leveled := req.Config, false
	if wantThinking {
		if g.thinkingRejected(key) {
			message := fmt.Sprintf("requested effort %q is marked rejected for model %s; thinking configuration was omitted", req.RequestedEffort, g.Model)
			if strict {
				return nil, g.effortUnavailable(req, "rejected earlier for this model and level")
			}
			g.degradedDiagnostic(req, message+" (compatibility mode)")
		} else {
			config, leveled = g.thinkingConfig(req)
		}
	}
	attemptID, update := recordProviderAttempt(req, g.BackendName(), "", "", "", g.Model, sentEffortLabel(req, leveled))
	_ = attemptID
	resp, err := g.client.Models.GenerateContent(ctx, g.Model, req.Contents, config)
	if err != nil {
		markAttemptError(update, err)
		if leveled && g.rejectedThinkingLevel(err, key) {
			g.rememberRejection(key)
			update(func(a *protocol.AttemptRecord) {
				a.Termination = "rejected"
				a.ReasonCode = protocol.ReasonEffortUnavailable
			})
			if strict {
				return nil, g.effortUnavailable(req, "upstream rejected the requested level")
			}
			g.degradedDiagnostic(req, fmt.Sprintf("upstream rejected effort %q; retried once without thinking configuration (compatibility mode)", req.RequestedEffort))
			_, fallbackUpdate := recordProviderAttempt(req, g.BackendName(), "", "effort_rejected", "", g.Model, "default")
			resp, err = g.client.Models.GenerateContent(ctx, g.Model, req.Contents, req.Config)
			if err != nil {
				markAttemptError(fallbackUpdate, err)
				return resp, err
			}
			applyResponseEvidence(req, g.Model, fallbackUpdate, resp, nil, "")
			return resp, nil
		}
		return resp, err
	}
	applyResponseEvidence(req, g.Model, update, resp, nil, "")
	return resp, nil
}

// Stream sends the request with its thinking level. If the model rejects the level before the first chunk, compatibility mode requests it once more without it; strict mode reports effort_unavailable. An error after a chunk was yielded is passed through, because the caller has already forwarded output.
func (g *Gemini) Stream(ctx context.Context, req translate.Request) iter.Seq2[*genai.GenerateContentResponse, error] {
	req = identified(req)
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		strict := req.Mode == protocol.ModeStrict
		g.compatEffortDiagnostic(req)
		key := g.rejectionKey(req)
		wantThinking := req.ThinkingLevel != "" || req.IncludeThoughts
		config, leveled := req.Config, false
		if wantThinking {
			if g.thinkingRejected(key) {
				message := fmt.Sprintf("requested effort %q is marked rejected for model %s; thinking configuration was omitted", req.RequestedEffort, g.Model)
				if strict {
					yield(nil, g.effortUnavailable(req, "rejected earlier for this model and level"))
					return
				}
				g.degradedDiagnostic(req, message+" (compatibility mode)")
			} else {
				config, leveled = g.thinkingConfig(req)
			}
		}
		_, update := recordProviderAttempt(req, g.BackendName(), "", "", "", g.Model, sentEffortLabel(req, leveled))
		var (
			usage       *genai.GenerateContentResponseUsageMetadata
			termination string
			reported    string
			chunks      int
		)
		for resp, err := range g.client.Models.GenerateContentStream(ctx, g.Model, req.Contents, config) {
			if err != nil {
				if leveled && chunks == 0 && g.rejectedThinkingLevel(err, key) {
					g.rememberRejection(key)
					update(func(a *protocol.AttemptRecord) {
						a.Termination = "rejected"
						a.ReasonCode = protocol.ReasonEffortUnavailable
					})
					if strict {
						yield(nil, g.effortUnavailable(req, "upstream rejected the requested level"))
						return
					}
					g.degradedDiagnostic(req, fmt.Sprintf("upstream rejected effort %q; retried once without thinking configuration (compatibility mode)", req.RequestedEffort))
					_, fallbackUpdate := recordProviderAttempt(req, g.BackendName(), "", "effort_rejected", "", g.Model, "default")
					var (
						fbUsage    *genai.GenerateContentResponseUsageMetadata
						fbTerm     string
						fbReported string
					)
					for resp2, err2 := range g.client.Models.GenerateContentStream(ctx, g.Model, req.Contents, req.Config) {
						if err2 != nil {
							markAttemptError(fallbackUpdate, err2)
							yield(nil, err2)
							return
						}
						if resp2 != nil && resp2.UsageMetadata != nil {
							fbUsage = resp2.UsageMetadata
						}
						if resp2 != nil {
							if m := normalizeReportedModel(resp2.ModelVersion); m != "" {
								fbReported = m
							}
						}
						if t := genaiResponseTermination(resp2); t != "" {
							fbTerm = t
						}
						if !yield(resp2, nil) {
							applyResponseEvidenceValues(req, g.Model, fallbackUpdate, fbReported, fbTerm, fbUsage)
							fallbackUpdate(func(a *protocol.AttemptRecord) {
								a.Termination = "cancelled"
								a.ReasonCode = protocol.ReasonUpstreamCancelled
							})
							return
						}
					}
					if strict && fbTerm == "" {
						missing := protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error", "strict mode requires an explicit upstream terminal state; the stream ended without one")
						applyResponseEvidenceValues(req, g.Model, fallbackUpdate, fbReported, "", fbUsage)
						fallbackUpdate(func(a *protocol.AttemptRecord) {
							a.Termination = "missing_terminal"
							a.ReasonCode = protocol.ReasonMissingTerminal
						})
						yield(nil, missing)
						return
					}
					applyResponseEvidenceValues(req, g.Model, fallbackUpdate, fbReported, fbTerm, fbUsage)
					return
				}
				markAttemptError(update, err)
				yield(nil, err)
				return
			}
			leveled = false
			chunks++
			if resp != nil && resp.UsageMetadata != nil {
				usage = resp.UsageMetadata
			}
			if resp != nil {
				if m := normalizeReportedModel(resp.ModelVersion); m != "" {
					reported = m
				}
			}
			if t := genaiResponseTermination(resp); t != "" {
				termination = t
			}
			if !yield(resp, nil) {
				applyResponseEvidenceValues(req, g.Model, update, reported, termination, usage)
				update(func(a *protocol.AttemptRecord) {
					a.Termination = "cancelled"
					a.ReasonCode = protocol.ReasonUpstreamCancelled
				})
				return
			}
		}
		if strict && termination == "" {
			missing := protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error", "strict mode requires an explicit upstream terminal state; the stream ended without one")
			update(func(a *protocol.AttemptRecord) {
				a.Termination = "missing_terminal"
				a.ReasonCode = protocol.ReasonMissingTerminal
			})
			applyResponseEvidenceNoTerm(req, g.Model, update, reported, usage)
			yield(nil, missing)
			return
		}
		applyResponseEvidenceValues(req, g.Model, update, reported, termination, usage)
	}
}

// applyResponseEvidenceNoTerm records usage and model reporting without
// inventing a terminal state.
func applyResponseEvidenceNoTerm(req translate.Request, selected string, update func(func(*protocol.AttemptRecord)), reported string, usage *genai.GenerateContentResponseUsageMetadata) {
	reported = normalizeReportedModel(reported)
	source := protocol.Unknown
	if usage != nil {
		source = "upstream"
	}
	recorded := genaiUsageRecord(usage, source)
	update(func(a *protocol.AttemptRecord) {
		if reported != "" {
			a.ReportedModel = reported
			if a.ModelEvidenceSource == "" || a.ModelEvidenceSource == "none" || a.ModelEvidenceSource == "provider_request" {
				a.ModelEvidenceSource = "provider_request+upstream_response"
			}
		}
		a.Usage = recorded
		if recorded != nil && recorded.Source != "" {
			a.UsageSource = recorded.Source
		} else {
			a.UsageSource = source
		}
	})
	if d := modelMismatchDiagnostic(selected, reported); d != nil && req.Trace != nil {
		req.Trace.AddDiagnostic(*d)
	}
}

// ModelIdentity tells the model answering through NeoSwitch that the model Claude Code's system prompt names is not necessarily it: the prompt names the Claude model the session asks for, and a model told so answers questions about itself as that model. It names no model, so it stays true for requests another model answers, such as the background model's, and it never changes, so the cached prefix of the instructions stays the same.
const ModelIdentity = "Where these instructions name the model you run on, that is the name Claude Code shows for the session, which NeoSwitch answers with another model; about yourself, say what you know of yourself."

// identified opens the request's system instructions with ModelIdentity, on a copy: the shared request is never modified. It goes first, before Claude Code's text and the system messages appended to it during a conversation, so the instructions keep one stable prefix.
func identified(req translate.Request) translate.Request {
	config := genai.GenerateContentConfig{}
	if req.Config != nil {
		config = *req.Config
	}
	system := genai.Content{}
	if config.SystemInstruction != nil {
		system = *config.SystemInstruction
	}
	system.Parts = append([]*genai.Part{genai.NewPartFromText(ModelIdentity)}, system.Parts...)
	config.SystemInstruction = &system
	req.Config = &config
	return req
}

// thinkingConfig returns a copy of the request config carrying the requested thinking level and/or thought summaries, and whether any thinking setting was applied. The shared request config is never modified.
func (g *Gemini) thinkingConfig(req translate.Request) (*genai.GenerateContentConfig, bool) {
	wantLevel := req.ThinkingLevel != ""
	wantThoughts := req.IncludeThoughts
	if !wantLevel && !wantThoughts {
		return req.Config, false
	}
	var config genai.GenerateContentConfig
	if req.Config != nil {
		config = *req.Config
	}
	var thinking genai.ThinkingConfig
	if config.ThinkingConfig != nil {
		thinking = *config.ThinkingConfig
	}
	if wantLevel {
		thinking.ThinkingLevel = req.ThinkingLevel
	}
	if wantThoughts {
		thinking.IncludeThoughts = true
	}
	config.ThinkingConfig = &thinking
	return &config, true
}

// generateConfig preserves the legacy helper (without a thinking level) for callers and tests that only toggle thought summaries. Instance-wide rejection is no longer consulted by the request path; it only reflects whether any rejection was observed.
func (g *Gemini) generateConfig(req translate.Request) (*genai.GenerateContentConfig, bool) {
	if g.thinkingLevelRejected.Load() {
		return req.Config, false
	}
	return g.thinkingConfig(translate.Request{Config: req.Config, IncludeThoughts: req.IncludeThoughts})
}

// rejectedThinkingLevel reports whether err is Gemini refusing the thinking configuration (HTTP 400 naming thinking). The aggregate flag is kept for diagnostics; isolation by model/level lives in the keyed rejection cache.
func (g *Gemini) rejectedThinkingLevel(err error, _ thinkingRejectKey) bool {
	var apiErr genai.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != http.StatusBadRequest || !strings.Contains(strings.ToLower(apiErr.Message), "thinking") {
		return false
	}
	g.thinkingLevelRejected.Store(true)
	return true
}

// CountTokens counts the prompt as Gemini would see it. Vertex AI accepts the system instruction and tools directly. The Gemini Developer API countTokens call through genai accepts contents only, so there the system instruction and the tool declarations are prepended as text contents: the result is an estimate that can differ from the billed count by the framing tokens Gemini adds around them.
func (g *Gemini) CountTokens(ctx context.Context, req translate.Request) (int, error) {
	req = identified(req)
	contents := req.Contents
	var config *genai.CountTokensConfig
	if g.client.ClientConfig().Backend == genai.BackendVertexAI {
		config = &genai.CountTokensConfig{SystemInstruction: req.Config.SystemInstruction, Tools: req.Config.Tools}
	} else {
		var preamble []*genai.Content
		if req.Config.SystemInstruction != nil {
			preamble = append(preamble, &genai.Content{Role: genai.RoleUser, Parts: req.Config.SystemInstruction.Parts})
		}
		if len(req.Config.Tools) > 0 {
			declarations, err := json.Marshal(req.Config.Tools)
			if err != nil {
				return 0, fmt.Errorf("encode tools for token counting: %w", err)
			}
			preamble = append(preamble, genai.NewContentFromText(string(declarations), genai.RoleUser))
		}
		contents = append(preamble, contents...)
	}
	resp, err := g.client.Models.CountTokens(ctx, g.Model, contents, config)
	if err != nil {
		return 0, err
	}
	return int(resp.TotalTokens), nil
}

// Check verifies that the configured credentials can use the model. models.get separates a missing model from a missing permission, and a short generation catches region, quota and billing limits that only apply when generating.
func (g *Gemini) Check(ctx context.Context) error {
	if _, err := g.client.Models.Get(ctx, g.Model, nil); err != nil {
		return checkError(ctx, "look up model "+g.Model, err)
	}
	if _, err := g.client.Models.GenerateContent(ctx, g.Model, genai.Text("Reply with OK."), &genai.GenerateContentConfig{MaxOutputTokens: 256}); err != nil {
		return checkError(ctx, "generate with "+g.Model, err)
	}
	return nil
}

// ListModels returns the IDs of the models these credentials can generate content with, sorted, following every page of models.list. The Gemini Developer API reports each model's supported methods, so embedding-only and other non-generating models are left out. Vertex AI reports none, so there Gemini models are kept by name.
func (g *Gemini) ListModels(ctx context.Context) ([]string, error) {
	vertex := g.client.ClientConfig().Backend == genai.BackendVertexAI
	var ids []string
	page, err := g.client.Models.List(ctx, nil)
	for {
		if err != nil {
			return nil, checkError(ctx, "list models", err)
		}
		for _, model := range page.Items {
			id := model.Name[strings.LastIndex(model.Name, "/")+1:]
			if id != "" && generatesContent(model, id, vertex) {
				ids = append(ids, id)
			}
		}
		page, err = page.Next(ctx)
		if errors.Is(err, genai.ErrPageDone) {
			break
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func generatesContent(model *genai.Model, id string, vertex bool) bool {
	if vertex && len(model.SupportedActions) == 0 {
		return strings.HasPrefix(id, "gemini-")
	}
	return slices.Contains(model.SupportedActions, "generateContent")
}

func checkError(ctx context.Context, step string, err error) error {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return fmt.Errorf("%s: %s (HTTP %d %s: %s)", step, diagnose(apiErr), apiErr.Code, apiErr.Status, apiErr.Message)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: Gemini did not answer in time", step)
	}
	return fmt.Errorf("%s: could not reach Gemini: %w", step, err)
}

// diagnose names the cause of a failed check in terms the user can act on.
func diagnose(e genai.APIError) string {
	message := strings.ToLower(e.Message)
	switch {
	case e.Code == http.StatusUnauthorized || e.Status == "UNAUTHENTICATED" || strings.Contains(message, "api key not valid") || hasReason(e, "API_KEY_INVALID"):
		return "authentication failed: the API key or credentials were rejected"
	case strings.Contains(message, "location is not supported") || strings.Contains(message, "not available in your country") || strings.Contains(message, "region"):
		return "region restricted: the model is not available where this request comes from"
	case e.Code == http.StatusForbidden || e.Status == "PERMISSION_DENIED":
		return "permission denied: this account or project has no access to the model"
	case e.Code == http.StatusNotFound || e.Status == "NOT_FOUND":
		return "model not found: check GEMINI_MODEL and whether this API offers the model"
	case e.Code == http.StatusTooManyRequests || e.Status == "RESOURCE_EXHAUSTED":
		return "quota or rate limit reached"
	case e.Code >= http.StatusInternalServerError:
		return "Gemini service unavailable"
	default:
		return "request rejected"
	}
}

func hasReason(e genai.APIError, reason string) bool {
	for _, detail := range e.Details {
		if detail["reason"] == reason {
			return true
		}
	}
	return false
}
