package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// tracedACPRequest builds an ACP request fixed to a protocol mode with a redacted
// trace turn attached before any generation starts.
func tracedACPRequest(mode protocol.Mode, text, effort string, level genai.ThinkingLevel) translate.Request {
	req := textRequest(text)
	req.Mode = mode
	req.PolicyRev = protocol.PolicyRev
	req.RequestedModel = "alias-a"
	req.RequestedEffort = effort
	req.ThinkingLevel = level
	req.Purpose = "main"
	req.Trace = protocol.NewTurn(mode, protocol.PolicyRev, req.RequestedModel, effort, "main")
	return req
}

func tracedToolsRequest(mode protocol.Mode, text string, tools ...string) translate.Request {
	req := toolsRequest(text, tools...)
	req.Mode = mode
	req.PolicyRev = protocol.PolicyRev
	req.RequestedModel = "alias-a"
	req.RequestedEffort = "low"
	req.ThinkingLevel = genai.ThinkingLevelLow
	req.Purpose = "main"
	req.Trace = protocol.NewTurn(mode, protocol.PolicyRev, req.RequestedModel, req.RequestedEffort, "main")
	return req
}

func snapshotAttempts(req translate.Request) []protocol.AttemptRecord {
	if req.Trace == nil {
		return nil
	}
	return req.Trace.Snapshot().Attempts
}

func hasDiagnosticCode(turn *protocol.Turn, code string) bool {
	if turn == nil {
		return false
	}
	for _, d := range turn.Diagnostics() {
		if d.Code == code {
			return true
		}
	}
	return false
}

func diagnosticMessages(turn *protocol.Turn, code string) []string {
	if turn == nil {
		return nil
	}
	var out []string
	for _, d := range turn.Diagnostics() {
		if d.Code == code {
			out = append(out, d.Message)
		}
	}
	return out
}

func assertProtocolError(t *testing.T, err error, reason, stage string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected protocol error %s/%s, got nil", reason, stage)
	}
	var perr *protocol.Error
	if !errors.As(err, &perr) {
		t.Fatalf("expected *protocol.Error %s/%s, got %T %v", reason, stage, err, err)
	}
	if perr.ReasonCode != reason || perr.Stage != stage {
		t.Fatalf("error = %s/%s (%s), want %s/%s", perr.ReasonCode, perr.Stage, perr.Message, reason, stage)
	}
}

func int64Value(t *testing.T, p *int64) int64 {
	t.Helper()
	if p == nil {
		t.Fatal("expected non-nil token count")
	}
	return *p
}

func TestACPStrictRecordsDistinctModelAndEffortEvidence(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			a := newFakeACP(t, "strict-ok")
			req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
			parts, finish, err := answerParts(t, a, req, stream)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			if finish != genai.FinishReasonStop || partsText(parts) != "text" {
				t.Fatalf("answer = %q finish=%s", partsText(parts), finish)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != 1 {
				t.Fatalf("attempts = %+v, want 1", attempts)
			}
			got := attempts[0]
			if got.Purpose != "main" || got.Origin != "main" || got.Backend != "antigravity-acp" {
				t.Fatalf("attempt identity = %+v", got)
			}
			if got.RequestedModel != "alias-a" || got.ResolvedModel != DefaultModel || got.SentModel != DefaultModel {
				t.Fatalf("model separation = requested:%q resolved:%q sent:%q", got.RequestedModel, got.ResolvedModel, got.SentModel)
			}
			if got.SelectionAck != DefaultModel || got.ReportedModel != protocol.Unknown {
				t.Fatalf("model evidence = ack:%q reported:%q", got.SelectionAck, got.ReportedModel)
			}
			if got.ModelEvidenceSource != "acp_session_config_ack" {
				t.Fatalf("model evidence source = %q", got.ModelEvidenceSource)
			}
			if got.RequestedEffort != "high" || got.SentEffort != "high" || got.ReportedEffort != "high" {
				t.Fatalf("effort evidence = req:%q sent:%q reported:%q", got.RequestedEffort, got.SentEffort, got.ReportedEffort)
			}
			if got.EffortEvidenceSource != "acp_config_option_ack" {
				t.Fatalf("effort evidence source = %q", got.EffortEvidenceSource)
			}
			if got.Termination != "stop" || got.Segment != 1 || got.Segments != 1 || got.Generation != 1 {
				t.Fatalf("termination/segment = %+v", got)
			}
			if got.Usage == nil || got.Usage.Source != "upstream" || got.UsageSource != "upstream" {
				t.Fatalf("usage = %+v source=%q", got.Usage, got.UsageSource)
			}
			// agy reports 19970 uncached input + 30 cached read = 20000 context.
			if int64Value(t, got.Usage.InputTokens) != 20000 || int64Value(t, got.Usage.UncachedInputTokens) != 19970 ||
				int64Value(t, got.Usage.OutputTokens) != 20 || int64Value(t, got.Usage.CacheReadTokens) != 30 {
				t.Fatalf("usage counts = %+v", got.Usage)
			}
		})
	}
}

func TestACPStrictRejectsMissingUnknownAndUnofferedEffortBeforeGeneration(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		effort  string
		level   genai.ThinkingLevel
		reason  string
		stage   string
		message string
	}{
		{"missing", "strict-ok", "", "", protocol.ReasonMissingEffort, protocol.StageValidation, "explicit effort"},
		{"unknown", "strict-ok", "ultra", "", protocol.ReasonUnknownEffort, protocol.StageValidation, "cannot map requested effort"},
		{"unoffered", "strict-effort-no-offer", "xhigh", genai.ThinkingLevelXhigh, protocol.ReasonEffortUnavailable, protocol.StageValidation, "does not offer thought level"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			req := tracedACPRequest(protocol.ModeStrict, "hi", tc.effort, tc.level)
			_, err := a.Generate(context.Background(), req)
			assertProtocolError(t, err, tc.reason, tc.stage)
			if !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want message containing %q", err, tc.message)
			}
			if attempts := snapshotAttempts(req); len(attempts) != 0 {
				t.Fatalf("no prompt may be recorded for a preflight rejection: %+v", attempts)
			}
		})
	}
}

func TestACPStrictApproximateEffortNeedsApproval(t *testing.T) {
	cases := []struct {
		name       string
		effort     string
		level      genai.ThinkingLevel
		approval   string
		sent       string
		wantDenied bool
	}{
		{"max denied", "max", genai.ThinkingLevelXhigh, "", "", true},
		{"max approved", "max", genai.ThinkingLevelXhigh, "effort:max", "xhigh", false},
		{"budget denied", "budget_tokens:16000", genai.ThinkingLevelHigh, "", "", true},
		{"budget approved", "budget_tokens:16000", genai.ThinkingLevelHigh, "effort:budget_tokens", "high", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeACP(t, "strict-ok")
			req := tracedACPRequest(protocol.ModeStrict, "hi", tc.effort, tc.level)
			req.EffortApproximate = true
			if tc.approval != "" {
				req.Approvals = protocol.ResolveApprovals(tc.approval)
			}
			_, err := a.Generate(context.Background(), req)
			if tc.wantDenied {
				assertProtocolError(t, err, protocol.ReasonEffortApproximationDenied, protocol.StageValidation)
				if attempts := snapshotAttempts(req); len(attempts) != 0 {
					t.Fatalf("denied approximation must send no prompt: %+v", attempts)
				}
				return
			}
			if err != nil {
				t.Fatalf("approved effort: %v", err)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != 1 || attempts[0].RequestedEffort != tc.effort || attempts[0].SentEffort != tc.sent || attempts[0].ReportedEffort != tc.sent {
				t.Fatalf("attempt = %+v, want sent %q", attempts, tc.sent)
			}
		})
	}
}

func TestACPStrictSelectionFailuresDoNotSendPrompts(t *testing.T) {
	cases := []struct {
		mode   string
		reason string
		stage  string
	}{
		{"strict-effort-set-fail", protocol.ReasonEffortUnavailable, protocol.StageUpstream},
		{"strict-effort-ack-mismatch", protocol.ReasonEffortUnavailable, protocol.StageUpstream},
		{"strict-model-ack-mismatch", protocol.ReasonModelMismatch, protocol.StageUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
			_, err := a.Generate(context.Background(), req)
			assertProtocolError(t, err, tc.reason, tc.stage)
			if attempts := snapshotAttempts(req); len(attempts) != 0 {
				t.Fatalf("selection failure must happen before any prompt attempt: %+v", attempts)
			}
		})
	}
}

func TestACPCompatRecordsEffortDegradationsReadably(t *testing.T) {
	cases := []struct {
		name         string
		mode         string
		effort       string
		level        genai.ThinkingLevel
		sentEffort   string
		reportedEff  string
		selectionAck string
		diagCode     string
		diagContains string
	}{
		{
			name: "unoffered xhigh", mode: "effort-no-offer", effort: "xhigh", level: genai.ThinkingLevelXhigh,
			sentEffort: "default", reportedEff: "high", selectionAck: DefaultModel,
			diagCode: protocol.ReasonEffortDegraded, diagContains: "not offered",
		},
		{
			name: "set failure", mode: "effort-set-fail", effort: "high", level: genai.ThinkingLevelHigh,
			sentEffort: "default", reportedEff: "high", selectionAck: DefaultModel,
			diagCode: protocol.ReasonEffortDegraded, diagContains: "could not apply requested effort",
		},
		{
			name: "ack mismatch", mode: "effort-ack-mismatch", effort: "high", level: genai.ThinkingLevelHigh,
			sentEffort: "high", reportedEff: "low", selectionAck: DefaultModel,
			diagCode: protocol.ReasonEffortDegraded, diagContains: "acknowledged thought level",
		},
		{
			name: "model ack mismatch", mode: "model-ack-mismatch", effort: "high", level: genai.ThinkingLevelHigh,
			sentEffort: "high", reportedEff: "high", selectionAck: "gemini-b-pro",
			diagCode: protocol.ReasonModelMismatch, diagContains: "acknowledged model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			req := tracedACPRequest(protocol.ModeCompat, "hi", tc.effort, tc.level)
			resp, err := a.Generate(context.Background(), req)
			if err != nil {
				t.Fatalf("compat must keep answering: %v", err)
			}
			if resp == nil || len(resp.Candidates) == 0 {
				t.Fatalf("no response: %+v", resp)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != 1 {
				t.Fatalf("attempts = %+v, want 1", attempts)
			}
			got := attempts[0]
			if got.RequestedModel != "alias-a" || got.SentModel != DefaultModel {
				t.Fatalf("model fields = %+v", got)
			}
			if tc.diagCode == protocol.ReasonModelMismatch {
				if got.SelectionAck != tc.selectionAck {
					t.Fatalf("selection ack = %q, want %q", got.SelectionAck, tc.selectionAck)
				}
				if len(diagnosticMessages(req.Trace, protocol.ReasonModelMismatch)) == 0 {
					t.Fatalf("missing caller-visible model mismatch diagnostic: %+v", req.Trace.Diagnostics())
				}
				return
			}
			if got.SelectionAck != tc.selectionAck {
				t.Fatalf("selection ack = %q, want %q", got.SelectionAck, tc.selectionAck)
			}
			if got.SentEffort != tc.sentEffort || got.ReportedEffort != tc.reportedEff {
				t.Fatalf("effort fields = sent:%q reported:%q, want sent:%q reported:%q", got.SentEffort, got.ReportedEffort, tc.sentEffort, tc.reportedEff)
			}
			msgs := diagnosticMessages(req.Trace, tc.diagCode)
			if len(msgs) != 1 || !strings.Contains(msgs[0], tc.diagContains) {
				t.Fatalf("diagnostics for %s = %v, want one containing %q", tc.diagCode, msgs, tc.diagContains)
			}
		})
	}
}

func TestACPPromptTracedStrictNeverDegradesEffort(t *testing.T) {
	cases := []struct {
		mode   string
		reason string
		stage  string
	}{
		{"strict-effort-set-fail", protocol.ReasonEffortUnavailable, protocol.StageUpstream},
		{"strict-effort-ack-mismatch", protocol.ReasonEffortUnavailable, protocol.StageUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			req := tracedACPRequest(protocol.ModeStrict, "hi", "high", genai.ThinkingLevelHigh)
			_, err := a.Generate(context.Background(), req)
			assertProtocolError(t, err, tc.reason, tc.stage)
			if hasDiagnosticCode(req.Trace, protocol.ReasonEffortDegraded) {
				t.Fatalf("strict mode must not record effort_degraded: %+v", req.Trace.Diagnostics())
			}
		})
	}
}

// TestACPMultiSegmentEffortLockAndCompatBaseline verifies strict replay keeps
// the locked level on every segment while compat keeps its legacy low replay
// with one caller-visible degraded diagnostic when a mapping differs.
func TestACPMultiSegmentEffortLockAndCompatBaseline(t *testing.T) {
	long := strings.Repeat("长对话 line\n", 30_000)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			mode := "effort-history"
			if strict {
				mode = "strict-effort-history"
			}
			a := newFakeACP(t, mode)
			reqMode := protocol.ModeCompat
			if strict {
				reqMode = protocol.ModeStrict
			}
			req := tracedACPRequest(reqMode, long, "high", genai.ThinkingLevelHigh)
			resp, err := a.Generate(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			answer := generatedText(t, resp)
			parts := strings.Split(answer, ",")
			if len(parts) < 3 {
				t.Fatalf("expected several segments, got %q", answer)
			}
			attempts := snapshotAttempts(req)
			if len(attempts) != len(parts) {
				t.Fatalf("attempts = %d, segments = %d", len(attempts), len(parts))
			}
			for i, a := range attempts {
				last := i == len(attempts)-1
				if last {
					if a.Purpose != "main" || a.Generation != 1 || a.SentEffort != "high" {
						t.Fatalf("final attempt = %+v", a)
					}
					if parts[i] != "high" && !strings.HasSuffix(parts[i], "high") {
						t.Fatalf("final segment answered with effort %q", parts[i])
					}
					continue
				}
				if a.Purpose != "replay" || a.Generation != 0 || a.Trigger != "context_replay" || a.Segment != i+1 || a.Segments != len(attempts) {
					t.Fatalf("replay attempt %d = %+v", i, a)
				}
				wantLevel := "low"
				if strict {
					wantLevel = "high"
				}
				if a.SentEffort != wantLevel || a.ReportedEffort != wantLevel {
					t.Fatalf("attempt %d effort = sent:%q reported:%q, want %q", i, a.SentEffort, a.ReportedEffort, wantLevel)
				}
			}
			if strict && len(diagnosticMessages(req.Trace, protocol.ReasonEffortDegraded)) != 0 {
				t.Fatalf("strict must not degrade: %+v", req.Trace.Diagnostics())
			}
		})
	}
}

func TestACPAuxiliaryPolicyDeniesOrDegradesWithParentAttempt(t *testing.T) {
	t.Setenv("NEOSWITCH_AUXILIARY_PURPOSES", "main")
	// Compat keeps the legacy best-effort path but records the degradation and
	// which main attempt triggered the auxiliary call.
	compat := tracedACPRequest(protocol.ModeCompat, "summarize", "low", genai.ThinkingLevelLow)
	compat.Purpose = "summary"
	compat.Origin = translate.Origin{Session: "sess", Class: "auxiliary", Kind: "summary-extraction"}
	compat.Trace = protocol.NewTurn(protocol.ModeCompat, protocol.PolicyRev, "alias-a", "low", "summary")
	a := newFakeACP(t, "summary")
	if _, err := a.Generate(context.Background(), compat); err != nil {
		t.Fatalf("compat auxiliary degraded must succeed: %v", err)
	}
	if !hasDiagnosticCode(compat.Trace, "auxiliary_degraded") {
		t.Fatalf("missing auxiliary_degraded diagnostic: %+v", compat.Trace.Diagnostics())
	}
	// Strict rejects the same auxiliary request before sending any prompt.
	strict := tracedACPRequest(protocol.ModeStrict, "summarize", "low", genai.ThinkingLevelLow)
	strict.Purpose = "summary"
	strict.Origin = translate.Origin{Session: "sess", Class: "auxiliary", Kind: "summary-extraction"}
	a2 := newFakeACP(t, "strict-summary")
	_, err := a2.Generate(context.Background(), strict)
	assertProtocolError(t, err, protocol.ReasonAuxiliaryPolicyDenied, protocol.StageAuxiliary)
	if len(snapshotAttempts(strict)) != 0 {
		t.Fatalf("denied auxiliary request must send no prompt: %+v", snapshotAttempts(strict))
	}
}

func TestACPSafetyCheckCannotBeDisabledByAuxiliaryConfig(t *testing.T) {
	t.Setenv("NEOSWITCH_AUXILIARY_PURPOSES", "main")
	a := newFakeACP(t, "strict-ok")
	req := tracedACPRequest(protocol.ModeStrict, "check transcript", "low", genai.ThinkingLevelLow)
	req.Purpose = "safeguard"
	req.Origin = translate.Origin{Session: "sess", Class: "auxiliary", AutoModeCheck: true}
	req.Trace.SetPurpose("safeguard")
	if _, err := a.Generate(context.Background(), req); err != nil {
		t.Fatalf("safety judgment must still run: %v", err)
	}
	if len(diagnosticMessages(req.Trace, "auxiliary_policy_override")) == 0 {
		t.Fatalf("missing auxiliary_policy_override diagnostic: %+v", req.Trace.Diagnostics())
	}
	attempts := snapshotAttempts(req)
	if len(attempts) != 1 || attempts[0].Purpose != "safeguard" {
		t.Fatalf("safeguard attempt = %+v", attempts)
	}
}

func TestACPParameterRepairPolicyAndAccounting(t *testing.T) {
	// Disable model-based parameter repair in compat: no extra prompt, caller
	// sees param_repair_denied and the malformed batch is not delivered.
	t.Setenv("NEOSWITCH_AUXILIARY_PURPOSES", "main")
	a := newFakeACP(t, "tool-after-prose")
	req := tracedToolsRequest(protocol.ModeCompat, "Update the fixture item.", "fixture_update")
	parts, _, err := answerParts(t, a, req, false)
	if err == nil {
		t.Fatalf("malformed batch must not be delivered: %+v", parts)
	}
	assertProtocolError(t, err, protocol.ReasonParamRepairDenied, protocol.StageAuxiliary)
	if !hasDiagnosticCode(req.Trace, protocol.ReasonParamRepairDenied) {
		t.Fatalf("missing param_repair_denied: %+v", req.Trace.Diagnostics())
	}
	if got := snapshotAttempts(req); len(got) != 1 {
		t.Fatalf("disabled repair must not add a model call: %+v", got)
	}

	// Allowed repair records a separate param_repair attempt with parent,
	// trigger, repair type and before/after digests.
	t.Setenv("NEOSWITCH_AUXILIARY_PURPOSES", "main,param_repair")
	t.Setenv("NEOSWITCH_AUXILIARY_MODELS", "")
	b := newFakeACP(t, "usage-repair")
	req2 := tracedToolsRequest(protocol.ModeCompat, "Update the fixture item.", "fixture_update")
	parts2, _, err2 := answerParts(t, b, req2, false)
	if err2 != nil {
		t.Fatalf("allowed repair: %v", err2)
	}
	if len(parts2) == 0 || parts2[len(parts2)-1].FunctionCall == nil {
		t.Fatalf("repaired answer parts = %+v", parts2)
	}
	if got := parts2[len(parts2)-1].FunctionCall.Args["value"]; got != "repaired" {
		t.Fatalf("repaired tool call args = %v, want value=repaired", parts2[len(parts2)-1].FunctionCall.Args)
	}
	attempts := snapshotAttempts(req2)
	if len(attempts) != 2 {
		t.Fatalf("attempts = %+v, want main + param_repair", attempts)
	}
	main, repair := attempts[0], attempts[1]
	if main.Purpose != "main" || main.Termination != "stop" {
		t.Fatalf("main attempt = %+v", main)
	}
	if repair.Purpose != "param_repair" || repair.Trigger != "malformed_tool_envelope" ||
		repair.RepairType != "model_rewrite" || repair.ParentAttemptID != main.AttemptID ||
		repair.BeforeDigest == "" || repair.AfterDigest == "" || repair.BeforeDigest == repair.AfterDigest {
		t.Fatalf("repair attempt = %+v", repair)
	}
	if !hasDiagnosticCode(req2.Trace, "model_repair") {
		t.Fatalf("missing model_repair diagnostic: %+v", req2.Trace.Diagnostics())
	}
}

func TestACPDeterministicRepairIsLocalAndExcludedFromUpstreamUsage(t *testing.T) {
	// The fake answers with a truncation-style malformed envelope that local
	// schema/tail repair cannot fix safely, so this test validates the local
	// repair path directly through parse+RecordRepair semantics instead.
	turn := protocol.NewTurn(protocol.ModeStrict, protocol.PolicyRev, "alias", "high", "main")
	turn.RecordRepair("A0", "malformed_tool_envelope", "closing_brace", `{"text":"x"`, `{"text":"x"}`)
	snap := turn.Snapshot()
	if len(snap.Attempts) != 1 || snap.Attempts[0].Origin != "local" || snap.Attempts[0].UsageSource != "not_applicable" {
		t.Fatalf("local repair attempt = %+v", snap.Attempts)
	}
	if snap.Attempts[0].BeforeDigest == "" || snap.Attempts[0].AfterDigest == "" {
		t.Fatalf("local repair must keep digests only: %+v", snap.Attempts[0])
	}
	if snap.Usage.Attempts != 0 || !snap.Usage.Complete {
		t.Fatalf("local repair must not count as upstream attempt: %+v", snap.Usage)
	}
}

func TestACPUsageSummaryCountsReplayMainAndRepairSeparately(t *testing.T) {
	t.Setenv("NEOSWITCH_AUXILIARY_PURPOSES", "main,param_repair,replay")
	a := newFakeACP(t, "usage-repair")
	long := strings.Repeat("context line\n", 25_000)
	req := tracedToolsRequest(protocol.ModeCompat, long, "fixture_update")
	req.Mode = protocol.ModeCompat
	req.PolicyRev = protocol.PolicyRev
	req.RequestedModel = "alias-a"
	req.RequestedEffort = "high"
	req.ThinkingLevel = genai.ThinkingLevelHigh
	req.Purpose = "main"
	req.Trace = protocol.NewTurn(protocol.ModeCompat, protocol.PolicyRev, "alias-a", "high", "main")
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if resp == nil || len(resp.Candidates) == 0 {
		t.Fatalf("no response: %+v", resp)
	}
	attempts := snapshotAttempts(req)
	if len(attempts) < 4 {
		t.Fatalf("expected at least 2 replay + main + repair attempts, got %d: %+v", len(attempts), attempts)
	}
	replays, mainIdx, repairs := 0, -1, 0
	for i, a := range attempts {
		switch a.Purpose {
		case "replay":
			replays++
			if a.Generation != 0 || a.Trigger != "context_replay" {
				t.Fatalf("replay attempt = %+v", a)
			}
		case "main":
			mainIdx = i
			if a.Generation != 1 {
				t.Fatalf("main attempt generation = %+v", a)
			}
		case "param_repair":
			repairs++
			if a.ParentAttemptID == "" || a.Trigger == "" {
				t.Fatalf("repair attempt must reference parent/trigger: %+v", a)
			}
		}
	}
	if replays < 2 || mainIdx < 0 || repairs != 1 {
		t.Fatalf("attempt purposes = replays:%d mainIdx:%d repairs:%d: %+v", replays, mainIdx, repairs, attempts)
	}
	snap := req.Trace.Snapshot()
	if !snap.Usage.Complete || snap.Usage.UpstreamAttempts != len(attempts) || snap.Usage.ActualAttempts != len(attempts) {
		t.Fatalf("usage totals = %+v, attempts=%d", snap.Usage, len(attempts))
	}
	// Every fake prompt reports 20000 input (19970 uncached + 30 cached) and 20 output.
	if snap.Usage.InputTokens != int64(len(attempts))*20000 || snap.Usage.OutputTokens != int64(len(attempts))*20 {
		t.Fatalf("usage totals = %+v", snap.Usage)
	}
	if snap.Usage.CacheReadTokens != int64(len(attempts))*30 {
		t.Fatalf("cache totals = %+v", snap.Usage)
	}
}
