package translate

import (
	"crypto/sha256"
	"encoding/json"
	"slices"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
)

// ReplayKey identifies "the same answer" for replay/session reuse and logical
// turn trace sharing. It is shared by the server (logical turn records) and
// provider sessions (answer pickup) so both agree on what a refetch is.
//
// Compatibility mode preserves the historical key: it encodes the requester,
// the conversation and tool configuration, whether thoughts are requested, and
// leaves out differences Claude Code's non-streaming fallback introduces
// (streaming flag, output token limit, thinking level/effort). Strict mode
// locks the effective model, effort, role, task identity, required
// constraints, policy revision and the complete generation config into the
// key, so a request that changes any of them cannot attach to an older answer.
func ReplayKey(req Request) [32]byte {
	h := sha256.New()
	enc := json.NewEncoder(h)
	o := req.Origin
	_ = enc.Encode([]string{o.Session, o.Agent, o.Class, o.Kind})
	_ = enc.Encode(o.AutoModeCheck)
	mode := req.Mode
	if mode == "" {
		mode = protocol.ModeCompat
	}
	if mode == protocol.ModeStrict {
		_ = enc.Encode("strict")
		_ = enc.Encode([]string{req.Purpose, req.TaskID, string(mode), req.PolicyRev, req.RequestedModel, req.RequestedEffort, string(req.ThinkingLevel), req.ToolChoiceType, req.ToolChoiceName})
		_ = enc.Encode(req.EffortApproximate)
		_ = enc.Encode(req.EffortSource)
		keys := make([]string, 0, len(req.RequiredConstraints))
		for k, v := range req.RequiredConstraints {
			if v {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		_ = enc.Encode(keys)
		approved := make([]string, 0, len(req.Approvals.Effort))
		for effort, ok := range req.Approvals.Effort {
			if ok {
				approved = append(approved, effort)
			}
		}
		slices.Sort(approved)
		_ = enc.Encode(approved)
		_ = enc.Encode(req.WebSearch)
	}
	_ = enc.Encode(req.IncludeThoughts)
	var config genai.GenerateContentConfig
	if req.Config != nil {
		config = *req.Config
	}
	if mode == protocol.ModeStrict {
		_ = enc.Encode(config)
	} else {
		_ = enc.Encode(config.SystemInstruction)
		_ = enc.Encode(config.Tools)
		_ = enc.Encode(config.ToolConfig)
	}
	_ = enc.Encode(req.Contents)
	var key [32]byte
	copy(key[:], h.Sum(nil))
	return key
}
