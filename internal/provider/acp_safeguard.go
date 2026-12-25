package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// JudgeSafeguard runs a plain-text Auto Mode safety classification prompt in a fresh,
// ephemeral ACP session on the dedicated recyclable ephemeral agy process using the
// resolved background model (gemini-4-hydrogen -> gemini-4-carbon -> gemini-3.8-flash
// by default, or NEOSWITCH_SAFEGUARD_MODEL) at low thought level. It bypasses
// acp_envelope.go so the classifier outputs its verdict JSON directly without nested
// JSON escaping, pins system policy in _meta.antigravity.systemPrompt.append when agy
// advertises it (separating policy from the untrusted prompt under review), neutralizes
// agy slash commands, never pollutes the idle session pool, and fails closed if agy
// attempts any tool call.
func (a *AntigravityACP) JudgeSafeguard(ctx context.Context, system, prompt string) (string, error) {
	return a.JudgeSafeguardTraced(ctx, system, prompt, nil)
}

// JudgeSafeguardTraced runs the safety classifier under the same logical turn
// accounting as the request it protects. Safety checks are never disabled by
// auxiliary configuration: when the configured safeguard model is restricted,
// the main model runs the check and a diagnostic records the override.
func (a *AntigravityACP) JudgeSafeguardTraced(ctx context.Context, system, prompt string, turn *protocol.Turn) (string, error) {
	if a.unguarded.Load() {
		return "", unguardedError
	}
	c, err := a.ephemeralConnection(ctx)
	if err != nil {
		return "", err
	}
	asyncRelease := false
	defer func() {
		if !asyncRelease {
			c.release()
		}
	}()

	systemAppend := ""
	if c.systemPromptAppend && system != "" {
		systemAppend = agyCommands.text(system)
	}
	model, kind := a.safeguardSessionModel(c)
	cfg := acpAuxiliaryConfig()
	if !cfg.AllowsPurpose("safeguard") || !cfg.AllowsModel(model) {
		if turn != nil {
			turn.AddDiagnostic(protocol.Diagnostic{
				Code: "auxiliary_policy_override", Stage: protocol.StageAuxiliary,
				Message:  fmt.Sprintf("safeguard model %q is restricted by auxiliary configuration; safety judgment is never disabled and uses main model %q instead", model, a.model),
				Severity: "warning",
			})
		}
		model, kind = a.model, sessionModelMain
	}
	s, err := a.newSession(ctx, c, model, systemAppend, kind)
	if err != nil {
		return "", err
	}
	// Close the ephemeral session asynchronously so the blocking session/close RPC does not delay returning the verdict.
	asyncRelease = true
	defer func() {
		go func() {
			c.closeSessions([]*acpSession{s})
			c.release()
		}()
	}()

	var (
		mu          sync.Mutex
		raw         strings.Builder
		sawToolCall bool
	)
	fullPrompt := agyCommands.text(prompt)
	if !s.systemPrompted {
		fullPrompt = agyCommands.text(system + "\n\n" + prompt)
	}
	judgeReq := translate.Request{
		Mode: protocol.ModeCompat, PolicyRev: protocol.PolicyRev, Trace: turn,
		Purpose: "safeguard", RequestedEffort: "low", ThinkingLevel: genai.ThinkingLevelLow,
	}
	if turn != nil {
		judgeReq.Mode = turn.Mode()
		judgeReq.PolicyRev = turn.Policy()
		judgeReq.RequestedModel = turn.RequestedModel()
	}
	opt := promptTraceOptions{
		req: judgeReq, purpose: "safeguard", trigger: "auto_mode_safety",
		parentAttemptID: acpLastAttemptID(turn, "main", "replay"),
		segment:         1, segments: 1, generation: 1,
	}
	_, _, err = a.promptTraced(ctx, c, s, acpPiece{text: fullPrompt}, acp.SessionConfigValueId("low"), func(update acp.SessionUpdate) {
		if update.ToolCall != nil {
			mu.Lock()
			sawToolCall = true
			mu.Unlock()
			return
		}
		if chunk := update.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil {
			mu.Lock()
			raw.WriteString(chunk.Content.Text.Text)
			mu.Unlock()
		}
	}, opt)
	if err != nil {
		return "", err
	}
	mu.Lock()
	answer, triedTool := raw.String(), sawToolCall
	mu.Unlock()
	if triedTool {
		return "", errors.New("safeguard classifier attempted an ACP tool call")
	}
	return answer, nil
}

func (a *AntigravityACP) safeguardModel(c *acpConn) string {
	model, _ := a.safeguardSessionModel(c)
	return model
}

func (a *AntigravityACP) safeguardSessionModel(c *acpConn) (string, sessionModelKind) {
	if custom := strings.TrimSpace(os.Getenv("NEOSWITCH_SAFEGUARD_MODEL")); custom != "" {
		if strings.EqualFold(custom, "main") || custom == a.model {
			return a.model, sessionModelMain
		}
		return custom, sessionModelSafeguardExplicit
	}
	if a.background == "" {
		return a.model, sessionModelMain
	}
	if resolved, model, missing := c.resolvedBackground(); resolved {
		if missing || model == "" {
			return a.model, sessionModelMain
		}
		return model, sessionModelBackground
	}
	return a.background, sessionModelBackground
}
