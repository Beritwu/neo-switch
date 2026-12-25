package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/daemon"
	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// AntigravityACP uses the official agy ACP server as the upstream model session. It never reads Antigravity credentials: agy resolves its own OAuth profile from the platform keyring.
//
// Two agy processes can serve the daemon: a main stateful process (conn, guarded by mu) keeps reusable conversation sessions across turns, and an on-demand ephemeral process (ephemeralConn, guarded by ephMu) handles stateless one-shot Auto Mode safety checks. Isolating high-frequency ephemeral sessions prevents agy's per-session FD and memory retention from bloating the main process or evicting live idle sessions when recycling. agy runs sessions concurrently, so parallel Claude Code requests do not queue behind each other (see acp_session.go).
type AntigravityACP struct {
	path  string
	agent string
	model string
	// background answers Claude Code's background requests that read the conversation without building on it, such as prompt suggestions and session titles, "" for the main model (see backgroundModelConfig).
	background         string
	backgroundExplicit bool
	cwd                string

	mu   sync.Mutex
	conn *acpConn

	// ephMu guards ephemeralConn independently from mu so ephemeral cold-starts and recycles never block main-thread turns.
	ephMu         sync.Mutex
	ephemeralConn *acpConn

	// draining tracks retired acpConns still finishing in-flight requests so Close() terminates them too.
	drainingMu sync.Mutex
	draining   map[*acpConn]struct{}

	// warnMu deduplicates missing background/safeguard model warnings per sign-in across ephemeral connection recycles.
	warnMu              sync.Mutex
	bgWarned            bool
	bgWarnedSignIn      time.Time
	safeguardWarned     bool
	safeguardWarnSignIn time.Time

	// turns are the answers a retry of their request can still join (see acpTurn); turnGrace is how long one is kept with no request waiting, 0 to end each answer with its request.
	turnsMu   sync.Mutex
	turns     map[[32]byte]*acpTurn
	turnGrace time.Duration

	// unguarded is set for good once agy ran a tool without the tool guard (acp_guard.go): every later request is refused.
	unguarded atomic.Bool

	// promptOverhead is how many input tokens agy adds around every prompt (its own agent instructions, under 1k for the slim neoswitch agent), learned from the usage of small fresh answers. ACP reports usage only after an answer, so estimates made before one need it.
	promptOverhead atomic.Int64

	// agentVer caches the agy version reported by ACP initialize (or `agy --version`) so read-only helpers like Account can skip subcommands older agy releases do not support.
	agentVer atomic.Pointer[string]

	// PendingSignIn returns the link of a sign-in by code that is waiting for its code, or "".
	PendingSignIn func() string
	// SignedInAt returns when the last sign-in finished, or the zero time. A sign-in can switch to another Google account, and an agy started before it may keep the account it started with, so a connection older than the sign-in is retired.
	SignedInAt func() time.Time
}

// ErrAntigravityCLIMissing means the official Antigravity CLI is not installed where NeoSwitch looks for it. Callers add the step that fixes it in their context.
var ErrAntigravityCLIMissing = errors.New("Google's Antigravity command-line tool (agy) is not installed")

// FindAntigravityCLI returns the agy executable NeoSwitch runs: ANTIGRAVITY_CLI_PATH when set, otherwise agy on PATH, otherwise agy in ~/.local/bin, where Google's official installer puts it. The installer adds that directory to shell profiles only, so a Claude Code started before the install, and the daemon it launches, do not have it on PATH.
func FindAntigravityCLI() (string, error) {
	if path := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLI_PATH")); path != "" {
		if _, err := exec.LookPath(path); err != nil {
			return "", fmt.Errorf("%w at %s", ErrAntigravityCLIMissing, path)
		}
		return path, nil
	}
	if path, err := exec.LookPath("agy"); err == nil {
		return path, nil
	}
	if path := AntigravityCLIInstallPath(); path != "" {
		if _, err := exec.LookPath(path); err == nil {
			return path, nil
		}
	}
	return "", ErrAntigravityCLIMissing
}

// AntigravityCLIInstallPath is where Google's official installer puts agy on macOS and Linux, or "" when the home directory is unknown or the platform has no such installer.
func AntigravityCLIInstallPath() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "bin", "agy")
}

func NewAntigravityACPFromEnv(ctx context.Context) (*AntigravityACP, error) {
	path, err := FindAntigravityCLI()
	if err != nil {
		return nil, err
	}
	agent := strings.TrimSpace(os.Getenv("ANTIGRAVITY_ACP_AGENT"))
	if agent == "" {
		agent = defaultACPAgent
	}
	// agy runs in a folder of NeoSwitch's own, never the user's project: see acp_guard.go.
	stateDir, err := daemon.Dir()
	if err != nil {
		return nil, fmt.Errorf("locate Antigravity ACP workspace: %w", err)
	}
	cwd, err := filepath.Abs(AntigravityWorkspace(stateDir))
	if err != nil {
		return nil, fmt.Errorf("locate Antigravity ACP workspace: %w", err)
	}
	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = DefaultModel
	}
	bg, bgExplicit := backgroundModelConfig(model)
	return &AntigravityACP{path: path, agent: agent, model: model, background: bg, backgroundExplicit: bgExplicit, cwd: cwd, turnGrace: turnGraceFromEnv()}, nil
}

func (a *AntigravityACP) Model() string { return a.model }

// AgentVersion returns the agy CLI version learned from ACP initialize or `agy --version`, or "" when unknown.
func (a *AntigravityACP) AgentVersion() string {
	if p := a.agentVer.Load(); p != nil {
		return *p
	}
	return ""
}

func (a *AntigravityACP) setAgentVersion(v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	a.agentVer.Store(&v)
}

// Login performs ACP's protocol-driven OAuth flow. The agy ACP server owns the browser callback and keyring state, so this method never reads a token or waits for an authorization code on stdin. It uses a dedicated agy process that exits when the login finishes.
func (a *AntigravityACP) Login(ctx context.Context) error {
	c, err := startProbeACP(a.path, a.agent, a.cwd)
	if err != nil {
		return err
	}
	defer c.close()
	init, err := c.initialize(ctx, acp.ClientCapabilities{Auth: acp.AuthCapabilities{Terminal: false}})
	if err != nil {
		return errors.New("Google's Antigravity command-line tool (agy) did not respond. Update or reinstall it, then run /neoswitch:login again")
	}
	methodID := acp.AuthMethodId("oauth-personal")
	if len(init.AuthMethods) > 0 {
		if init.AuthMethods[0].Agent == nil {
			return errors.New("Antigravity ACP advertised an authentication method NeoSwitch cannot run")
		}
		methodID = init.AuthMethods[0].Agent.Id
	}
	if methodID == "" {
		return errors.New("Antigravity ACP did not advertise an authentication method")
	}
	if _, err := c.conn.Authenticate(ctx, acp.AuthenticateRequest{MethodId: methodID}); err != nil {
		// A cancelled sign-in reaches here as an internal JSON-RPC error; the cancellation is the real cause.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The JSON-RPC error itself means nothing to the user; its message, such as "Authentication required", is kept as the reason.
		reason := err.Error()
		var rpcErr *acp.RequestError
		if errors.As(err, &rpcErr) {
			reason = rpcErr.Message
		}
		return fmt.Errorf("the Google sign-in was not completed (%s). Run /neoswitch:login to try again", reason)
	}
	return nil
}

// probeSession opens one session in a dedicated agy process and closes it without prompting, then stops that process.
func (a *AntigravityACP) probeSession(ctx context.Context) (acp.NewSessionResponse, error) {
	c, err := startProbeACP(a.path, a.agent, a.cwd)
	if err != nil {
		return acp.NewSessionResponse{}, err
	}
	defer c.close()
	init, err := c.initialize(ctx, acp.ClientCapabilities{})
	if err != nil {
		return acp.NewSessionResponse{}, fmt.Errorf("initialize Antigravity ACP: %w", err)
	}
	if init.AgentInfo != nil {
		a.setAgentVersion(init.AgentInfo.Version)
	}
	session, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: a.cwd, McpServers: []acp.McpServer{}})
	if err != nil {
		return acp.NewSessionResponse{}, fmt.Errorf("create Antigravity ACP session: %w", err)
	}
	if session.SessionId != "" {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpCloseTimeout)
		_, _ = c.conn.CloseSession(closeCtx, acp.CloseSessionRequest{SessionId: session.SessionId})
		cancel()
	}
	return session, nil
}

// ListModels returns the models agy offers this account, in agy's order. agy advertises them as the values of a new session's model option, so this opens one session without prompting it. Like Login it uses a dedicated agy process, which it stops before returning.
func (a *AntigravityACP) ListModels(ctx context.Context) ([]string, error) {
	session, err := a.probeSession(ctx)
	if err != nil {
		return nil, err
	}
	models := modelIDs(session.ConfigOptions)
	if len(models) == 0 {
		return nil, errors.New("Antigravity ACP advertised no models for a new session")
	}
	return models, nil
}

func (a *AntigravityACP) Close() error {
	a.dropTurns()
	var errs []error
	a.mu.Lock()
	mainConn := a.conn
	a.conn = nil
	a.mu.Unlock()
	if mainConn != nil {
		if err := mainConn.close(); err != nil {
			errs = append(errs, err)
		}
	}
	a.ephMu.Lock()
	ephConn := a.ephemeralConn
	a.ephemeralConn = nil
	a.ephMu.Unlock()
	if ephConn != nil {
		if err := ephConn.close(); err != nil {
			errs = append(errs, err)
		}
	}
	a.drainingMu.Lock()
	draining := make([]*acpConn, 0, len(a.draining))
	for c := range a.draining {
		draining = append(draining, c)
	}
	clear(a.draining)
	a.drainingMu.Unlock()
	for _, c := range draining {
		if err := c.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Generate runs one request and returns the complete answer. It waits for the request's turn (see acpTurn), which a retry of the same request joins.
func (a *AntigravityACP) Generate(ctx context.Context, req translate.Request) (*genai.GenerateContentResponse, error) {
	t := a.attachTurn(ctx, req)
	var events []turnEvent
	final, err, _ := awaitTurn(ctx, t, func(event turnEvent) bool {
		events = append(events, event)
		return true
	})
	if err != nil {
		a.detachTurn(t)
		if !t.shared {
			// A request nobody can retry into ends its answer in agy before returning, as a plain call would.
			<-t.stopped
		}
		return nil, err
	}
	t.delivered()
	a.detachTurn(t)
	resp := mergedAnswer(events, final)
	if resp.UsageMetadata == nil {
		estimate, _ := a.CountTokens(ctx, req)
		resp.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: int32(estimate)}
	}
	return resp, nil
}

// Stream relays the answer while agy generates it. Text answers are decoded out of the {"text": ...} envelope incrementally; tool calls are delivered whole in the final chunk, which also carries the finish reason and usage. The session is kept for the conversation's next request only once Claude Code has taken that final chunk. A retry of the same request joins the request's turn (see acpTurn) and receives the answer from its start.
//
// ACP reports usage only when the prompt ends, but Claude Code sizes its context from the input tokens in message_start, which the first chunk becomes. That chunk therefore carries the prompt-size estimate; the final chunk carries agy's exact count.
func (a *AntigravityACP) Stream(ctx context.Context, req translate.Request) iter.Seq2[*genai.GenerateContentResponse, error] {
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		estimate, _ := a.CountTokens(ctx, req)
		firstUsage := &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: int32(estimate)}
		t := a.attachTurn(ctx, req)
		defer a.detachTurn(t)
		final, err, ok := awaitTurn(ctx, t, func(event turnEvent) bool {
			chunk := acpTextChunk(event.text, firstUsage)
			if event.thought {
				chunk = acpThoughtChunk(event.text, firstUsage)
			}
			firstUsage = nil
			return yield(chunk, nil)
		})
		if !ok {
			return
		}
		if err != nil {
			yield(nil, err)
			return
		}
		// No streamed chunk and no usage from agy: keep the estimate rather than report zero.
		if yield(withUsage(final, firstUsage), nil) {
			t.delivered()
		}
	}
}

// CountTokens estimates the input tokens agy will bill for the request. ACP has no token-count method, so this is the prompt size at about four characters per token plus the overhead agy reported for earlier prompts; images are not counted.
func (a *AntigravityACP) CountTokens(ctx context.Context, req translate.Request) (int, error) {
	return promptTextTokens(req) + int(a.promptOverhead.Load()), nil
}

func promptTextTokens(req translate.Request) int {
	return promptTextRunes(req) / 4
}

// maxOverheadLearnTokens bounds the estimated size of a fresh request used to learn promptOverhead. With the slim neoswitch agent (~0.5k-1k overhead), a large prompt's character-count estimate error would swamp the real overhead.
const maxOverheadLearnTokens = 4000

// run sends the request to agy and passes each chunk of the answer to onText (and, when onThought is non-nil, each reasoning chunk to onThought) as it arrives. onReset, when non-nil, clears any buffered (unstreamed) text in the caller's decoder before retrying a stale reused session on a fresh one. It continues or forks a session holding the request's conversation when there is one, and otherwise opens a new session that reads the whole conversation, in several prompts when it is too long for one. The caller ends the returned exchange; when run fails, it has already closed the session and released agy. When ctx ends first, the prompt is cancelled in agy.
func (a *AntigravityACP) run(ctx context.Context, req translate.Request, onText, onThought func(string), onReset func()) (*acpExchange, error) {
	if a.unguarded.Load() {
		return nil, unguardedError
	}
	var (
		c   *acpConn
		err error
	)
	if req.Origin.AutoModeCheck {
		c, err = a.ephemeralConnection(ctx)
		if err != nil {
			return nil, err
		}
		a.touchMainSession(req.Origin.Session)
	} else {
		c, err = a.connection(ctx)
		if err != nil {
			return nil, err
		}
		c.touchMain(req.Origin.Session)
	}
	reqModel, reqModelKind := a.requestSessionModel(c, req)
	x := &acpExchange{
		c:         c,
		contents:  req.Contents,
		model:     reqModel,
		ccSession: req.Origin.Session,
		agent:     req.Origin.Agent,
		auxiliary: req.Origin.Class == "auxiliary" && req.Origin.Agent == "",
		ephemeral: req.Origin.AutoModeCheck,
		started:   time.Now(),
		request:   req,
	}
	x.role, x.owner = originRole(req.Origin)
	c.trackOwner(x.owner)
	x.ownerTracked = true
	purpose := acpRequestPurpose(req)
	if purpose == "" {
		purpose = "main"
	}
	// Auxiliary-call policy is checked before any session or generation starts.
	// Safety checks are never silently disabled: when restricted they fall back
	// to the main model with a caller-visible diagnostic.
	if acpIsAuxiliaryPurpose(purpose) || purpose == "safeguard" || purpose == "search" {
		cfg := acpAuxiliaryConfig()
		if !cfg.AllowsPurpose(purpose) || !cfg.AllowsModel(reqModel) {
			if acpSafetyPurpose(purpose) {
				fallback := a.model
				if req.Trace != nil {
					req.Trace.AddDiagnostic(protocol.Diagnostic{
						Code: "auxiliary_policy_override", Stage: protocol.StageAuxiliary,
						Message:  fmt.Sprintf("safety judgment (%s) cannot be disabled by auxiliary configuration; using main model %q", purpose, fallback),
						Severity: "warning",
					})
				}
				if reqModel != fallback {
					reqModel = fallback
					x.model = fallback
					reqModelKind = sessionModelMain
				}
			} else if acpStrict(req) {
				x.release()
				return nil, protocol.Errorf(protocol.ReasonAuxiliaryPolicyDenied, protocol.StageAuxiliary, false, 400, "invalid_request_error",
					fmt.Sprintf("strict mode auxiliary policy denies purpose %q on model %q; no generation was started", purpose, reqModel))
			} else {
				fallback := a.model
				if req.Trace != nil {
					req.Trace.AddDiagnostic(protocol.Diagnostic{
						Code: "auxiliary_degraded", Stage: protocol.StageAuxiliary,
						Message:  fmt.Sprintf("auxiliary request (%s) is restricted by configuration; main model %q answers instead", purpose, fallback),
						Severity: "warning",
					})
				}
				if reqModel != fallback {
					reqModel = fallback
					x.model = fallback
					reqModelKind = sessionModelMain
				}
			}
		}
	}
	plan, planErr := buildACPInputPlan(req, c.imagePrompts)
	if planErr != nil {
		if plan != nil && req.Trace != nil {
			for i := range plan.blocks {
				if plan.blocks[i].Disposition == "" {
					plan.blocks[i].Disposition = "not_sent"
				}
			}
			plan.record(req.Trace)
		}
		x.release()
		return nil, planErr
	}
	x.plan = plan
	plan.record(req.Trace)
	historyOpts := historyKeyOptionsFor(req)
	protocolKey := acpSessionProtocolKey(req)
	strict := acpStrict(req)
	keys := historyKeysWithOptions(req.Contents, historyOpts)
	x.historyOpts = historyOpts
	x.protocolKey = protocolKey
	x.strict = strict
	pieces, continued := a.continuation(ctx, x, req, keys, reqModelKind)
	fresh := x.session == nil
	historyNoted := false
	for attempt := 0; attempt < 2; attempt++ {
		if fresh {
			// Only NeoSwitch's own instructions go in the session system prompt; Claude Code's system instructions and tool definitions stay in the prompt (see acpAnswerInstructions).
			if x.session, err = a.newSession(ctx, c, x.model, acpAnswerInstructions, reqModelKind); err != nil {
				x.release()
				return nil, err
			}
			x.session.protocolKey = protocolKey
			x.model = x.session.model
			pieces = a.freshPiecesPlanned(x.session, req, c.imagePrompts, plan)
			continued = ""
			if x.role == roleOther && !x.ephemeral && len(req.Contents) > 0 {
				x.branch = keys[len(req.Contents)-1]
				x.branchMsgs = len(req.Contents) - 1
			}
		}
		instructions := acpAnswerInstructions
		if x.session.systemPrompted {
			instructions = ""
		}
		prompts := acpPromptsPlanned(pieces, instructions, continued)
		if len(prompts) > 1 {
			cfg := acpAuxiliaryConfig()
			if !cfg.AllowsPurpose("replay") || !cfg.AllowsModel(x.session.model) {
				if strict {
					c.closeSessions([]*acpSession{x.session})
					x.release()
					return nil, protocol.Errorf(protocol.ReasonAuxiliaryPolicyDenied, protocol.StageAuxiliary, false, 400, "invalid_request_error",
						fmt.Sprintf("strict mode auxiliary policy denies replay on model %q for a %d-segment request; no prompt was sent", x.session.model, len(prompts)))
				}
				req.Trace.AddDiagnostic(protocol.Diagnostic{
					Code: "auxiliary_degraded", Stage: protocol.StageAuxiliary,
					Message:  fmt.Sprintf("context replay (%d segments) is restricted by auxiliary configuration; continuing with model %q", len(prompts), x.session.model),
					Severity: "warning",
				})
			}
		}
		historyCovered := 0
		if !fresh {
			historyCovered = x.fromMsg
		}
		plan.historyCovered = historyCovered
		segments := plan.segmentRecords(prompts)
		plan.applySegments(segments, historyCovered)
		plan.record(req.Trace)
		if req.Trace != nil {
			req.Trace.SetSegments(segments)
		}
		if len(prompts) > 1 {
			size := 0
			for _, prompt := range prompts {
				size += len(prompt.text)
			}
			var maxTokens int32
			if req.Config != nil {
				maxTokens = req.Config.MaxOutputTokens
			}
			args := []any{"prompts", len(prompts), "bytes", size, "new_session", fresh, "class", req.Origin.Class, "kind", req.Origin.Kind, "has_agent", req.Origin.Agent != "", "has_tools", req.Config != nil && len(req.Config.Tools) > 0, "callable_tools", len(answerToolNames(req)), "max_tokens", maxTokens, "model", x.session.model}
			if fresh {
				detail := x.missDetail
				if detail.active == 0 {
					detail = c.missSnapshot(x.owner, len(req.Contents))
				}
				if x.reuseMiss != "" && x.reuseMiss != "first_turn" {
					args = append(args, "reuse_miss", x.reuseMiss)
				}
				args = append(args, "req_msgs", detail.reqMsgs, "active", detail.active, "idle_sessions", detail.idleSessions, "fork_enabled", c.sessionFork)
				if !c.started.IsZero() {
					args = append(args, "conn_age", time.Since(c.started).Round(time.Second))
				}
				if x.forkSkip != "" {
					args = append(args, "fork_skip", x.forkSkip)
				}
				if detail.expiredCount > 0 {
					args = append(args, "expired_idle", detail.expiredCount)
				}
				if detail.ownerActive {
					args = append(args, "owner_active", true)
				}
				if parentOwnerFor(x.owner) != "" {
					args = append(args, "parent_idle_msgs", detail.parentIdleMsgs, "parent_active", detail.parentActive)
				}
				if x.reuseMiss == "key_mismatch" && detail.ownerIdle > 0 {
					args = append(args, "owner_idle", detail.ownerIdle, "owner_max_msgs", detail.ownerMaxMsgs)
					if x.role == roleOther {
						args = append(args, "owner_empty_branch", detail.ownerEmptyBranch, "owner_branch_msgs", detail.ownerBranchMsgs)
					}
					if detail.commonPrefix >= 0 {
						args = append(args, "common_prefix", detail.commonPrefix)
					}
					if detail.diffRole != "" {
						args = append(args, "diff_role", detail.diffRole)
					}
				}
			} else {
				args = append(args, "reuse_mode", x.reuseMode, "req_msgs", len(req.Contents), "from_msg", x.fromMsg, "sent_sys_bytes", x.sentSysBytes, "sent_tools_bytes", x.sentToolsBytes, "last_msg_bytes", x.lastMsgBytes)
			}
			acpLogger.Warn("Antigravity conversation sent in several prompts, as it is too long for one", args...)
		}
		targetLevel := acp.SessionConfigValueId(strings.ToLower(string(req.ThinkingLevel)))
		if lowThinkingRequest(req) {
			// Fast background models like gemini-4-hydrogen offer xhigh, and auxiliary summary-extraction with callable tools or an agent ID stays on the main model where high/xhigh thinking can outlive Claude Code's background timeout; keep them at low thinking.
			targetLevel = acp.SessionConfigValueId("low")
		}
		effectiveTarget := targetLevel
		if effectiveTarget != "" && !offersConfigValue(x.session.options, acpThoughtLevel, effectiveTarget) {
			effectiveTarget = ""
		}
		finalLevel := effectiveTarget
		var compatEffortReasons []string
		if strict {
			if _, _, preflightErr := a.acpCheckStrictEffort(req, x.session, lowThinkingRequest(req), targetLevel, string(targetLevel)); preflightErr != nil {
				c.closeSessions([]*acpSession{x.session})
				x.release()
				return nil, preflightErr
			}
			if err := acpCheckSelectionAck(req.Trace, x.session); err != nil {
				c.closeSessions([]*acpSession{x.session})
				x.release()
				return nil, err
			}
			// Strict locks effort across every segment and confirms restoration
			// after replay instead of lowering intermediate prompts.
			finalLevel = effectiveTarget
		} else {
			if err := acpCheckSelectionAck(req.Trace, x.session); err != nil {
				acpLogger.Warn("Antigravity model selection acknowledgement conflicts with requested model", "error", err)
			}
			requested := acpRequestedEffort(req)
			unknownEffort := requested != "" && req.ThinkingLevel == "" && !req.EffortApproximate
			if unknownEffort {
				compatEffortReasons = append(compatEffortReasons, fmt.Sprintf("requested effort %q is unknown to NeoSwitch and has no upstream thought level mapping", requested))
			}
			if targetLevel != "" && !offersConfigValue(x.session.options, acpThoughtLevel, targetLevel) && !unknownEffort {
				compatEffortReasons = append(compatEffortReasons, fmt.Sprintf("requested effort %q is not offered by model %q (thought level %q unavailable)", requested, x.session.model, targetLevel))
			}
			if requested != "" && requested != "low" {
				if req.EffortApproximate {
					compatEffortReasons = append(compatEffortReasons, fmt.Sprintf("requested effort %q was mapped approximately to thought level %q", requested, acpSentEffortLabel(effectiveTarget, effectiveTarget != "")))
				}
				if lowThinkingRequest(req) {
					compatEffortReasons = append(compatEffortReasons, fmt.Sprintf("requested effort %q was capped to low for this background/auxiliary request", requested))
				}
			}
		}
		if finalLevel == "" {
			finalLevel = x.session.defaultLevel
		}
		if len(compatEffortReasons) > 0 && req.Trace != nil {
			reasons := append(compatEffortReasons, fmt.Sprintf("upstream uses effort %q", acpSentEffortLabel(finalLevel, false)))
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonEffortDegraded, Stage: protocol.StageValidation,
				Message:  strings.Join(reasons, "; "),
				Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded,
			})
		}
		canRestore := finalLevel != "" && offersConfigValue(x.session.options, acpThoughtLevel, finalLevel)
		degradeAllowed := true
		historyReuse := x.reuseMode
		if fresh || historyReuse == "" {
			historyReuse = "new_session"
		}
		historyRef := ""
		if n := len(keys); n > 0 && keys[n-1] != "" {
			historyRef = "history_" + keys[n-1][:16]
		}
		historyCount := len(req.Contents)
		if !historyNoted && historyReuse != "new_session" && req.Trace != nil {
			historyNoted = true
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: "history_reused", Stage: protocol.StageRequest,
				Message:  fmt.Sprintf("reused session history (%s) for %d messages (from message %d)", historyReuse, historyCount, x.fromMsg),
				Severity: "info",
			})
		}
		var emittedText, emittedThought atomic.Bool
		var staleErr *staleACPSessionError
		retriedStale := false
		for i, prompt := range prompts {
			var textSink, thoughtSink func(string)
			if i == len(prompts)-1 {
				if onText != nil {
					textSink = func(s string) {
						if s != "" {
							emittedText.Store(true)
						}
						onText(s)
					}
				}
				if req.IncludeThoughts && onThought != nil {
					thoughtSink = func(s string) {
						if s != "" {
							emittedThought.Store(true)
						}
						onThought(s)
					}
				}
			}
			promptLevel := effectiveTarget
			if strict {
				// Strict never lowers effort for replay or output segments; every
				// prompt uses the locked level and confirms it upstream.
				promptLevel = finalLevel
			} else if i < len(prompts)-1 && canRestore {
				// Intermediate replay prompts only ask agy to reply "ok"; run them at low thinking so multi-prompt replay does not burn minutes on high/xhigh.
				promptLevel = acp.SessionConfigValueId("low")
			} else if i == len(prompts)-1 && canRestore && (len(prompts) > 1 || (x.session.level != "" && x.session.level != finalLevel)) {
				promptLevel = finalLevel
			}
			promptPurpose := purpose
			generation := 1
			segmentTrigger := ""
			if i < len(prompts)-1 {
				promptPurpose = "replay"
				generation = 0
				segmentTrigger = "context_replay"
			}
			// Strict rejects an unoffered level before the provider call; compat
			// keeps best-effort behavior with caller-visible diagnostics.
			opt := promptTraceOptions{
				req: req, purpose: promptPurpose, segment: i + 1, segments: len(prompts),
				generation: generation, historyReuse: historyReuse, historyRef: historyRef,
				degradeAllowed: &degradeAllowed, trigger: segmentTrigger,
			}
			resp, promptAckValue, promptErr := a.promptTraced(ctx, c, x.session, prompt, promptLevel, answerUpdates(textSink, thoughtSink), opt)
			if promptAckValue.AttemptID != "" {
				x.lastAttemptID = promptAckValue.AttemptID
			}
			if promptErr != nil {
				segReason := protocol.ReasonUpstreamError
				var perr *protocol.Error
				if errors.As(promptErr, &perr) && perr.ReasonCode != "" {
					segReason = perr.ReasonCode
				}
				if req.Trace != nil {
					req.Trace.UpdateSegment(i+1, "error", segReason)
				}
				if i < len(segments) {
					plan.markDelivered(segments[i], false, segReason)
					plan.record(req.Trace)
				}
			} else {
				segReason := acpTerminationReason(resp.StopReason)
				if req.Trace != nil {
					req.Trace.UpdateSegment(i+1, acpStopReasonLabel(resp.StopReason), segReason)
				}
				if i < len(segments) {
					plan.markDelivered(segments[i], resp.StopReason == acp.StopReasonEndTurn, segReason)
					plan.record(req.Trace)
				}
			}
			if promptErr != nil {
				err = promptErr
			} else {
				x.result, err = resp, nil
			}
			if err == nil && i < len(prompts)-1 && x.result.StopReason != acp.StopReasonEndTurn {
				// Every replay segment must reach a normal terminal state; a
				// rejected, truncated, cancelled or missing terminal stops before
				// any later segment is sent and discards the incomplete context.
				var termErr error
				switch x.result.StopReason {
				case acp.StopReasonMaxTokens:
					termErr = protocol.Errorf(protocol.ReasonSegmentTruncated, protocol.StageTermination, false, 502, "api_error",
						fmt.Sprintf("context segment %d/%d was truncated (stop reason max_tokens); later segments were not sent and the incomplete context was discarded", i+1, len(prompts)))
				case acp.StopReasonRefusal:
					termErr = protocol.Errorf(protocol.ReasonSegmentRejected, protocol.StageTermination, false, 502, "api_error",
						fmt.Sprintf("context segment %d/%d was rejected by upstream (stop reason refusal); later segments were not sent and the incomplete context was discarded", i+1, len(prompts)))
				case acp.StopReasonCancelled:
					termErr = protocol.Errorf(protocol.ReasonUpstreamCancelled, protocol.StageTermination, false, 502, "api_error",
						fmt.Sprintf("context segment %d/%d was cancelled upstream; later segments were not sent", i+1, len(prompts)))
				default:
					termErr = protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error",
						fmt.Sprintf("context segment %d/%d gave no normal terminal state (stop reason %q); later segments were not sent and the incomplete context was discarded", i+1, len(prompts), x.result.StopReason))
				}
				err = termErr
			}
			if err != nil {
				if !fresh && attempt == 0 && i == 0 && errors.As(err, &staleErr) && !emittedThought.Load() && (!emittedText.Load() || staleErr.fromErrorLine) {
					acpLogger.Warn("Antigravity reused session was rejected as stale; starting a fresh session", "class", req.Origin.Class, "kind", req.Origin.Kind, "from_error_line", staleErr.fromErrorLine)
					if onReset != nil {
						onReset()
					}
					stale := x.session
					go c.closeSessions([]*acpSession{stale})
					x.session = nil
					x.model, reqModelKind = a.requestSessionModel(c, req)
					x.branch = ""
					x.branchMsgs = 0
					x.reuseMode = ""
					x.fromMsg = 0
					x.sentSysBytes = 0
					x.sentToolsBytes = 0
					x.lastMsgBytes = 0
					x.reuseMiss = "stale_session"
					x.missDetail = c.missSnapshot(x.owner, len(req.Contents))
					x.forkSkip = ""
					fresh = true
					retriedStale = true
					break
				}
				if errors.As(err, &staleErr) {
					err = staleErr.wrapped
				}
				if req.Trace != nil {
					for j := i + 1; j < len(segments); j++ {
						req.Trace.UpdateSegment(segments[j].Index, "not_sent", "not_sent")
					}
				}
				plan.markUnsent(segments, i+2, "not_sent")
				plan.record(req.Trace)
				c.closeSessions([]*acpSession{x.session})
				x.release()
				return nil, err
			}
		}
		if retriedStale {
			continue
		}
		// Learn only from a small new session of the main model read in one prompt without images: image tokens are not part of the text estimate, a continued session holds more than this request's text, the background model's overhead says nothing about the main thread's, and a large fresh prompt's character-count error would swamp the slim agent's small overhead.
		if fresh && x.session.model == a.model && len(prompts) == 1 && len(prompts[0].images) == 0 && x.result.Usage != nil {
			if est := promptTextTokens(req); est <= maxOverheadLearnTokens {
				if overhead := promptTokens(x.result.Usage) - int64(est); overhead > 0 {
					a.promptOverhead.Store(overhead)
				}
			}
		}
		return x, nil
	}
	x.release()
	return nil, errors.New("Antigravity ACP session retry exhausted")
}

// acpToolUseRepair asks a session whose answer was a malformed tool call to write it again; %s is what was wrong.
const acpToolUseRepair = "Your last answer started a tool call but was not valid JSON (%s), so Claude Code could not run it. Write the same answer again as exactly one JSON object and no markdown: {\"tool_uses\":[{\"name\":\"tool name\",\"input\":{...}},...]}, optionally with \"text\". Inside JSON strings, escape every double quote as \\\" and every literal backslash as \\\\.\n\n"

// acpProseToolUseRepair asks a session that wrote a tool call after plain text to write the answer again as one envelope. The model may have meant the call only as an example, so it may also answer with text alone.
const acpProseToolUseRepair = "Your last answer put a tool call after plain text instead of inside the JSON object, so Claude Code could not run it. Write the same answer again as exactly one JSON object, with no prose or markdown outside it. If you intended to invoke a tool, use {\"tool_uses\":[{\"name\":\"tool name\",\"input\":{...}},...]}, with your text in \"text\". If you intended only to explain or show an example, put the entire answer in {\"text\":\"...\"} and do not invoke a tool. Inside JSON strings, escape every double quote as \\\" and every literal backslash as \\\\.\n\n"

// repairToolUse recovers a malformed tool call and passes the repaired answer to onText. It returns rewroteSession=true only when it prompted x.session to rewrite the call, so callers do not penalize sessions for local schema or ephemeral tagged-quote repairs that never touched x.session, and tailFixed naming any structural closing-punctuation fix applied locally so the next turn reminds the session to close envelopes cleanly. Stray quotes whose place the tool's parameters settle are escaped first, with no model (acp_schema_repair.go), including anchored missing-outer-brace compound cases on end_turn without an unclosed code fence. For large non-truncated JSON syntax errors, it next tries boundary-verified multi-tool schema repair and fast tagged-quote disambiguation in an isolated ephemeral session; otherwise it falls back to asking the same session to rewrite the call at low thinking whenever the session's default thought level can be restored (or for background requests). Like run, it closes the session and releases agy when it fails.
func (a *AntigravityACP) repairToolUse(ctx context.Context, x *acpExchange, req translate.Request, rawAnswer string, names map[string]struct{}, malformed *malformedToolUseError, onText func(string)) (bool, string, error) {
	shapes := answerToolShapes(req)
	allowMissingOuterBrace := x.result.StopReason == acp.StopReasonEndTurn && !hasUnclosedCodeFence(rawAnswer)
	patched, escaped, reason, multiReason, tailFixed, ok := escapeStrayQuotesBySchemaWithOptions(rawAnswer, malformed, shapes, allowMissingOuterBrace)
	if ok {
		if escaped > 0 {
			logArgs := []any{"bytes", len(rawAnswer), "quotes", escaped}
			if tailFixed != "" {
				logArgs = append(logArgs, "tail_fix", tailFixed)
			}
			acpLogger.Warn("Antigravity left quotes unescaped in a tool call; escaped them by the tool's parameters", logArgs...)
		} else {
			logArgs := []any{"bytes", len(rawAnswer)}
			if tailFixed != "" {
				logArgs = append(logArgs, "tail_fix", tailFixed)
			}
			acpLogger.Warn("Antigravity mismatched closing punctuation in a multi-Edit tool batch; repaired locally", logArgs...)
		}
		repairType := "deterministic_tail:" + tailFixed
		if escaped > 0 {
			repairType = "deterministic_quote_escape"
		}
		if req.Trace != nil {
			req.Trace.RecordRepair(x.lastAttemptID, "malformed_tool_envelope", repairType, rawAnswer, patched)
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: "local_repair", Stage: protocol.StageTool,
				Message:  fmt.Sprintf("deterministic local repair (%s) applied to malformed tool call; input and output digests recorded", repairType),
				Severity: "info",
			})
		}
		onText(patched)
		return false, tailFixed, nil
	} else if len(rawAnswer) >= quoteRepairMinBytes {
		// A large call these rules cannot settle goes to the model repairs below; how often this happens decides whether a raw-block format for long values is worth adding.
		args := []any{"bytes", len(rawAnswer), "reason", reason}
		if reason == "envelope tail mismatch" {
			args = append(args, "tail_shape", schemaTailShape(rawAnswer))
		} else if reason == "not a complete tool call" {
			args = append(args, "tail_shape", schemaTailShape(rawAnswer), "stop_reason", x.result.StopReason)
		} else if reason == "multiple tool calls in tool_uses" {
			if tools := detectedOfferedToolNames(rawAnswer, names); len(tools) > 0 {
				args = append(args, "tools", strings.Join(tools, ","))
			}
			if multiReason != "" {
				args = append(args, "multi_reason", multiReason)
				if multiReason == "tail mismatch" || multiReason == "element tail mismatch" {
					args = append(args, "tail_shape", schemaTailShape(rawAnswer))
				}
			}
		}
		acpLogger.Warn("Antigravity malformed tool call could not be repaired by the tool's parameters", args...)
	}
	if acpStrict(req) && acpWriteLikeRepair(rawAnswer, names) {
		if req.Trace != nil {
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonParamRepairDenied, Stage: protocol.StageTool,
				Message:  "strict mode refused model-based rewrite of write-like tool arguments after deterministic repair was not applicable",
				Severity: "error", ReasonCode: protocol.ReasonParamRepairDenied,
			})
		}
		return false, "", protocol.Errorf(protocol.ReasonParamRepairDenied, protocol.StageTool, false, 502, "api_error",
			"strict mode refuses to let a model rewrite write-like tool parameters; no tool call was delivered")
	}
	if acpStrict(req) {
		// Deterministic format repairs above are allowed; anything that needs a
		// model to resolve ambiguous tool/action boundaries or tool values is
		// rejected for the whole batch instead of being guessed.
		ambiguousAction := reason == "multiple tool calls in tool_uses"
		ambiguousValue := canSurgicalQuoteRepairWithStop(rawAnswer, x.result.StopReason, malformed)
		if ambiguousAction || ambiguousValue {
			detail := "ambiguous tool call value quoting"
			if ambiguousAction {
				detail = "ambiguous tool/action boundaries or action count"
			}
			if req.Trace != nil {
				req.Trace.AddDiagnostic(protocol.Diagnostic{
					Code: protocol.ReasonToolBatchRejected, Stage: protocol.StageTool,
					Message:  "strict mode rejected the whole tool batch: " + detail + "; deterministic repair did not apply and model disambiguation is not allowed",
					Severity: "error", ReasonCode: protocol.ReasonToolBatchRejected,
				})
			}
			return false, "", protocol.Errorf(protocol.ReasonToolBatchRejected, protocol.StageTool, false, 502, "api_error",
				"strict mode rejected the whole tool batch ("+detail+"); zero tool calls were delivered")
		}
	}
	helperModel, _, helperAllowed := a.repairModelPolicy(x)
	sessionModel := x.session.model
	if sessionModel == "" {
		sessionModel = acpRequestedModel(req)
	}
	repairCfg := acpAuxiliaryConfig()
	sessionAllowed := repairCfg.AllowsPurpose("param_repair") && repairCfg.AllowsModel(sessionModel)
	denyRepair := func(strict bool, detail string) error {
		if strict {
			if req.Trace != nil {
				req.Trace.AddDiagnostic(protocol.Diagnostic{
					Code: protocol.ReasonAuxiliaryPolicyDenied, Stage: protocol.StageAuxiliary,
					Message:  fmt.Sprintf("strict mode auxiliary policy denies model-based parameter repair (%s); no repair request was sent", detail),
					Severity: "error", ReasonCode: protocol.ReasonAuxiliaryPolicyDenied,
				})
			}
			return protocol.Errorf(protocol.ReasonAuxiliaryPolicyDenied, protocol.StageAuxiliary, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode auxiliary policy denies model-based parameter repair (%s); no repair request was sent", detail))
		}
		if req.Trace != nil {
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonParamRepairDenied, Stage: protocol.StageAuxiliary,
				Message:  fmt.Sprintf("model-based parameter repair is restricted by auxiliary configuration (%s); no repair model call was made and deterministic repair did not apply", detail),
				Severity: "error", ReasonCode: protocol.ReasonParamRepairDenied,
			})
		}
		return protocol.Errorf(protocol.ReasonParamRepairDenied, protocol.StageAuxiliary, false, 502, "api_error",
			"model-based parameter repair is disabled by auxiliary configuration ("+detail+"); deterministic repair did not apply and no repair request was sent")
	}
	if !helperAllowed && !sessionAllowed {
		detail := fmt.Sprintf("purpose param_repair restricted or model %q not allowed", sessionModel)
		if sessionModel != helperModel && helperModel != "" {
			detail = fmt.Sprintf("purpose param_repair restricted or models %q/%q not allowed", sessionModel, helperModel)
		}
		return false, "", denyRepair(acpStrict(req), detail)
	}
	if reason == "multiple tool calls in tool_uses" && (multiReason == "non-edit tool" || multiReason == "no edit schema") && canSurgicalQuoteRepairWithStop(rawAnswer, x.result.StopReason, malformed) {
		if cand, ok := planMultiToolSchemaRepairWithOptions(rawAnswer, malformed, shapes, names, allowMissingOuterBrace); ok {
			started := time.Now()
			if a.verifyMultiToolBoundaries(ctx, x, cand, names, rawAnswer) {
				logArgs := []any{"bytes", len(rawAnswer), "calls", cand.calls, "quotes", cand.escaped, "elapsed", time.Since(started).Round(time.Millisecond)}
				if cand.tailFixed != "" {
					logArgs = append(logArgs, "tail_fix", cand.tailFixed)
				}
				acpLogger.Warn("Antigravity malformed multi-tool call repaired via schema and boundary verification", logArgs...)
				onText(cand.patched)
				return false, cand.tailFixed, nil
			}
			acpLogger.Warn("Antigravity multi-tool boundary verification rejected schema split; checking fallback", "bytes", len(rawAnswer), "calls", cand.calls, "elapsed", time.Since(started).Round(time.Millisecond))
		}
	}
	if canSurgicalQuoteRepairWithStop(rawAnswer, x.result.StopReason, malformed) {
		started := time.Now()
		if patched, rounds, ok := a.repairMalformedQuotes(ctx, x, rawAnswer, names); ok {
			acpLogger.Warn("Antigravity malformed tool call repaired via tagged quote escaping", "bytes", len(rawAnswer), "rounds", rounds, "elapsed", time.Since(started).Round(time.Millisecond))
			onText(patched)
			return false, "", nil
		} else {
			acpLogger.Warn("Antigravity tagged quote repair did not resolve malformed tool call; checking fallback", "bytes", len(rawAnswer), "rounds", rounds, "elapsed", time.Since(started).Round(time.Millisecond), "error", malformed.cause)
		}
	}
	if !sessionAllowed {
		return false, "", denyRepair(acpStrict(req), fmt.Sprintf("model %q is not allowed for same-session rewrite", sessionModel))
	}
	if len(rawAnswer) >= largeRewriteGuardBytes {
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) < largeRewriteMinRemaining {
			acpLogger.Warn("Skipping full tool-call rewrite because remaining timeout budget is too small", "bytes", len(rawAnswer), "remaining", time.Until(deadline).Round(time.Second))
			x.c.closeSessions([]*acpSession{x.session})
			x.release()
			return false, "", &translate.RetryableError{Message: "Antigravity returned a large malformed tool call and not enough time remained to rewrite it. Retrying."}
		}
	}
	started := time.Now()
	repairLevel := acp.SessionConfigValueId(strings.ToLower(string(req.ThinkingLevel)))
	if acpStrict(req) {
		// Strict never lowers the locked effort for repair.
		repairLevel = acp.SessionConfigValueId(strings.ToLower(string(req.ThinkingLevel)))
	} else if lowThinkingRequest(req) || (x.session.defaultLevel != "" && offersConfigValue(x.session.options, acpThoughtLevel, x.session.defaultLevel)) {
		repairLevel = acp.SessionConfigValueId("low")
	}
	rewriteArgs := []any{"bytes", len(rawAnswer), "level", repairLevel, "error", malformed.cause}
	if malformed.afterProse {
		rewriteArgs = append(rewriteArgs, "after_prose", true)
	} else if reason != "" {
		rewriteArgs = append(rewriteArgs, "schema_reason", reason)
		if multiReason != "" {
			rewriteArgs = append(rewriteArgs, "multi_reason", multiReason)
		}
	}
	var synErr *json.SyntaxError
	if errors.Is(malformed.cause, io.ErrUnexpectedEOF) {
		rewriteArgs = append(rewriteArgs, "tail_shape", schemaTailShape(rawAnswer), "stop_reason", x.result.StopReason)
	} else if errors.As(malformed.cause, &synErr) {
		rewriteArgs = append(rewriteArgs, "tail_shape", schemaTailShape(rawAnswer))
	}
	acpLogger.Warn("Antigravity answered with a malformed tool call; asking it to write the call again", rewriteArgs...)
	repair := fmt.Sprintf(acpToolUseRepair, malformed.cause)
	if malformed.afterProse {
		repair = acpProseToolUseRepair
	} else if malformed.snippet != "" {
		repair = fmt.Sprintf(acpToolUseRepair, malformed.cause.Error()+"; near: "+agyCommands.text(malformed.snippet))
	}
	var rewritten strings.Builder
	collect := func(s string) {
		rewritten.WriteString(s)
		onText(s)
	}
	repairOpt := promptTraceOptions{
		req: req, purpose: "param_repair", parentAttemptID: x.lastAttemptID,
		trigger: "malformed_tool_envelope", repairType: "model_rewrite",
		beforeDigest: protocol.Digest(rawAnswer), generation: 1, segments: 1, segment: 1,
	}
	result, ack, err := a.promptTraced(ctx, x.c, x.session, acpPiece{text: repair}, repairLevel, answerText(collect), repairOpt)
	if err != nil {
		acpLogger.Warn("Antigravity malformed tool-call rewrite failed", "bytes", len(rawAnswer), "level", repairLevel, "elapsed", time.Since(started).Round(time.Millisecond))
		x.c.closeSessions([]*acpSession{x.session})
		x.release()
		return true, "", err
	}
	if req.Trace != nil && ack.AttemptID != "" {
		after := protocol.Digest(rewritten.String())
		req.Trace.UpdateAttempt(ack.AttemptID, func(rec *protocol.AttemptRecord) {
			rec.AfterDigest = after
		})
		req.Trace.AddDiagnostic(protocol.Diagnostic{
			Code: "model_repair", Stage: protocol.StageTool,
			Message:  "model-based parameter rewrite succeeded; request/response digests recorded",
			Severity: "info",
		})
	}
	x.result = result
	x.lastAttemptID = ack.AttemptID
	return true, "", nil
}

// secondMalformed turns a tool call that is still malformed after repairToolUse into an error Claude Code retries, which starts the request over in a new session.
func secondMalformed(err error) error {
	if malformed := (*malformedToolUseError)(nil); errors.As(err, &malformed) {
		acpLogger.Warn("Antigravity wrote a malformed tool call again", "error", malformed.cause)
		return &translate.RetryableError{Message: "Antigravity did not return a valid tool envelope after a retry, so Claude Code could not run the tool. Try again, or run /neoswitch:off to continue this session on Claude."}
	}
	return err
}

// acpContinued opens the prompt of a session that already holds the conversation.
const acpContinued = "The conversation so far is in the previous messages of this session; this message adds what is new since your last answer.\n\n"

// acpBranchContinued opens the prompt of a background session that answered an earlier background request of Claude Code's.
const acpBranchContinued = "Your last exchange in this session was a separate background request from Claude Code, not part of the conversation; disregard it and what it asked for. The conversation continues below from where it was before that request, followed by a new request.\n\n"

// acpCompactionSkipOne opens a compaction prompt continuing a session that holds one trailing message (the last reply, preserved verbatim separately) past the compaction range.
const acpCompactionSkipOne = "The conversation so far is in the previous messages of this session. Disregard the final message in this session's prior history (it is preserved separately outside the compaction range), and follow the compaction instruction below.\n\n"

// acpCompactionSkipMany opens a compaction prompt continuing a session that holds multiple trailing messages past the compaction range (including when consecutive user messages merged with the compaction instruction).
const acpCompactionSkipMany = "The conversation so far is in the previous messages of this session. Disregard the last %d messages in this session's prior history (they are outside or replaced by the message below), and follow the compaction instruction below.\n\n"

// acpEnvelopeReminder nudges a continued session back to the JSON envelope format after a single plain-prose answer.
const acpEnvelopeReminder = "Reminder: return exactly one JSON object and no markdown ({\"text\":\"...\"} or {\"tool_uses\":[...]}).\n\n"

// acpTailFixReminder nudges a continued session to close its outer JSON brackets/braces cleanly after a locally repaired missing-punctuation tail, breaking in-session self-reinforcement without closing the session.
const acpTailFixReminder = "Reminder: close the JSON envelope completely, matching every \"[\" and \"{\" through the final \"}\".\n\n"

// acpExtraBracketTailFixReminder nudges a session that appended a stray "]" onto a tool_use object back to the canonical tool_uses array envelope.
const acpExtraBracketTailFixReminder = "Reminder: your last tool call ended with an extra \"]\" on an object. Use {\"tool_uses\":[{\"name\":\"...\",\"input\":{...}}]} (array with \"[\" and \"]\") and never append \"]\" to an object.\n\n"

// acpExtraClosingTailFixReminder nudges a session that emitted extra closing punctuation (e.g. extra_brace or extra_closing) back to clean envelope closure.
const acpExtraClosingTailFixReminder = "Reminder: your last tool call had extra closing punctuation at the end. Close the JSON envelope cleanly, matching every \"[\" and \"{\" with no extra trailing \"}\" or \"]\".\n\n"

func tailFixReminderFor(kind string) string {
	switch kind {
	case "":
		return ""
	case "extra_bracket":
		return acpExtraBracketTailFixReminder
	case "extra_brace", "extra_closing":
		return acpExtraClosingTailFixReminder
	default:
		return acpTailFixReminder
	}
}

func (a *AntigravityACP) requestSessionModel(c *acpConn, req translate.Request) (string, sessionModelKind) {
	if req.Origin.AutoModeCheck && req.WebSearch == nil {
		return a.safeguardSessionModel(c)
	}
	model := a.modelFor(c, req)
	if backgroundRequest(req) && model != a.model {
		return model, sessionModelBackground
	}
	return model, sessionModelMain
}

// continuation claims or forks the idle session the request may continue, given the request's historyKeys, and returns what that session has not read yet: the system instructions and tool definitions when they changed, and the messages it does not hold. For compaction, it prefers forking a matching idle session (including bounded trailing prefix matches when Claude Code keeps preservedSegment verbatim) so the live owner session stays intact if compaction is cancelled or retried, falling back to claiming when session/fork is unavailable or fails. When a stale branched session would need multiple prompts to catch up and a closer idle fork source reduces the prompt count, it forks the closer source and closes the stale branch. It leaves x.session nil when there is none.
func (a *AntigravityACP) continuation(ctx context.Context, x *acpExchange, req translate.Request, keys []string, forkKind sessionModelKind) ([]acpPiece, string) {
	if x.ephemeral {
		x.reuseMiss = "ephemeral"
		return nil, ""
	}
	n := len(req.Contents)
	if n < 2 {
		x.reuseMiss = "first_turn"
		return nil, ""
	}
	if req.Contents[n-1] == nil || req.Contents[n-1].Role != genai.RoleUser {
		x.reuseMiss = "last_not_user"
		return nil, ""
	}
	rawSystem, rawTools := rawContext(req)
	systemKey, toolsKey := textKey(rawSystem), textKey(rawTools)
	curToolHashes, curToolDecls, canToolDelta := toolDeclarationSnapshot(req.Config, rawTools)
	reqRoles := contentRoles(req.Contents)
	claimOpts := sessionClaimOptions{strict: acpStrict(req), protocolKey: acpSessionProtocolKey(req), owner: x.owner}
	claimIdle := func() (*acpSession, int, int, string, keyMismatchDetail) {
		return x.c.claimWithOptions(keys, reqRoles, x.role, x.owner, x.model, claimOpts)
	}
	buildPieces := func(sess *acpSession, start int, isForked bool, skipped int) ([]acpPiece, string, int, int, int) {
		continued := acpContinued
		switch {
		case skipped == 1:
			continued = acpCompactionSkipOne
		case skipped > 1:
			continued = fmt.Sprintf(acpCompactionSkipMany, skipped)
		case !isForked && start < n-1:
			continued = acpBranchContinued
		}
		if sess.consecutiveNoEnvelope > 0 {
			continued += acpEnvelopeReminder
		} else if reminder := tailFixReminderFor(sess.tailFixKind); reminder != "" {
			continued += reminder
		}
		rawSystemToSend := rawSystem
		systemAppended := false
		switch {
		case systemKey == sess.system:
			rawSystemToSend = ""
		case sess.systemText != "" && strings.HasPrefix(rawSystem, sess.systemText):
			delta := strings.TrimPrefix(rawSystem, sess.systemText)
			if strings.TrimSpace(delta) == "" {
				rawSystemToSend = ""
			} else {
				rawSystemToSend = delta
				systemAppended = true
			}
		}
		system, _ := neutralizeContext(rawSystemToSend, "")
		toolPieces := toolPiecesForContinuation(sess.toolHashes, sess.tools, toolsKey, rawTools, curToolHashes, curToolDecls, canToolDelta)
		pieces := contextPiecesForContinuation(system, systemAppended, toolPieces)
		sysBytes, toolsBytes := 0, 0
		if system != "" && len(pieces) > 0 {
			sysBytes = len(pieces[0].text)
		}
		for _, tp := range toolPieces {
			toolsBytes += len(tp.text)
		}
		r := &promptRenderer{acceptImages: x.c.imagePrompts, plan: x.plan}
		lastMsgBytes := 0
		for idx, content := range req.Contents[start:] {
			if content == nil {
				continue
			}
			entry := r.entryAt(start+idx, content)
			lastMsgBytes = len(entry.text)
			pieces = append(pieces, entry)
		}
		return pieces, continued, sysBytes, toolsBytes, lastMsgBytes
	}
	promptCount := func(pieces []acpPiece, systemPrompted bool, continued string) int {
		instructions := acpAnswerInstructions
		if systemPrompted {
			instructions = ""
		}
		return len(acpPrompts(pieces, instructions, continued))
	}
	freshPrompts := 0
	getFreshPrompts := func() int {
		if freshPrompts == 0 {
			freshPrompts = promptCount(conversationPieces(req, x.c.imagePrompts), x.c.systemPromptAppend, "")
		}
		return freshPrompts
	}
	var (
		s                 *acpSession
		from              int
		skipped           int
		miss              string
		missDetail        keyMismatchDetail
		forked            bool
		forkSkip          string
		compactionForkErr bool
		prePieces         []acpPiece
		preCont           string
		preSys            int
		preTools          int
		preLast           int
	)
	if x.role == roleCompaction && x.c.sessionFork {
		if src, srcFrom, srcSkip, release := x.c.acquireCompactionForkSourceOpts(keys, x.owner, x.model, claimOpts); src != nil {
			var clone *acpSession
			var err error
			func() {
				defer release()
				clone, err = a.forkSession(ctx, x.c, src, x.model, acpAnswerInstructions, forkKind)
			}()
			if err != nil {
				compactionForkErr = true
				if isStaleSessionRPCError(err, x.model) {
					acpLogger.Warn("Antigravity compaction fork source was rejected as stale; falling back to a fresh session", "error", err, "class", req.Origin.Class, "kind", req.Origin.Kind)
					x.c.dropIdleSession(src)
					miss = "stale_session"
					missDetail = x.c.missSnapshot(x.owner, len(req.Contents))
				} else {
					acpLogger.Warn("Antigravity compaction fork failed; claiming idle session instead", "error", err, "class", req.Origin.Class, "kind", req.Origin.Kind)
					s, from, skipped, miss, missDetail = claimIdle()
				}
			} else {
				s, from, skipped, forked = clone, srcFrom, srcSkip, true
				x.model = s.model
			}
		} else {
			s, from, skipped, miss, missDetail = claimIdle()
		}
	} else {
		s, from, skipped, miss, missDetail = claimIdle()
	}
	if s == nil {
		if !x.c.sessionFork {
			forkSkip = "fork_disabled"
		} else if miss == "stale_session" {
			forkSkip = "fork_error"
		} else if src, srcFrom, release, acqMiss := x.c.acquireForkSourceDetailOpts(keys, x.ccSession, x.model, 1, claimOpts); src != nil {
			var clone *acpSession
			var srcPieces []acpPiece
			var srcContinued string
			var srcSys, srcTools, srcLast int
			var err error
			shouldFork := false
			func() {
				defer release()
				srcPieces, srcContinued, srcSys, srcTools, srcLast = buildPieces(src, srcFrom, true, 0)
				if srcPrompts := promptCount(srcPieces, x.c.systemPromptAppend, srcContinued); srcPrompts > 1 && srcPrompts >= getFreshPrompts() {
					forkSkip = "no_prompt_savings"
					return
				}
				shouldFork = true
				clone, err = a.forkSession(ctx, x.c, src, x.model, acpAnswerInstructions, forkKind)
			}()
			if shouldFork {
				if err != nil {
					forkSkip = "fork_error"
					acpLogger.Warn("Antigravity session fork failed; falling back to a fresh session", "error", err, "class", req.Origin.Class, "kind", req.Origin.Kind)
				} else {
					s, from, skipped, forked = clone, srcFrom, 0, true
					x.model = s.model
					prePieces, preCont, preSys, preTools, preLast = srcPieces, srcContinued, srcSys, srcTools, srcLast
				}
			}
		} else if compactionForkErr {
			forkSkip = "fork_error"
		} else {
			forkSkip = acqMiss
		}
	}
	if s == nil {
		x.reuseMiss = miss
		x.missDetail = missDetail
		x.forkSkip = forkSkip
		return nil, ""
	}
	var pieces []acpPiece
	var continued string
	var sysBytes, toolsBytes, lastMsgBytes int
	if prePieces != nil {
		pieces, continued, sysBytes, toolsBytes, lastMsgBytes = prePieces, preCont, preSys, preTools, preLast
	} else {
		pieces, continued, sysBytes, toolsBytes, lastMsgBytes = buildPieces(s, from, forked, skipped)
	}
	if !forked && from < n-1 && skipped == 0 {
		if stalePrompts := promptCount(pieces, s.systemPrompted, continued); stalePrompts > 1 {
			branchForkSkip := ""
			if !x.c.sessionFork {
				branchForkSkip = "fork_disabled"
			} else if src, srcFrom, release, acqMiss := x.c.acquireForkSourceDetailOpts(keys, x.ccSession, x.model, from, claimOpts); src != nil {
				var clone *acpSession
				var srcPieces []acpPiece
				var srcContinued string
				var srcSys, srcTools, srcLast int
				var err error
				shouldFork := false
				func() {
					defer release()
					srcPieces, srcContinued, srcSys, srcTools, srcLast = buildPieces(src, srcFrom, true, 0)
					if promptCount(srcPieces, x.c.systemPromptAppend, srcContinued) >= stalePrompts {
						branchForkSkip = "no_prompt_savings"
						return
					}
					shouldFork = true
					clone, err = a.forkSession(ctx, x.c, src, x.model, acpAnswerInstructions, forkKind)
				}()
				if shouldFork {
					if err != nil {
						branchForkSkip = "fork_error"
						acpLogger.Warn("Antigravity session fork failed; continuing existing branch session", "error", err, "class", req.Origin.Class, "kind", req.Origin.Kind)
					} else {
						stale := s
						go x.c.closeSessions([]*acpSession{stale})
						s, from, forked = clone, srcFrom, true
						x.model = s.model
						pieces, continued, sysBytes, toolsBytes, lastMsgBytes = srcPieces, srcContinued, srcSys, srcTools, srcLast
					}
				}
			} else {
				branchForkSkip = acqMiss
			}
			if !forked && stalePrompts > getFreshPrompts() {
				stale := s
				go x.c.closeSessions([]*acpSession{stale})
				x.reuseMiss = "stale_branch_no_savings"
				x.missDetail = x.c.missSnapshot(x.owner, len(req.Contents))
				x.forkSkip = branchForkSkip
				return nil, ""
			}
		}
	}
	x.session = s
	switch {
	case forked:
		x.reuseMode = "fork"
	case skipped > 0:
		x.reuseMode = "compaction"
	case from < n-1:
		x.reuseMode = "branch"
	default:
		x.reuseMode = "exact"
	}
	x.fromMsg = from
	x.sentSysBytes = sysBytes
	x.sentToolsBytes = toolsBytes
	x.lastMsgBytes = lastMsgBytes
	if (!forked && from < n-1 && skipped == 0) || (forked && x.role == roleOther) {
		x.branch = keys[n-1]
		x.branchMsgs = n - 1
	}
	s.system, s.systemText, s.tools = systemKey, rawSystem, toolsKey
	if canToolDelta {
		s.toolHashes = curToolHashes
	} else {
		s.toolHashes = nil
	}
	return pieces, continued
}

// freshPieces renders the whole request for a new session and records what the session reads.
func (a *AntigravityACP) freshPieces(s *acpSession, req translate.Request, acceptImages bool) []acpPiece {
	return a.freshPiecesPlanned(s, req, acceptImages, nil)
}

func (a *AntigravityACP) freshPiecesPlanned(s *acpSession, req translate.Request, acceptImages bool, plan *acpInputPlan) []acpPiece {
	rawSystem, rawTools := rawContext(req)
	s.system, s.systemText, s.tools = textKey(rawSystem), rawSystem, textKey(rawTools)
	if hashes, _, ok := toolDeclarationSnapshot(req.Config, rawTools); ok {
		s.toolHashes = hashes
	} else {
		s.toolHashes = nil
	}
	return conversationPiecesPlanned(req, acceptImages, plan)
}

type sessionModelKind int

const (
	sessionModelMain sessionModelKind = iota
	sessionModelBackground
	sessionModelSafeguardExplicit
)

func systemPromptMeta(systemPrompt string) (acp.Meta, error) {
	meta, err := acp.NewMeta(map[string]any{
		"antigravity": map[string]any{
			"systemPrompt": map[string]any{
				"append": systemPrompt,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("encode Antigravity systemPrompt meta: %w", err)
	}
	return meta, nil
}

func isUnknownModelRPCError(err error) bool {
	var rpcErr *acp.RequestError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return strings.Contains(strings.ToLower(rpcErr.Message), "unknown model")
}

// configureSessionModel validates and selects model on a newly created or forked session, updating its config options and default thought level.
func (a *AntigravityACP) configureSessionModel(ctx context.Context, c *acpConn, s *acpSession, model string, kind sessionModelKind) error {
	offered := modelIDs(s.options)
	resolvedBg, _ := c.resolveBackgroundWithWarn(offered, a.model, a.backgroundCandidates(), a.shouldWarnBackgroundMissing)
	switch kind {
	case sessionModelBackground:
		if len(offered) > 0 {
			if resolvedBg != "" {
				model = resolvedBg
			} else {
				model = a.model
			}
		}
	case sessionModelSafeguardExplicit:
		if len(offered) > 0 && !slices.Contains(offered, model) {
			fallback := a.model
			if resolvedBg != "" {
				fallback = resolvedBg
			}
			a.warnMissingSafeguardModel(model, offered, fallback)
			model = fallback
		}
	}
	// agy offers each account the models of its plan. A model outside them fails every request alike, so it is reported as unavailable, which Claude Code shows as it is, rather than as an error worth retrying.
	if len(offered) > 0 && !slices.Contains(offered, model) {
		c.closeSessions([]*acpSession{s})
		return &translate.UnavailableError{Message: ModelNotOfferedMessage(model, offered) + " Run /neoswitch:off to continue this session on Claude."}
	}
	selected, err := c.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
		SessionId: s.id, ConfigId: acpModel, Value: acp.SessionConfigValueId(model),
	}})
	if err != nil {
		c.closeSessions([]*acpSession{s})
		if len(offered) == 0 && isUnknownModelRPCError(err) && ctx.Err() == nil {
			select {
			case <-c.conn.Done():
			default:
				acpLogger.Warn("Antigravity advertised no models and rejected model selection; upstream may be offline", "model", model, "error", err)
				return &translate.RetryableError{Message: "Antigravity could not load the account's available models (it may be offline or unable to reach Google). Check the network connection and try again, or run /neoswitch:off to continue this session on Claude."}
			}
		}
		return a.requestErrorFor(ctx, c, model, "select Antigravity model "+model, err)
	}
	s.model = model
	s.modelAck = ""
	// The options depend on the model: some models offer no xhigh thought level, for one.
	if len(selected.ConfigOptions) > 0 {
		s.options = selected.ConfigOptions
		if ack := currentConfigValue(selected.ConfigOptions, acpModel); ack != "" {
			s.modelAck = string(ack)
		}
		s.levelAck = currentConfigValue(selected.ConfigOptions, acpThoughtLevel)
	} else {
		// Some agy versions answer with an empty option list; the selection
		// acknowledgement is then unknown, never assumed.
		s.levelAck = ""
	}
	s.defaultLevel = currentConfigValue(s.options, acpThoughtLevel)
	return nil
}

// newSession opens a session answering with model. When systemPrompt is non-empty and agy advertises _meta.antigravity.systemPrompt.append, it is attached on session/new so agy pins it in the session's system prompt; it must be NeoSwitch's own text, never Claude Code's (see acpAnswerInstructions). Every newSession resolves the connection's background model against agy's advertised catalog once so background and safeguard requests pick an offered fast model without failing or falling back unnecessarily.
func (a *AntigravityACP) newSession(ctx context.Context, c *acpConn, model, systemPrompt string, kind sessionModelKind) (*acpSession, error) {
	req := acp.NewSessionRequest{Cwd: a.cwd, McpServers: []acp.McpServer{}}
	systemPrompted := c.systemPromptAppend && systemPrompt != ""
	if systemPrompted {
		meta, err := systemPromptMeta(systemPrompt)
		if err != nil {
			return nil, err
		}
		req.Meta = meta
	}
	session, err := c.conn.NewSession(ctx, req)
	if err != nil {
		return nil, a.requestError(ctx, c, "create Antigravity ACP session", err)
	}
	if session.SessionId == "" {
		return nil, errors.New("Antigravity ACP returned no session ID")
	}
	c.sessionsCreated.Add(1)
	s := &acpSession{id: session.SessionId, options: session.ConfigOptions, systemPrompted: systemPrompted}
	if err := a.configureSessionModel(ctx, c, s, model, kind); err != nil {
		return nil, err
	}
	return s, nil
}

// forkSession clones src via ACP session/fork so auxiliary or cross-model requests inherit its conversation without replaying history. agy requires _meta.antigravity.systemPrompt.append on session/fork as well to preserve pinned envelope instructions.
func (a *AntigravityACP) forkSession(ctx context.Context, c *acpConn, src *acpSession, model, systemPrompt string, kind sessionModelKind) (*acpSession, error) {
	forkCtx, cancel := context.WithTimeout(ctx, acpForkTimeout)
	defer cancel()
	req := acp.UnstableForkSessionRequest{SessionId: src.id, Cwd: a.cwd, McpServers: []acp.McpServer{}}
	systemPrompted := c.systemPromptAppend && systemPrompt != ""
	if systemPrompted {
		meta, err := systemPromptMeta(systemPrompt)
		if err != nil {
			return nil, err
		}
		req.Meta = meta
	}
	forked, err := c.conn.UnstableForkSession(forkCtx, req)
	if err != nil {
		return nil, err
	}
	if forked.SessionId == "" {
		return nil, errors.New("Antigravity ACP fork returned no session ID")
	}
	c.sessionsCreated.Add(1)
	s := &acpSession{
		id:                    forked.SessionId,
		options:               forked.ConfigOptions,
		systemPrompted:        systemPrompted,
		system:                src.system,
		systemText:            src.systemText,
		tools:                 src.tools,
		toolHashes:            maps.Clone(src.toolHashes),
		protocolKey:           src.protocolKey,
		explicitOwner:         src.explicitOwner,
		msgCount:              src.msgCount,
		tailKeys:              slices.Clone(src.tailKeys),
		prefixHashes:          slices.Clone(src.prefixHashes),
		branchMsgs:            src.branchMsgs,
		consecutiveNoEnvelope: src.consecutiveNoEnvelope,
		tailFixKind:           src.tailFixKind,
	}
	if err := a.configureSessionModel(forkCtx, c, s, model, kind); err != nil {
		return nil, err
	}
	return s, nil
}

// answerText passes the text of agy's answer to onText.
func answerText(onText func(string)) func(acp.SessionUpdate) {
	return answerUpdates(onText, nil)
}

// answerUpdates passes answer text chunks to onText and internal reasoning chunks to onThought (when non-nil).
func answerUpdates(onText, onThought func(string)) func(acp.SessionUpdate) {
	return func(update acp.SessionUpdate) {
		if chunk := update.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil && onText != nil {
			onText(chunk.Content.Text.Text)
		}
		if chunk := update.AgentThoughtChunk; chunk != nil && chunk.Content.Text != nil && onThought != nil {
			onThought(chunk.Content.Text.Text)
		}
	}
}

// prompt sends one prompt to the session and passes the session's updates to onUpdate, which runs on the SDK's notification goroutine and must not block.
func (a *AntigravityACP) prompt(ctx context.Context, c *acpConn, s *acpSession, prompt acpPiece, level acp.SessionConfigValueId, onUpdate func(acp.SessionUpdate)) (acp.PromptResponse, error) {
	// Claude Code's effort picks agy's thought level, which dominates time to first token. It is only a speed and depth hint, so it is skipped when this agy does not offer the level rather than failing the request.
	if level != "" && level != s.level && offersConfigValue(s.options, acpThoughtLevel, level) {
		if _, err := c.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: s.id, ConfigId: acpThoughtLevel, Value: level,
		}}); err != nil {
			return acp.PromptResponse{}, a.promptRPCError(ctx, c, s.model, "select Antigravity thought level "+string(level), err)
		}
		s.level = level
	}
	var watch errorLineWatch
	c.subscribe(s.id, func(update acp.SessionUpdate) {
		s.recordToolUpdate(update)
		if chunk := update.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil {
			watch.feed(chunk.Content.Text.Text)
		}
		onUpdate(update)
	})
	defer c.unsubscribe(s.id)
	blocks := append([]acp.ContentBlock{acp.TextBlock(prompt.text)}, prompt.images...)
	result, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: s.id, Prompt: blocks})
	if err == nil && result.StopReason != acp.StopReasonCancelled {
		if guardErr := a.checkGuard(c, s); guardErr != nil {
			return acp.PromptResponse{}, guardErr
		}
		if answerErr := agyAnswerError(watch.text(), s.model); answerErr != nil {
			return acp.PromptResponse{}, answerErr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpCloseTimeout)
			_ = c.conn.Cancel(cancelCtx, acp.CancelNotification{SessionId: s.id})
			cancel()
		}
		return acp.PromptResponse{}, a.promptRPCError(ctx, c, s.model, "Antigravity ACP prompt", err)
	}
	if result.StopReason == acp.StopReasonCancelled {
		return acp.PromptResponse{}, errors.New("Antigravity ACP cancelled the prompt")
	}
	return result, nil
}

// promptTraced is prompt with protocol accounting and strict effort locking.
// It selects and confirms the thought level before sending, records one
// redacted attempt per prompt, and never degrades effort in strict mode.
func (a *AntigravityACP) promptTraced(ctx context.Context, c *acpConn, s *acpSession, prompt acpPiece, level acp.SessionConfigValueId, onUpdate func(acp.SessionUpdate), opt promptTraceOptions) (acp.PromptResponse, promptAck, error) {
	req := opt.req
	strict := acpStrict(req)
	requested := acpRequestedEffort(req)
	if strict {
		if requested == "" {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonMissingEffort, protocol.StageValidation, false, 400, "invalid_request_error",
				"strict mode requires an explicit effort for every Antigravity ACP prompt; no prompt was sent")
		}
		if !acpStrictEffortMatches(requested, level) || (requested == "max" && !strings.EqualFold(string(level), "xhigh")) {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode cannot send effort %q at thought level %q", requested, level))
		}
		if req.EffortApproximate {
			key := requested
			if strings.HasPrefix(key, "budget_tokens") {
				key = "budget_tokens"
			}
			if !req.Approvals.AllowsEffort(key) {
				return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortApproximationDenied, protocol.StageValidation, false, 400, "invalid_request_error",
					fmt.Sprintf("strict mode cannot send approximate effort %q without approval", requested))
			}
		}
		if level == "" {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode cannot honor effort %q without an explicit thought level", requested))
		}
		if !offersConfigValue(s.options, acpThoughtLevel, level) {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode cannot honor effort %q: model %q does not offer thought level %q", requested, s.model, level))
		}
	}
	setAttempted := false
	selectedOK := false
	if level != "" && level != s.level && offersConfigValue(s.options, acpThoughtLevel, level) {
		setAttempted = true
		selection, err := c.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: s.id, ConfigId: acpThoughtLevel, Value: level,
		}})
		if err != nil {
			if strict {
				cause := a.promptRPCError(ctx, c, s.model, "select Antigravity thought level "+string(level), err)
				perr := protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
					fmt.Sprintf("failed to select effort %q before generation: %v", requested, err))
				perr.Cause = cause
				return acp.PromptResponse{}, promptAck{}, perr
			}
			if opt.degradeAllowed == nil || *opt.degradeAllowed {
				if opt.degradeAllowed != nil {
					*opt.degradeAllowed = false
				}
				if req.Trace != nil {
					req.Trace.AddDiagnostic(protocol.Diagnostic{
						Code: protocol.ReasonEffortDegraded, Stage: protocol.StageUpstream,
						Message:  fmt.Sprintf("could not apply requested effort %q; continuing at session effort %q (single pre-output degradation)", requested, acpSentEffortLabel(s.level, s.level != "")),
						Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded,
					})
				}
				acpLogger.Warn("Antigravity could not select thought level; continuing with the session's current effort", "level", level, "error", err)
			}
			// Compat keeps the old best-effort behavior after one reported degradation.
		} else {
			ackLevel := currentConfigValue(selection.ConfigOptions, acpThoughtLevel)
			if strict {
				if ackLevel == "" {
					return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
						fmt.Sprintf("upstream did not confirm effort %q: session/set_config_option returned no thought_level value", requested))
				}
				if ackLevel != level {
					return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
						fmt.Sprintf("upstream acknowledged effort %q instead of requested %q", ackLevel, requested))
				}
				s.level = level
				s.levelAck = ackLevel
			} else if ackLevel != "" && ackLevel != level {
				if req.Trace != nil {
					req.Trace.AddDiagnostic(protocol.Diagnostic{
						Code: protocol.ReasonEffortDegraded, Stage: protocol.StageUpstream,
						Message:  fmt.Sprintf("upstream acknowledged thought level %q instead of requested effort %q; compat mode continued with the acknowledged level", ackLevel, requested),
						Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded,
					})
				}
				acpLogger.Warn("Antigravity acknowledged a different thought level than requested", "requested", level, "acknowledged", ackLevel)
				// Track the acknowledged value so later prompts know the session's
				// actual level and attempt to restore the requested one.
				s.level = ackLevel
				s.levelAck = ackLevel
			} else {
				s.level = level
				s.levelAck = ackLevel
			}
			selectedOK = true
		}
	} else if level != "" && !offersConfigValue(s.options, acpThoughtLevel, level) {
		if strict {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageValidation, false, 400, "invalid_request_error",
				fmt.Sprintf("strict mode cannot honor effort %q: model %q does not offer thought level %q", requested, s.model, level))
		}
		if req.Trace != nil {
			req.Trace.AddDiagnostic(protocol.Diagnostic{
				Code: protocol.ReasonEffortDegraded, Stage: protocol.StageValidation,
				Message:  fmt.Sprintf("requested effort %q is not offered by model %q; upstream uses session effort %q", requested, s.model, acpSentEffortLabel(s.level, s.level != "")),
				Severity: "warning", ReasonCode: protocol.ReasonEffortDegraded,
			})
		}
	}
	if strict {
		if err := acpCheckSelectionAck(req.Trace, s); err != nil {
			return acp.PromptResponse{}, promptAck{}, err
		}
		confirm := s.levelAck
		if confirm == "" && !setAttempted {
			confirm = currentConfigValue(s.options, acpThoughtLevel)
		}
		if confirm == "" {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
				fmt.Sprintf("strict mode could not confirm effort %q: no upstream acknowledgement", requested))
		}
		if confirm != level {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
				fmt.Sprintf("strict mode effort %q was not confirmed: upstream reports %q", requested, confirm))
		}
		if s.level != level {
			return acp.PromptResponse{}, promptAck{}, protocol.Errorf(protocol.ReasonEffortUnavailable, protocol.StageUpstream, false, 502, "api_error",
				fmt.Sprintf("strict mode effort %q was not selected on the session", requested))
		}
	}
	ackEffort := acpEffortValue(s.levelAck)
	if ackEffort == "" {
		ackEffort = acpEffortValue(currentConfigValue(s.options, acpThoughtLevel))
	}
	ack := promptAck{model: s.modelAck, effort: ackEffort}
	sentEffort := acpSentEffortLabel(level, level != "")
	if level == "" || (setAttempted && !selectedOK) {
		sentEffort = acpSentEffortLabel(s.level, s.level != "")
	}
	ack.sentEffort = sentEffort
	attemptID, finish := acpRecordPromptAttempt(s, opt, level, level != "", ack, nil)
	ack.AttemptID = attemptID

	var watch errorLineWatch
	c.subscribe(s.id, func(update acp.SessionUpdate) {
		s.recordToolUpdate(update)
		if chunk := update.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil {
			watch.feed(chunk.Content.Text.Text)
		}
		onUpdate(update)
	})
	defer c.unsubscribe(s.id)
	blocks := append([]acp.ContentBlock{acp.TextBlock(prompt.text)}, prompt.images...)
	result, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: s.id, Prompt: blocks})
	if err == nil && result.StopReason != acp.StopReasonCancelled {
		if guardErr := a.checkGuard(c, s); guardErr != nil {
			finish(nil, guardErr)
			return acp.PromptResponse{}, ack, guardErr
		}
		if answerErr := agyAnswerError(watch.text(), s.model); answerErr != nil {
			finish(nil, answerErr)
			return acp.PromptResponse{}, ack, answerErr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpCloseTimeout)
			_ = c.conn.Cancel(cancelCtx, acp.CancelNotification{SessionId: s.id})
			cancel()
		}
		wrapped := a.promptRPCError(ctx, c, s.model, "Antigravity ACP prompt", err)
		finish(nil, wrapped)
		return acp.PromptResponse{}, ack, wrapped
	}
	if result.StopReason == acp.StopReasonCancelled {
		cancelErr := errors.New("Antigravity ACP cancelled the prompt")
		finish(nil, cancelErr)
		return acp.PromptResponse{}, ack, cancelErr
	}
	finish(&result, nil)
	return result, ack, nil
}

// errorLineWatch keeps a prompt's answer text only while it can still be agy's error line (see agyErrorAnswer), so ordinary answers are not copied. Chunks arrive on the SDK's notification goroutine; text is read after Prompt returns.
type errorLineWatch struct {
	mu      sync.Mutex
	decided bool
	keep    bool
	answer  strings.Builder
}

func (w *errorLineWatch) feed(chunk string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.decided {
		w.answer.WriteString(chunk)
		trimmed := strings.TrimLeftFunc(w.answer.String(), unicode.IsSpace)
		if trimmed == "" || strings.HasPrefix(agyErrorMark, trimmed) && trimmed != agyErrorMark {
			return
		}
		w.decided, w.keep = true, strings.HasPrefix(trimmed, agyErrorMark)
		if !w.keep {
			w.answer.Reset()
		}
		return
	}
	if w.keep {
		w.answer.WriteString(chunk)
	}
}

func (w *errorLineWatch) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.keep {
		return ""
	}
	return w.answer.String()
}

// requestError turns a failed ACP call into the error the proxy reports. A context error is returned as such so the server maps a deadline to 504. When a deadline passes, or an answer is cancelled because no request waits for it anymore, while agy has produced no output for any session in acpStuckAfter, agy is treated as stuck and restarted, so one wedged process cannot fail every later request. A slow request on a working agy only cancels its own session.
//
// Other failures reach Claude Code as plain sentences: the JSON-RPC error agy sent goes to the daemon log only. An agy that exited or asks for authentication cannot answer any request, so it is reported as unavailable, which Claude Code does not retry.
func (a *AntigravityACP) requestError(ctx context.Context, c *acpConn, action string, err error) error {
	return a.requestErrorFor(ctx, c, a.model, action, err)
}

// staleACPSessionError marks an RPC or error-line failure indicating agy or Google rejected a reused session or its upstream entity (e.g. expired, unknown, or NOT_FOUND 404), carrying the translated error to return if no retry is permitted. When fromErrorLine is true, the error arrived via agy's warning line, which envelopeDecoder buffered without streaming text to Claude Code.
type staleACPSessionError struct {
	wrapped       error
	fromErrorLine bool
}

func (e *staleACPSessionError) Error() string { return e.wrapped.Error() }
func (e *staleACPSessionError) Unwrap() error { return e.wrapped }

var staleSessionPattern = regexp.MustCompile(`(?i)(?:session[^\n]{0,40}(?:not found|unknown|expired|closed|does not exist|invalid)|(?:not found|unknown|expired|closed|does not exist|invalid)[^\n]{0,40}session)`)

func isStaleSessionRPCError(err error, model string) bool {
	var rpcErr *acp.RequestError
	if !errors.As(err, &rpcErr) || rpcErr.Code == acpAuthRequired {
		return false
	}
	if agyRefusal(rpcErr, model) != nil {
		return false
	}
	for _, reason := range append([]string{rpcErr.Message}, jsonStrings(rpcErr.Data)...) {
		if staleSessionPattern.MatchString(reason) {
			return true
		}
	}
	return false
}

func (a *AntigravityACP) promptRPCError(ctx context.Context, c *acpConn, model, action string, err error) error {
	translated := a.requestErrorFor(ctx, c, model, action, err)
	if ctx.Err() == nil {
		select {
		case <-c.conn.Done():
		default:
			if isStaleSessionRPCError(err, model) {
				return &staleACPSessionError{wrapped: translated}
			}
		}
	}
	return translated
}

// requestErrorFor is requestError for a request answered by model, which a used-up quota names.
func (a *AntigravityACP) requestErrorFor(ctx context.Context, c *acpConn, model, action string, err error) error {
	select {
	case <-c.conn.Done():
		a.discard(c)
		return a.retryable(fmt.Errorf("%s: agy exited unexpectedly: %w", action, err))
	default:
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if (errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(context.Cause(ctx), errTurnAbandoned)) && c.quietFor(acpStuckAfter) {
			a.discard(c)
		}
		return fmt.Errorf("%s: %w", action, ctxErr)
	}
	var rpcErr *acp.RequestError
	if errors.As(err, &rpcErr) && rpcErr.Code == acpAuthRequired {
		// A signed-out agy is replaced, so the first request after the user signs in again starts one that reads the new sign-in.
		a.discard(c)
		return a.signedOut(fmt.Errorf("%s: %w", action, err))
	}
	acpLogger.Warn("Antigravity request failed", "action", action, "error", err)
	if errors.As(err, &rpcErr) {
		if classified := agyRefusal(rpcErr, model); classified != nil {
			return classified
		}
	}
	return &translate.UpstreamError{Reason: "Antigravity could not answer this request. Try again; if it keeps failing, run /neoswitch:status, or run /neoswitch:off to continue this session on Claude."}
}

// agy reports why Google refused a request in the text of its JSON-RPC error. These patterns sort the reasons Claude Code must handle differently: a used-up quota, which retrying cannot fix; a rate limit, which passes; a conversation too long for the model, which compaction fixes.
var (
	agyQuotaPattern     = regexp.MustCompile(`(?i)exhausted your quota|quota (?:has been |was )?exceeded|exceeded your (?:current )?quota|out of credits|usage limit reached|insufficient credits|quota reached`)
	agyRateLimitPattern = regexp.MustCompile(`(?i)resource[_ ]exhausted|rate[ _-]?limit|too many requests|\b429\b`)
	agyTooLongPattern   = regexp.MustCompile(`(?i)prompt is too long|too many tokens|context (?:window|length)|input token count .*exceeds|exceeds the maximum`)
)

// agyRefusal turns an agy error that says why Google refused the request into the error Claude Code should show, or returns nil. The reason is quoted in agy's own words, which can name when a quota resets; it is taken from the error message, or from a string in its data, never the JSON itself.
func agyRefusal(rpcErr *acp.RequestError, model string) error {
	return refusalFor(append([]string{rpcErr.Message}, jsonStrings(rpcErr.Data)...), model)
}

// refusalFor is agyRefusal for the reasons agy gave, in its own words.
func refusalFor(reasons []string, model string) error {
	find := func(pattern *regexp.Regexp) string {
		for _, reason := range reasons {
			if pattern.MatchString(reason) {
				return shorten(strings.TrimSpace(reason), 300)
			}
		}
		return ""
	}
	if reason := find(agyQuotaPattern); reason != "" {
		return &translate.UnavailableError{Message: fmt.Sprintf("Your Google account has used up its Antigravity quota for %s. Antigravity said: %q. Wait until the quota resets, or run /neoswitch:off to continue this session on Claude.", model, reason)}
	}
	if reason := find(agyTooLongPattern); reason != "" {
		return &translate.UnavailableError{Message: fmt.Sprintf("prompt is too long: Antigravity said: %q. Run /compact to shorten the conversation.", reason)}
	}
	if reason := find(agyRateLimitPattern); reason != "" {
		return &translate.RateLimitError{Message: fmt.Sprintf("Antigravity is limiting how many requests your Google account can send. Antigravity said: %q. Wait a minute and try again, or run /neoswitch:off to continue this session on Claude.", reason)}
	}
	return nil
}

// agyErrorAnswer matches an answer that is nothing but the error line agy prints when Google refused the turn, such as "⚠ RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota).". agy ends such a turn normally (stop reason end_turn) and sends the line as the agent's message, not as a JSON-RPC error, so without this check it would reach Claude Code as the model's answer: never retried, and kept in the conversation as if the model had said it.
// agyErrorMark opens agy's error line; a chunk may end inside its bytes.
const agyErrorMark = "⚠"

var (
	agyErrorAnswer = regexp.MustCompile(`(?s)^⚠\x{FE0F}?\s*(.+)$`)
	agyErrorCode   = regexp.MustCompile(`\(code (\d{3})\)`)
)

// agyAnswerError returns the error an answer made of agy's error line stands for, or nil for any other answer. The reason is classified like a JSON-RPC error first, and the HTTP code agy names decides the rest. A rate limit is marked as already retried, because agy retried the turn before writing the line.
// Not every line names a code: a used-up plan quota reads "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 36m46s." (agy, 2026-12-02), so a line without one counts only when its words are a known refusal; any other answer that starts with the sign is the model's.
func agyAnswerError(answer, model string) error {
	match := agyErrorAnswer.FindStringSubmatch(strings.TrimSpace(answer))
	if match == nil {
		return nil
	}
	reason := shorten(strings.TrimSpace(match[1]), 300)
	classified := refusalFor([]string{reason}, model)
	code := 0
	if codeMatch := agyErrorCode.FindStringSubmatch(reason); codeMatch != nil {
		code, _ = strconv.Atoi(codeMatch[1])
	} else if classified == nil {
		return nil
	}
	acpLogger.Warn("Antigravity answered with an error instead of an answer", "reason", reason)
	var rateLimited *translate.RateLimitError
	if errors.As(classified, &rateLimited) || classified == nil && code == http.StatusTooManyRequests {
		// agy writes this line only after retrying the turn itself for about two minutes (2m19s-2m21s in three refusals on 2026-11-27, while small requests went through), so Claude Code's own ten retries would keep the user waiting some twenty minutes for the same refusal.
		return &translate.RateLimitError{Retried: true, Message: fmt.Sprintf("Google is limiting requests to this model for now, and Antigravity already retried for a couple of minutes. Antigravity said: %q. Try again in a few minutes, or run /neoswitch:off to continue this session on Claude.", reason)}
	}
	if classified != nil {
		return classified
	}
	switch {
	case code == http.StatusNotFound:
		return &staleACPSessionError{
			fromErrorLine: true,
			wrapped:       &translate.RetryableError{Message: fmt.Sprintf("Google could not find the upstream session or entity for this request. Antigravity said: %q. Retrying.", reason)},
		}
	case code >= 500:
		return &translate.RetryableError{Message: fmt.Sprintf("Google could not answer this request for now. Antigravity said: %q. Try again in a moment, or run /neoswitch:off to continue this session on Claude.", reason)}
	default:
		return &translate.UnavailableError{Message: fmt.Sprintf("Google refused this request. Antigravity said: %q. Run /neoswitch:status to check the account, or run /neoswitch:off to continue this session on Claude.", reason)}
	}
}

// jsonStrings returns the string values in a JSON document, in order.
func jsonStrings(raw json.RawMessage) []string {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			for _, key := range keys {
				walk(v[key])
			}
		}
	}
	walk(value)
	return out
}

// shorten cuts s to at most n characters, marking the cut.
func shorten(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// unguardedError is what every request gets once agy ran a tool without the tool guard.
var unguardedError = &translate.UnavailableError{Message: "NeoSwitch stopped using Antigravity in this session: Antigravity ran one of its own tools without going through NeoSwitch's tool guard, which keeps every tool in Claude Code under its permission rules. Update the NeoSwitch plugin, or run /neoswitch:off to continue this session on Claude."}

// checkGuard compares the tool calls agy reported for a session with the decisions the tool guard recorded for it. Fewer decisions mean agy ran a tool without asking the guard; the Antigravity route then stops for the rest of the daemon's life, as it can no longer keep tools in Claude Code.
func (a *AntigravityACP) checkGuard(c *acpConn, s *acpSession) error {
	calls := s.toolCallCount()
	if calls == 0 {
		return nil
	}
	if decisions := guardDecisions(c.workspace, string(s.id)); decisions < calls {
		a.unguarded.Store(true)
		acpLogger.Error("Antigravity ran a tool without NeoSwitch's tool guard; the Antigravity route is stopped", "error", errUnguarded, "tool_calls", calls, "decisions", decisions, "workspace", c.workspace)
		a.discardAll(c)
		return unguardedError
	}
	return nil
}

// acpUnavailableMessage is what Claude Code shows when agy cannot serve any request: it did not start, did not finish the handshake, exited, or asks for a sign-in.
const acpUnavailableMessage = "NeoSwitch could not start Google's Antigravity command-line tool (agy). Run /neoswitch:login, which installs or repairs it, or run /neoswitch:off to continue this session on Claude."

// acpRetryMessage is shown only when every retry of a transient agy failure failed.
const acpRetryMessage = "Google's Antigravity command-line tool (agy) stopped or did not start in time, and NeoSwitch could not get it answering again. Try again in a moment; if it keeps happening, run /neoswitch:status, or run /neoswitch:off to continue this session on Claude."

// unavailable logs the cause, which can hold raw JSON-RPC text, and returns the plain error the proxy reports. While a sign-in by code waits, the message gives its link and the step that finishes it.
// retryable reports an agy failure the next request is likely to fix: agy crashed, or its handshake timed out on a cold start. Claude Code retries it; answering it as unavailable would stop the session on a hiccup.
func (a *AntigravityACP) retryable(cause error) error {
	acpLogger.Warn("Antigravity failed, retrying", "error", cause)
	return &translate.RetryableError{Message: acpRetryMessage}
}

func (a *AntigravityACP) unavailable(cause error) error {
	acpLogger.Warn("Antigravity unavailable", "error", cause)
	return &translate.UnavailableError{Message: acpUnavailableMessage}
}

// signedOut is unavailable for an agy that refused a request for want of a sign-in. When a sign-in waits for its code, the message carries the link: a session routed to a signed-out agy cannot answer, so its model can never show the user that link, while Claude Code shows this message as it is.
func (a *AntigravityACP) signedOut(cause error) error {
	if a.PendingSignIn != nil {
		if link := a.PendingSignIn(); link != "" {
			acpLogger.Warn("Antigravity signed out", "error", cause)
			return &translate.UnavailableError{Message: "Antigravity cannot answer until you finish signing in. Open this link in a browser on any device, sign in with Google, then run /neoswitch:login followed by the code the page shows:\n\n" + link}
		}
	}
	return a.unavailable(cause)
}

var (
	// ephemeralMaxSessions caps sessions created on one ephemeral agy process before graceful retirement.
	ephemeralMaxSessions int64 = 100
	// ephemeralIdleTimeout closes an idle ephemeral agy process so idle or non-Auto-Mode periods hold zero extra RAM.
	ephemeralIdleTimeout = 10 * time.Minute
	// mainIdleRecycleMinSessions is the minimum session count before an idle main agy whose sessions have all expired is recycled.
	mainIdleRecycleMinSessions int64 = 100
	// mainHardMaxSessions bounds total sessions created on one main agy process so leaked FDs stay well below macOS defaults.
	mainHardMaxSessions int64 = 300
	// mainIdleCloseDelay closes an idle main agy once all main sessions have expired and sessionsCreated >= mainIdleRecycleMinSessions.
	mainIdleCloseDelay = acpMainIdleTimeout + time.Minute
)

func (a *AntigravityACP) signedInStamp() time.Time {
	if a.SignedInAt == nil {
		return time.Time{}
	}
	return a.SignedInAt()
}

func (a *AntigravityACP) trackDraining(c *acpConn) {
	a.drainingMu.Lock()
	if a.draining == nil {
		a.draining = make(map[*acpConn]struct{})
	}
	a.draining[c] = struct{}{}
	a.drainingMu.Unlock()
}

func (a *AntigravityACP) untrackDraining(c *acpConn) {
	a.drainingMu.Lock()
	delete(a.draining, c)
	a.drainingMu.Unlock()
}

func (a *AntigravityACP) retireConn(c *acpConn) {
	a.trackDraining(c)
	c.retire()
}

func (a *AntigravityACP) touchMainSession(ccSession string) {
	if ccSession == "" {
		return
	}
	a.mu.Lock()
	mainConn := a.conn
	a.mu.Unlock()
	if mainConn != nil {
		mainConn.touchMain(ccSession)
	}
}

// connection returns the running main stateful agy, starting and initializing one when there is none, the previous one exited, sign-in changed, or recycle thresholds were met.
func (a *AntigravityACP) connection(ctx context.Context) (*acpConn, error) {
	return a.acquireSlot(ctx, &a.mu, &a.conn, func(c *acpConn, now time.Time) bool {
		created := c.sessionsCreated.Load()
		if mainHardMaxSessions > 0 && created >= mainHardMaxSessions {
			return true
		}
		if mainIdleRecycleMinSessions > 0 && created >= mainIdleRecycleMinSessions {
			c.mu.Lock()
			recycle := c.active == 0 && c.allIdleExpiredLocked(now)
			c.mu.Unlock()
			return recycle
		}
		return false
	}, mainIdleCloseDelay, func(target *acpConn, gen uint64) {
		a.mu.Lock()
		if a.conn != target {
			a.mu.Unlock()
			return
		}
		now := time.Now()
		target.mu.Lock()
		if target.retired || target.active != 0 || target.idleGen != gen || (mainIdleRecycleMinSessions > 0 && target.sessionsCreated.Load() < mainIdleRecycleMinSessions) || !target.allIdleExpiredLocked(now) {
			target.mu.Unlock()
			a.mu.Unlock()
			return
		}
		target.retired = true
		if target.idleTimer != nil {
			target.idleTimer.Stop()
			target.idleTimer = nil
		}
		target.mu.Unlock()
		a.conn = nil
		a.mu.Unlock()
		_ = target.close()
	})
}

// ephemeralConnection returns the dedicated recyclable agy used for stateless one-shot Auto Mode safety checks.
func (a *AntigravityACP) ephemeralConnection(ctx context.Context) (*acpConn, error) {
	return a.acquireSlot(ctx, &a.ephMu, &a.ephemeralConn, func(c *acpConn, _ time.Time) bool {
		return ephemeralMaxSessions > 0 && c.sessionsCreated.Load() >= ephemeralMaxSessions
	}, ephemeralIdleTimeout, func(target *acpConn, gen uint64) {
		a.ephMu.Lock()
		if a.ephemeralConn != target {
			a.ephMu.Unlock()
			return
		}
		target.mu.Lock()
		if target.retired || target.active != 0 || target.idleGen != gen {
			target.mu.Unlock()
			a.ephMu.Unlock()
			return
		}
		target.retired = true
		if target.idleTimer != nil {
			target.idleTimer.Stop()
			target.idleTimer = nil
		}
		target.mu.Unlock()
		a.ephemeralConn = nil
		a.ephMu.Unlock()
		_ = target.close()
	})
}

func (a *AntigravityACP) acquireSlot(ctx context.Context, slotMu *sync.Mutex, slot **acpConn, shouldRecycle func(*acpConn, time.Time) bool, idleTimeout time.Duration, onIdle func(*acpConn, uint64)) (*acpConn, error) {
	slotMu.Lock()
	defer slotMu.Unlock()
	if c := *slot; c != nil {
		select {
		case <-c.conn.Done():
			*slot = nil
			_ = c.close()
		default:
			signedIn := a.signedInStamp()
			needsSignInRetire := !signedIn.IsZero() && c.started.Before(signedIn)
			if !needsSignInRetire && (shouldRecycle == nil || !shouldRecycle(c, time.Now())) {
				c.acquire()
				return c, nil
			}
			// Requests already on it finish cleanly; an idle connection exits before the replacement starts.
			*slot = nil
			a.retireConn(c)
		}
	}
	c, err := startACP(a.path, a.agent, a.cwd)
	if err != nil {
		return nil, a.unavailable(err)
	}
	init, err := c.initialize(ctx, acp.ClientCapabilities{})
	if err != nil {
		_ = c.close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("initialize Antigravity ACP: %w", ctxErr)
		}
		return nil, a.retryable(fmt.Errorf("initialize Antigravity ACP: %w", err))
	}
	c.imagePrompts = init.AgentCapabilities.PromptCapabilities.Image
	c.systemPromptAppend = supportsSystemPromptAppend(init)
	c.sessionFork = init.AgentCapabilities.SessionCapabilities.Fork != nil
	c.idleTimeout = idleTimeout
	c.onIdle = onIdle
	c.onClose = a.untrackDraining
	*slot = c
	c.acquire()
	return c, nil
}

// supportsSystemPromptAppend reports whether agy advertised _meta.antigravity.systemPrompt.append: true in its initialize response (on agentCapabilities._meta or top-level _meta).
func supportsSystemPromptAppend(init acp.InitializeResponse) bool {
	check := func(meta acp.Meta) bool {
		var ag struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		}
		return meta.Get("antigravity", &ag) == nil && ag.SystemPrompt.Append
	}
	return check(init.AgentCapabilities.Meta) || check(init.Meta)
}

// discard stops c if it is still the current main or ephemeral connection; requests already holding it fail and the next request starts a new agy.
func (a *AntigravityACP) discard(c *acpConn) {
	a.mu.Lock()
	if a.conn == c {
		a.conn = nil
	}
	a.mu.Unlock()
	a.ephMu.Lock()
	if a.ephemeralConn == c {
		a.ephemeralConn = nil
	}
	a.ephMu.Unlock()
	_ = c.close()
}

// discardAll stops both the main and ephemeral connections (plus c if already rotated), used when checkGuard stops the Antigravity route permanently.
func (a *AntigravityACP) discardAll(c *acpConn) {
	a.mu.Lock()
	mainConn := a.conn
	a.conn = nil
	a.mu.Unlock()
	a.ephMu.Lock()
	ephConn := a.ephemeralConn
	a.ephemeralConn = nil
	a.ephMu.Unlock()
	if mainConn != nil {
		_ = mainConn.close()
	}
	if ephConn != nil && ephConn != mainConn {
		_ = ephConn.close()
	}
	if c != nil && c != mainConn && c != ephConn {
		_ = c.close()
	}
}

// acpInitializeTimeout bounds the ACP handshake with a new agy. A working agy answers it at once; one that hangs (a broken update, a prompt waiting for input) would otherwise hold the request silently for the whole upstream timeout. Generation itself is not limited by it.
var acpInitializeTimeout = 30 * time.Second

const (
	// acpAuthRequired is the ACP error code for a request that needs the user to authenticate first.
	acpAuthRequired = -32000
	// acpCloseTimeout bounds the session/close and session/cancel messages sent after a request has ended.
	acpCloseTimeout = 5 * time.Second
	// acpForkTimeout bounds a local session/fork RPC before falling back to a fresh session.
	acpForkTimeout = 10 * time.Second
	// acpStuckAfter is how long agy must have been silent on every session before a timed-out request restarts it.
	acpStuckAfter = time.Minute
	// acpThoughtLevel is agy's session config option for reasoning depth (low, medium, high, xhigh).
	acpThoughtLevel acp.SessionConfigId = "thought_level"
	// acpModel is agy's session config option for the model that answers the session.
	acpModel acp.SessionConfigId = "model"
)

// offersConfigValue reports whether a session's select option id offers value.
func offersConfigValue(options []acp.SessionConfigOption, id acp.SessionConfigId, value acp.SessionConfigValueId) bool {
	for _, choice := range configValues(options, id) {
		if choice == value {
			return true
		}
	}
	return false
}

// currentConfigValue returns the advertised currentValue of select option id, or "" when absent.
func currentConfigValue(options []acp.SessionConfigOption, id acp.SessionConfigId) acp.SessionConfigValueId {
	for _, option := range options {
		if option.Select != nil && option.Select.Id == id {
			return option.Select.CurrentValue
		}
	}
	return ""
}

// modelIDs returns the models a new session offers, in agy's order.
func modelIDs(options []acp.SessionConfigOption) []string {
	values := configValues(options, acpModel)
	models := make([]string, len(values))
	for i, value := range values {
		models[i] = string(value)
	}
	return models
}

// ModelNotOfferedMessage says that the account's Antigravity plan lacks model, naming the models it has and how to pick one.
func ModelNotOfferedMessage(model string, offered []string) string {
	return fmt.Sprintf("Your Google account's Antigravity plan does not offer %s, so Antigravity cannot answer with it. It offers %s. To use one of them, set GEMINI_MODEL to it before starting Claude Code.", model, strings.Join(offered, ", "))
}

// configValues returns the values a session's select option id offers, grouped or not, in the order the agent lists them.
func configValues(options []acp.SessionConfigOption, id acp.SessionConfigId) []acp.SessionConfigValueId {
	var values []acp.SessionConfigValueId
	for _, option := range options {
		if option.Select == nil || option.Select.Id != id {
			continue
		}
		if ungrouped := option.Select.Options.Ungrouped; ungrouped != nil {
			for _, choice := range *ungrouped {
				values = append(values, choice.Value)
			}
		}
		if grouped := option.Select.Options.Grouped; grouped != nil {
			for _, group := range *grouped {
				for _, choice := range group.Options {
					values = append(values, choice.Value)
				}
			}
		}
	}
	return values
}

// acpLogger receives the SDK's connection diagnostics, which end up in the daemon log. Some of them carry the raw JSON-RPC line, which can hold prompt or answer text; that attribute is dropped because NeoSwitch logs no conversation content.
var acpLogger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
	Level: slog.LevelWarn,
	ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
		if attr.Key == "raw" {
			return slog.Attr{}
		}
		return attr
	},
}))

// acpConn is one running `agy acp` process and the client side of its ACP connection.
type acpConn struct {
	cmd *exec.Cmd
	// workspace is the folder agy runs in, which holds the tool guard's records.
	workspace          string
	conn               *acp.ClientSideConnection
	imagePrompts       bool
	systemPromptAppend bool
	sessionFork        bool

	started time.Time

	mu    sync.Mutex
	cond  *sync.Cond
	sinks map[acp.SessionId]func(acp.SessionUpdate)
	// idle holds answered sessions waiting for the next request of their conversation.
	idle []*acpSession
	// active counts the requests using the connection; activeOwners tracks in-flight requests per session owner for reuse-miss concurrency diagnostics; a retired one closes when the last of them ends.
	active       int
	activeOwners map[string]int
	retired      bool
	// idleGen and idleTimer coordinate idle process shutdown without ABA races against acquire/release.
	idleGen     uint64
	idleTimer   *time.Timer
	idleTimeout time.Duration
	onIdle      func(*acpConn, uint64)
	onClose     func(*acpConn)
	// bgResolved, bgModel, bgMissing cache the resolved background model for this agy process/account, resetting cleanly on restart or account switch.
	bgResolved bool
	bgModel    string
	bgMissing  bool
	// sessionsCreated counts every session/new and session/fork issued to this agy process to bound per-session FD and heap retention.
	sessionsCreated atomic.Int64
	// lastUpdate is when agy last sent a session update for any session, in Unix nanoseconds; zero means never.
	lastUpdate atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

var _ acp.Client = (*acpConn)(nil)

// acpEnv is the environment agy runs with: NeoSwitch's own, minus Claude Code's variables. agy signs in through its own keyring profile and never needs them, and they can hold an Anthropic API key or the token of the Claude Code session that ran /neoswitch:login.
func acpEnv(environ []string) []string {
	env := make([]string, 0, len(environ))
	for _, kv := range environ {
		if strings.HasPrefix(kv, "ANTHROPIC_") || strings.HasPrefix(kv, "CLAUDE_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func startACP(path, agent, cwd string) (*acpConn, error) {
	return startACPWithGuard(path, agent, cwd, true)
}

func startProbeACP(path, agent, cwd string) (*acpConn, error) {
	return startACPWithGuard(path, agent, cwd, false)
}

func startACPWithGuard(path, agent, cwd string, install bool) (*acpConn, error) {
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return nil, fmt.Errorf("prepare the Antigravity workspace: %w", err)
	}
	if install {
		if err := installToolGuard(cwd); err != nil {
			return nil, fmt.Errorf("install the Antigravity tool guard: %w", err)
		}
	} else {
		if err := ensureToolGuard(cwd); err != nil {
			return nil, fmt.Errorf("install the Antigravity tool guard: %w", err)
		}
	}
	cmd := exec.Command(path, "acp", "--agent", agent)
	cmd.Dir = cwd
	cmd.Env = acpEnv(os.Environ())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("start Antigravity ACP: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("start Antigravity ACP: %w", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Antigravity ACP: %w", err)
	}
	c := &acpConn{cmd: cmd, workspace: cwd, started: time.Now(), sinks: map[acp.SessionId]func(acp.SessionUpdate){}}
	c.cond = sync.NewCond(&c.mu)
	c.conn = acp.NewClientSideConnection(c, stdin, stdout)
	c.conn.SetLogger(acpLogger)
	return c, nil
}

// initialize performs the ACP handshake within acpInitializeTimeout.
func (c *acpConn) initialize(ctx context.Context, capabilities acp.ClientCapabilities) (acp.InitializeResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, acpInitializeTimeout)
	defer cancel()
	return c.conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion:    acp.ProtocolVersionNumber,
		ClientCapabilities: capabilities,
		ClientInfo:         &acp.Implementation{Name: "neoswitch", Version: "1"},
	})
}

func (c *acpConn) close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		if c.idleTimer != nil {
			c.idleTimer.Stop()
			c.idleTimer = nil
		}
		onClose := c.onClose
		c.mu.Unlock()
		if c.cmd != nil && c.cmd.Process != nil {
			if err := c.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				c.closeErr = err
			}
			_ = c.cmd.Wait()
		}
		if onClose != nil {
			onClose(c)
		}
	})
	return c.closeErr
}

// quietFor reports whether agy has sent no session update for d.
func (c *acpConn) quietFor(d time.Duration) bool {
	last := c.lastUpdate.Load()
	return last == 0 || time.Since(time.Unix(0, last)) > d
}

func (c *acpConn) subscribe(sid acp.SessionId, sink func(acp.SessionUpdate)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sinks[sid] = sink
}

func (c *acpConn) acquire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active++
	c.idleGen++
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}

func (c *acpConn) trackOwner(owner string) {
	if owner == "" {
		return
	}
	c.mu.Lock()
	if c.activeOwners == nil {
		c.activeOwners = make(map[string]int)
	}
	c.activeOwners[owner]++
	c.mu.Unlock()
}

func (c *acpConn) untrackOwner(owner string) {
	if owner == "" {
		return
	}
	c.mu.Lock()
	if n := c.activeOwners[owner]; n <= 1 {
		delete(c.activeOwners, owner)
	} else {
		c.activeOwners[owner] = n - 1
	}
	c.mu.Unlock()
}

// missSnapshot captures privacy-safe concurrency and idle-pool counts for new_session multi-prompt diagnostics when claimWithRoles did not run or was reset.
func (c *acpConn) missSnapshot(owner string, reqMsgs int) keyMismatchDetail {
	c.mu.Lock()
	defer c.mu.Unlock()
	parent := parentOwnerFor(owner)
	parentIdleMsgs := 0
	if parent != "" {
		for _, s := range c.idle {
			if s.owner == parent && s.msgCount > parentIdleMsgs {
				parentIdleMsgs = s.msgCount
			}
		}
	}
	return keyMismatchDetail{
		reqMsgs:        reqMsgs,
		active:         c.active,
		idleSessions:   len(c.idle),
		ownerActive:    owner != "" && c.activeOwners[owner] > 1,
		parentActive:   parent != "" && c.activeOwners[parent] > 0,
		parentIdleMsgs: parentIdleMsgs,
	}
}

func (c *acpConn) release() {
	c.mu.Lock()
	c.active--
	closeNow := c.retired && c.active == 0
	if !closeNow && c.active == 0 && !c.retired && c.onIdle != nil && c.idleTimeout > 0 {
		c.idleGen++
		gen := c.idleGen
		if c.idleTimer != nil {
			c.idleTimer.Stop()
		}
		onIdle := c.onIdle
		c.idleTimer = time.AfterFunc(c.idleTimeout, func() {
			onIdle(c, gen)
		})
	}
	c.mu.Unlock()
	if closeNow {
		_ = c.close()
	}
}

// retire closes the connection once no request uses it.
func (c *acpConn) retire() {
	c.mu.Lock()
	c.retired = true
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	idle := c.active == 0
	c.mu.Unlock()
	if idle {
		_ = c.close()
	}
}

func (c *acpConn) unsubscribe(sid acp.SessionId) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sinks, sid)
}

// resolveBackground selects the first offered model from candidates (excluding main) once per connection.
func (c *acpConn) resolveBackground(offered []string, main string, candidates []string) (string, bool) {
	return c.resolveBackgroundWithWarn(offered, main, candidates, nil)
}

func (c *acpConn) resolveBackgroundWithWarn(offered []string, main string, candidates []string, shouldWarn func() bool) (string, bool) {
	if len(offered) == 0 || len(candidates) == 0 {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bgResolved {
		return c.bgModel, c.bgMissing
	}
	c.bgResolved = true
	for _, cand := range candidates {
		if cand != "" && cand != main && slices.Contains(offered, cand) {
			c.bgModel = cand
			return cand, false
		}
	}
	c.bgMissing = true
	if shouldWarn == nil || shouldWarn() {
		acpLogger.Warn("the account's Antigravity plan does not offer a background model; background requests use the main model", "candidates", strings.Join(candidates, ","), "offered", strings.Join(offered, ","), "model", main)
	}
	return "", true
}

func (c *acpConn) resolvedBackground() (resolved bool, model string, missing bool) {
	if c == nil {
		return false, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bgResolved, c.bgModel, c.bgMissing
}

func (a *AntigravityACP) shouldWarnBackgroundMissing() bool {
	stamp := a.signedInStamp()
	a.warnMu.Lock()
	defer a.warnMu.Unlock()
	if a.bgWarned && a.bgWarnedSignIn.Equal(stamp) {
		return false
	}
	a.bgWarned = true
	a.bgWarnedSignIn = stamp
	return true
}

func (a *AntigravityACP) warnMissingSafeguardModel(model string, offered []string, fallback string) {
	stamp := a.signedInStamp()
	a.warnMu.Lock()
	already := a.safeguardWarned && a.safeguardWarnSignIn.Equal(stamp)
	a.safeguardWarned = true
	a.safeguardWarnSignIn = stamp
	a.warnMu.Unlock()
	if !already {
		acpLogger.Warn("the account's Antigravity plan does not offer NEOSWITCH_SAFEGUARD_MODEL; falling back", "safeguard_model", model, "fallback", fallback, "offered", strings.Join(offered, ","))
	}
}

// SessionUpdate routes an update to the request that owns the session. It runs on the SDK's single notification goroutine shared by all sessions, so sinks must not block.
func (c *acpConn) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	c.lastUpdate.Store(time.Now().UnixNano())
	if commands := n.Update.AvailableCommandsUpdate; commands != nil {
		names := make([]string, 0, len(commands.AvailableCommands))
		for _, command := range commands.AvailableCommands {
			names = append(names, command.Name)
		}
		agyCommands.add(names)
	}
	c.mu.Lock()
	sink := c.sinks[n.SessionId]
	c.mu.Unlock()
	if sink != nil {
		sink(n.Update)
	}
	return nil
}

// agy is a full coding agent with its own file, shell and web tools, and agy versions without the requested agent fall back to the default one. The prompt tells it not to use them, but that is only an instruction, so every tool permission request is rejected: Claude Code is the only place tools may run. The other client methods are refused rather than left waiting.

func (c *acpConn) RequestPermission(_ context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: rejectPermission(req.Options)}, nil
}

// rejectPermission picks the agent's own reject option, preferring a one-time rejection, and falls back to cancelling the request when the agent offers none.
func rejectPermission(options []acp.PermissionOption) acp.RequestPermissionOutcome {
	for _, kind := range []acp.PermissionOptionKind{acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways} {
		for _, o := range options {
			if o.Kind == kind {
				return acp.NewRequestPermissionOutcomeSelected(o.OptionId)
			}
		}
	}
	return acp.NewRequestPermissionOutcomeCancelled()
}

func (c *acpConn) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsReadTextFile)
}

func (c *acpConn) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsWriteTextFile)
}

func (c *acpConn) CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, acp.NewMethodNotFound(acp.ClientMethodElicitationCreate)
}

func (c *acpConn) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return nil
}

func (c *acpConn) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalCreate)
}

func (c *acpConn) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalKill)
}

func (c *acpConn) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalOutput)
}

func (c *acpConn) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalRelease)
}

func (c *acpConn) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalWaitForExit)
}

// chunkQueue hands chunks from the SDK's notification goroutine to a streaming caller without ever blocking the former: a slow Claude Code connection must not stall updates for every other session.
type chunkQueue[T any] struct {
	mu     sync.Mutex
	chunks []T
	ready  chan struct{}
}

func newChunkQueue[T any]() *chunkQueue[T] { return &chunkQueue[T]{ready: make(chan struct{}, 1)} }

func (q *chunkQueue[T]) push(chunk T) {
	q.mu.Lock()
	q.chunks = append(q.chunks, chunk)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *chunkQueue[T]) drain() []T {
	q.mu.Lock()
	defer q.mu.Unlock()
	chunks := q.chunks
	q.chunks = nil
	return chunks
}

// acpChunk is one streamed piece of the answer, of the reasoning before it, or a reset signal clearing buffered unstreamed text before retrying a stale session.
type acpChunk struct {
	thought  bool
	reset    bool
	text     string
	reserved int64
}
