package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// An acpTurn is one answer agy writes for Claude Code. It outlives the HTTP request that started it, so that Claude Code's retry of the same request picks the answer up instead of starting it over.
//
// Why: a long agent turn, such as one Write of a 100 KB document, needs 6-8 minutes of agy time after the conversation is read. Claude Code gives up on a request first in several ways: NeoSwitch's own 10-minute request timeout, and after a failed stream its non-streaming fallback, which it aborts after 5 minutes (2.1.334, function mao). Each retry then started over: a new session reading the conversation again in several prompts, the same long answer, the same timeout. On 2026-12-02 two workflow agents looped like this for 2.5 hours.
//
// A turn is shared only by requests Claude Code identifies (a session id): its key is the requester and everything that decides the answer (see turnKeyFor). When the last request waiting for a turn goes away, the turn keeps running for turnGrace, then is cancelled in agy, so an interrupted request does not keep spending quota. A finished answer, or an error Claude Code does not retry, is kept for the same grace for a retry to collect; an error Claude Code retries is not, so the retry starts over.
type acpTurn struct {
	key   [32]byte
	owner string
	// shared is false for a request Claude Code did not identify: such a turn is never joined and ends with its request.
	shared bool
	cancel context.CancelCauseFunc
	// stopped is closed once the turn's work has ended, whether it finished or was cancelled.
	stopped chan struct{}
	started time.Time

	mu       sync.Mutex
	events   []turnEvent
	changed  chan struct{}
	finished bool
	err      error
	final    *genai.GenerateContentResponse
	x        *acpExchange
	answer   []*genai.Part
	exact    bool
	// ended is set once x.end ran: the session was kept for the next request or closed.
	ended    bool
	dropped  bool
	attached int
	timer    *time.Timer
}

// turnEvent is one piece of a turn's answer as Claude Code receives it: reasoning text, answer text, or the final response with the tool calls, finish reason and usage.
type turnEvent struct {
	thought bool
	text    string
}

var (
	// errTurnAbandoned cancels an answer no request picked up within the grace. agy may be stuck then: requestErrorFor restarts it when it has been silent too (the grace is longer than acpStuckAfter).
	errTurnAbandoned = errors.New("no request was waiting for the answer anymore")
	// errTurnSuperseded cancels an answer whose request ended for a reason that says nothing about agy: the sender moved on, the request was not shared, or NeoSwitch is closing.
	errTurnSuperseded = errors.New("the answer is no longer needed")
	errTurnTooLong    = errors.New("the answer took longer than NeoSwitch allows one answer")
)

// acpTurnLifetime bounds one answer across all the requests waiting for it. Claude Code retries a request up to 10 times; a turn running this long is stuck, not slow.
const acpTurnLifetime = 30 * time.Minute

// defaultTurnGrace is how long a turn keeps running, or keeps its answer, with no request waiting for it. Claude Code's next retry arrives within 0.5-32 s of backoff plus jitter (the longest gap seen on 2026-12-02 was 33 s); longer waits (CLAUDE_CODE_RETRY_WATCHDOG, a retry-after header) start the answer over.
const defaultTurnGrace = 2 * time.Minute

// retryPickupEnvVar turns off keeping an answer for Claude Code's retry: each answer then stops when its request ends.
const retryPickupEnvVar = "NEOSWITCH_RETRY_PICKUP"

func turnGraceFromEnv() time.Duration {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(retryPickupEnvVar))) {
	case "0", "false", "no", "off":
		return 0
	}
	return defaultTurnGrace
}

// turnKeyFor is what makes two requests the same request: who sent it and everything that decides the answer. It leaves out the output limit and thinking level, which Claude Code's non-streaming fallback lowers (max_tokens to 64000, budget_tokens clamped), and whether the request streams.
func turnKeyFor(req translate.Request) [32]byte {
	h := sha256.New()
	enc := json.NewEncoder(h)
	o := req.Origin
	_ = enc.Encode([]string{o.Session, o.Agent, o.Class, o.Kind})
	_ = enc.Encode(o.AutoModeCheck)
	_ = enc.Encode(req.IncludeThoughts)
	var config genai.GenerateContentConfig
	if req.Config != nil {
		config = *req.Config
	}
	_ = enc.Encode(config.SystemInstruction)
	_ = enc.Encode(config.Tools)
	_ = enc.Encode(config.ToolConfig)
	_ = enc.Encode(req.Contents)
	var key [32]byte
	copy(key[:], h.Sum(nil))
	return key
}

// turnOwner is who in Claude Code sent the request: one sender waits for one answer at a time.
func turnOwner(o translate.Origin) string {
	owner := strings.Join([]string{o.Session, o.Agent, o.Class, o.Kind}, "\x00")
	if o.AutoModeCheck {
		return owner + "\x00auto_mode_check"
	}
	return owner
}

// attachTurn returns the turn answering req: the one already running or kept for the same request, or a new one. The caller must call detachTurn once it stops waiting.
func (a *AntigravityACP) attachTurn(ctx context.Context, req translate.Request) *acpTurn {
	shared := req.Origin.Session != "" && a.turnGrace > 0
	key := turnKeyFor(req)
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	if shared {
		if t := a.turns[key]; t != nil {
			if t.timer != nil {
				t.timer.Stop()
			}
			t.mu.Lock()
			t.attached++
			progress := len(t.events)
			finished := t.finished
			t.mu.Unlock()
			acpLogger.Warn("Claude Code retried a request; continuing the answer Antigravity is still writing", "age", time.Since(t.started).Round(time.Second), "chunks", progress, "finished", finished, "class", req.Origin.Class, "kind", req.Origin.Kind)
			return t
		}
		// The sender moved on to another request: an answer nobody waits for anymore is cancelled now rather than after the grace.
		owner := turnOwner(req.Origin)
		for _, old := range a.turns {
			if old.owner == owner && old.idle() {
				a.dropLocked(old, errTurnSuperseded)
			}
		}
	}
	// A shared turn runs on its own clock; any other keeps its request's deadline, as a plain call would.
	parent := ctx
	if shared {
		parent = context.WithoutCancel(ctx)
	}
	tctx, cancel := context.WithCancelCause(parent)
	tctx, stop := context.WithTimeoutCause(tctx, acpTurnLifetime, errTurnTooLong)
	t := &acpTurn{
		key: key, owner: turnOwner(req.Origin), shared: shared,
		cancel:  func(cause error) { cancel(cause); stop() },
		stopped: make(chan struct{}), started: time.Now(),
		changed: make(chan struct{}), attached: 1,
	}
	if shared {
		if a.turns == nil {
			a.turns = make(map[[32]byte]*acpTurn)
		}
		a.turns[key] = t
	}
	go func() {
		defer close(t.stopped)
		defer t.cancel(nil)
		a.produce(tctx, t, req)
	}()
	return t
}

// detachTurn is called by a request that stopped waiting for t, with or without its answer. The last one to go starts the grace; with none, an unfinished turn is cancelled at once.
func (a *AntigravityACP) detachTurn(t *acpTurn) {
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	t.mu.Lock()
	t.attached--
	idle := t.attached == 0
	t.mu.Unlock()
	if !idle {
		return
	}
	if !t.shared || a.turns[t.key] != t {
		a.dropLocked(t, errTurnSuperseded)
		return
	}
	t.timer = time.AfterFunc(a.turnGrace, func() {
		a.turnsMu.Lock()
		defer a.turnsMu.Unlock()
		if t.idle() {
			a.dropLocked(t, errTurnAbandoned)
		}
	})
}

// dropLocked forgets t, cancels its work in agy for cause if it is still running, and closes its session if no request took its answer. a.turnsMu is held.
func (a *AntigravityACP) dropLocked(t *acpTurn, cause error) {
	if a.turns[t.key] == t {
		delete(a.turns, t.key)
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.mu.Lock()
	t.dropped = true
	running := !t.finished
	t.endLocked(nil, false)
	t.mu.Unlock()
	if running {
		if t.shared {
			acpLogger.Warn("Cancelling an answer in Antigravity that no request is waiting for", "age", time.Since(t.started).Round(time.Second), "reason", cause)
		}
		t.cancel(cause)
	}
}

// dropTurns cancels every turn, for Close.
func (a *AntigravityACP) dropTurns() {
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	for _, t := range a.turns {
		a.dropLocked(t, errTurnSuperseded)
	}
}

func (t *acpTurn) idle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attached == 0
}

func (t *acpTurn) add(event turnEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
	t.signalLocked()
}

func (t *acpTurn) signalLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// fail ends the turn with err. An error Claude Code does not retry is kept for its retries to collect at once; any other is forgotten before waking waiters (holding turnsMu -> t.mu in the same order as attachTurn/detachTurn), so a retry starts over and no timer or detachTurn race remains.
func (a *AntigravityACP) fail(t *acpTurn, err error) {
	var unavailable *translate.UnavailableError
	if !errors.As(err, &unavailable) {
		a.turnsMu.Lock()
		if a.turns[t.key] == t {
			delete(a.turns, t.key)
		}
		if t.timer != nil {
			t.timer.Stop()
		}
		t.mu.Lock()
		t.finished, t.err = true, err
		t.signalLocked()
		t.mu.Unlock()
		a.turnsMu.Unlock()
		return
	}
	t.mu.Lock()
	t.finished, t.err = true, err
	t.signalLocked()
	t.mu.Unlock()
}

// complete ends the turn with its answer. The session stays open until a request delivers the answer or the turn is dropped.
func (t *acpTurn) complete(x *acpExchange, final *genai.GenerateContentResponse, answer []*genai.Part, exact bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.finished, t.final, t.x, t.answer, t.exact = true, final, x, answer, exact
	if t.dropped {
		t.endLocked(nil, false)
	}
	t.signalLocked()
}

// delivered records that Claude Code received the answer: the session is kept for the conversation's next request when the answer was exact.
func (t *acpTurn) delivered() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endLocked(t.answer, t.exact)
}

func (t *acpTurn) endLocked(answer []*genai.Part, keep bool) {
	if t.ended || t.x == nil {
		return
	}
	t.ended = true
	x := t.x
	t.x = nil
	t.answer = nil
	x.end(answer, keep)
}

// read returns the events after the first from, and the state of the turn; changed is closed when there is more.
func (t *acpTurn) read(from int) (events []turnEvent, final *genai.GenerateContentResponse, err error, finished bool, changed <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.events[from:], t.final, t.err, t.finished, t.changed
}

// produce writes the turn's answer: it runs the request in agy, decodes the JSON envelope as the answer arrives, and repairs a malformed tool call once. Each event is decoded once, here, so every request waiting for the turn receives the same text and the same tool call ids.
func (a *AntigravityACP) produce(ctx context.Context, t *acpTurn, req translate.Request) {
	queue := newChunkQueue[acpChunk]()
	pushText := func(text string) { queue.push(acpChunk{text: text}) }
	type outcome struct {
		x         *acpExchange
		rewrote   bool
		tailFixed string
		err       error
	}
	done := make(chan outcome, 1)
	go func() {
		var onThought func(string)
		if req.IncludeThoughts {
			onThought = func(text string) { queue.push(acpChunk{thought: true, text: text}) }
		}
		pushReset := func() { queue.push(acpChunk{reset: true}) }
		x, err := a.run(ctx, req, pushText, onThought, pushReset)
		done <- outcome{x: x, err: err}
	}()
	names := answerToolNames(req)
	decoder := envelopeDecoder{toolNames: names}
	// repaired is set once repairToolUse has been attempted for this turn.
	repaired := false
	relay := func() {
		for _, chunk := range queue.drain() {
			if chunk.reset {
				decoder = envelopeDecoder{toolNames: names}
				continue
			}
			if chunk.thought {
				if chunk.text != "" {
					t.add(turnEvent{thought: true, text: chunk.text})
				}
				continue
			}
			if delta := decoder.feed(chunk.text); delta != "" {
				t.add(turnEvent{text: delta})
			}
		}
	}
	for {
		select {
		case <-queue.ready:
			relay()
		case out := <-done:
			// Every chunk is queued before the prompt returns, so draining here loses nothing.
			relay()
			if out.err != nil {
				// run and repairToolUse close the session and release agy when they fail.
				a.fail(t, out.err)
				return
			}
			x := out.x
			rawAnswer := decoder.raw.String()
			parts, err := decoder.finish(x.result)
			if malformed := (*malformedToolUseError)(nil); errors.As(err, &malformed) && !repaired {
				// The tool call has not reached Claude Code, so it is repaired. Text sent before it stays sent: the new answer is buffered, and finish delivers only what it adds to that text.
				repaired = true
				streamed := decoder.emitted.String()
				decoder = envelopeDecoder{mode: envelopeBuffered, toolNames: names}
				decoder.emitted.WriteString(streamed)
				go func() {
					rewrote, tailFixed, err := a.repairToolUse(ctx, x, req, rawAnswer, names, malformed, pushText)
					if err != nil {
						done <- outcome{err: err}
						return
					}
					done <- outcome{x: x, rewrote: rewrote, tailFixed: tailFixed}
				}()
				continue
			}
			if repaired {
				err = secondMalformed(err)
				if out.rewrote {
					x.session.tailFixKind = ""
					x.session.consecutiveRepairs++
					if x.session.consecutiveRepairs+x.session.consecutiveNoEnvelope >= 2 {
						decoder.exact = false
						acpLogger.Warn("Closing Antigravity session after consecutive tool-call rewrites", "consecutive_rewrites", x.session.consecutiveRepairs, "consecutive_no_envelope", x.session.consecutiveNoEnvelope)
					}
				} else if err == nil && decoder.exact {
					// Local schema or ephemeral tagged-quote repair confirms the model emitted a JSON tool envelope.
					x.session.consecutiveNoEnvelope = 0
					x.session.tailFixKind = decoder.repairedTail
					if x.session.tailFixKind == "" {
						x.session.tailFixKind = out.tailFixed
					}
				}
			} else if err == nil {
				if decoder.exact {
					x.session.consecutiveRepairs = 0
					x.session.consecutiveNoEnvelope = 0
					x.session.tailFixKind = decoder.repairedTail
				} else if decoder.inexactReason == "no_envelope" && decoder.plainProse && !decoder.streamedMismatch && x.session.systemPrompted && x.result.StopReason == acp.StopReasonEndTurn {
					x.session.tailFixKind = ""
					x.session.consecutiveNoEnvelope++
					if x.session.consecutiveNoEnvelope+x.session.consecutiveRepairs < 2 {
						decoder.exact = true
						acpLogger.Warn("Antigravity answered with plain prose without the JSON envelope; keeping session once and reminding on next turn")
					} else {
						acpLogger.Warn("Closing Antigravity session after consecutive plain-text answers without JSON envelope", "consecutive_no_envelope", x.session.consecutiveNoEnvelope, "consecutive_rewrites", x.session.consecutiveRepairs)
					}
				}
			}
			if err != nil {
				x.end(nil, false)
				a.fail(t, err)
				return
			}
			if decoder.inexactReason == "no_envelope" {
				acpLogger.Warn("Antigravity answered without the JSON envelope; passing it on as text",
					"class", req.Origin.Class,
					"kind", req.Origin.Kind,
					"no_envelope_kind", decoder.noEnvelopeKind,
					"plain_prose", decoder.plainProse,
					"system_prompted", x.session.systemPrompted,
					"stop_reason", x.result.StopReason,
					"streamed_mismatch", decoder.streamedMismatch,
					"after_repair", repaired,
					"kept_session", decoder.exact,
				)
			}
			if !decoder.exact {
				if decoder.streamedMismatch {
					acpLogger.Warn("Antigravity repaired answer omitted streamed text; session will not be reused")
				} else if decoder.inexactReason == "trailing_after_envelope" {
					acpLogger.Warn("Antigravity answered with trailing text after the JSON envelope; session will not be reused", "trailing_bytes", decoder.trailingBytes, "trailing_kind", decoder.trailingKind, "envelope_kind", decoder.envelopeKind)
				}
			} else if decoder.extraBraces > 0 {
				acpLogger.Warn("Antigravity answered with extra closing braces after the JSON envelope; keeping session", "extra_braces", decoder.extraBraces)
			} else if decoder.extraClosing != "" {
				acpLogger.Warn("Antigravity answered with extra closing punctuation after the JSON envelope; keeping session", "extra_closing", decoder.extraClosing)
			} else if decoder.repairedTail != "" {
				acpLogger.Warn("Antigravity mismatched a closing bracket or brace at the end of a tool envelope; repaired locally and keeping session", "tail_fix", decoder.repairedTail)
			}
			t.complete(x, acpFinalResponse(parts, x.result), decoder.answer, decoder.exact)
			return
		}
	}
}

// awaitTurn passes the turn's events to emit until the final response or an error, or until ctx ends. It returns the final response, or the error to report.
func awaitTurn(ctx context.Context, t *acpTurn, emit func(turnEvent) bool) (*genai.GenerateContentResponse, error, bool) {
	next := 0
	for {
		events, final, err, finished, changed := t.read(next)
		for _, event := range events {
			next++
			if !emit(event) {
				return nil, nil, false
			}
		}
		if finished {
			return final, err, true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err(), true
		}
	}
}

// withUsage returns final with usage when it has none, without changing the response other requests share.
func withUsage(final *genai.GenerateContentResponse, usage *genai.GenerateContentResponseUsageMetadata) *genai.GenerateContentResponse {
	if final.UsageMetadata != nil || usage == nil {
		return final
	}
	copied := *final
	copied.UsageMetadata = usage
	return &copied
}

// mergedAnswer is the turn's answer as one response: the reasoning, then the text, then the tool calls.
func mergedAnswer(events []turnEvent, final *genai.GenerateContentResponse) *genai.GenerateContentResponse {
	var thoughts, text strings.Builder
	for _, event := range events {
		if event.thought {
			thoughts.WriteString(event.text)
		} else {
			text.WriteString(event.text)
		}
	}
	var calls []*genai.Part
	if len(final.Candidates) > 0 && final.Candidates[0].Content != nil {
		for _, part := range final.Candidates[0].Content.Parts {
			if part.FunctionCall != nil {
				calls = append(calls, part)
			} else {
				text.WriteString(part.Text)
			}
		}
	}
	var parts []*genai.Part
	if thoughts.Len() > 0 {
		parts = append(parts, &genai.Part{Text: thoughts.String(), Thought: true})
	}
	if text.Len() > 0 {
		parts = append(parts, &genai.Part{Text: text.String()})
	}
	parts = append(parts, calls...)
	merged := *final
	merged.Candidates = []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: parts}}}
	if len(final.Candidates) > 0 {
		candidate := *final.Candidates[0]
		candidate.Content = merged.Candidates[0].Content
		merged.Candidates[0] = &candidate
	}
	return &merged
}
