package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yldm-ai/neo-switch/internal/protocol"
)

func TestTraceCommandListsAndShowsRedactedRecords(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NEOSWITCH_TRACE_DIR", dir)

	var empty bytes.Buffer
	if err := traceCommand(nil, &empty); err != nil {
		t.Fatalf("trace list on empty dir: %v", err)
	}
	if !strings.Contains(empty.String(), "no turn records yet") {
		t.Fatalf("expected empty trace message, got %q", empty.String())
	}

	const (
		promptSecret  = "TOP_SECRET_PROMPT_should_never_be_stored"
		sessionSecret = "sess-secret-123"
		answerSecret  = "RAW_ANSWER_should_never_be_stored"
	)
	digest := protocol.Digest(promptSecret)

	turn := protocol.NewTurn(protocol.ModeStrict, protocol.PolicyRev, "alias-a", "high", "main")
	turn.SetStream(true)
	turn.SetSessionRef(sessionSecret)

	turn.SetInputPlan(
		[]protocol.InputBlockRecord{{
			Order:          1,
			Ref:            "M0001",
			Role:           "user",
			Kind:           "message",
			Parts:          1,
			AttachmentRefs: []string{"attachment-1"},
			Disposition:    "sent",
		}},
		[]protocol.AttachmentRecord{{
			Index:       1,
			Ref:         "attachment-1",
			Name:        "diagram.png",
			MIMEType:    "image/png",
			SizeBytes:   123,
			Ownership:   "message:M0001",
			Disposition: "delivered",
			Segment:     1,
		}},
	)
	turn.SetSegments([]protocol.SegmentRecord{{
		Index:          1,
		Total:          1,
		Refs:           []string{"M0001"},
		AttachmentRefs: []string{"attachment-1"},
		Bytes:          4096,
	}})
	turn.UpdateSegment(1, "stop", "")

	input, uncached, output, cache := int64(100), int64(70), int64(20), int64(30)
	attemptID := turn.AddAttempt(protocol.AttemptRecord{
		Purpose:              "main",
		Origin:               "upstream",
		Backend:              "antigravity-acp",
		Segment:              1,
		Segments:             1,
		Generation:           1,
		RequestedModel:       "alias-a",
		ResolvedModel:        "alias-a",
		SentModel:            "gemini-4-neon",
		SelectionAck:         "accepted",
		ReportedModel:        "gemini-4-neon",
		RequestedEffort:      "high",
		SentEffort:           "high",
		ReportedEffort:       "high",
		UsageSource:          "upstream",
		Termination:          "stop",
		ModelEvidenceSource:  "provider_request+upstream_response",
		EffortEvidenceSource: "acp_session_config",
		Usage: &protocol.UsageRecord{
			InputTokens:         &input,
			UncachedInputTokens: &uncached,
			OutputTokens:        &output,
			CacheReadTokens:     &cache,
			Source:              "upstream",
		},
	})
	turn.UpdateAttempt(attemptID, func(a *protocol.AttemptRecord) {
		a.HistoryReuse = "exact"
	})

	ref := turn.AddAction(protocol.ActionRecord{
		Origin:   "upstream",
		Delivery: "delivered",
		Result:   "pending",
		Kind:     "tool_use",
	})
	turn.UpdateAction(ref, func(a *protocol.ActionRecord) {
		a.Result = "pending"
	})
	turn.SetToolLinks([]protocol.ToolLinkRecord{{
		ClientRef:   "c1",
		InternalRef: "call_ref_1",
		UpstreamRef: "upstream_ref_1",
		Result:      "pending",
		Tool:        "Read",
	}})
	turn.AddDiagnostic(protocol.Diagnostic{
		Code:       "model_mismatch",
		Stage:      protocol.StageUpstream,
		Message:    "prompt digest " + digest + " (raw answer intentionally omitted)",
		ReasonCode: protocol.ReasonModelMismatch,
	})
	turn.AddDiagnostic(protocol.Diagnostic{
		Code:    "local_repair",
		Stage:   protocol.StageTool,
		Message: "repaired " + protocol.Digest(answerSecret),
	})
	record := turn.Snapshot()
	if err := protocol.NewTraceStore(dir).Save(record); err != nil {
		t.Fatalf("save trace: %v", err)
	}

	older := protocol.Record{
		TurnID:    "turn_older_0001",
		PolicyRev: protocol.PolicyRev,
		Mode:      protocol.ModeCompat,
		Purpose:   "background",
		Requests:  []protocol.RequestRecord{},
		Attempts:  []protocol.AttemptRecord{},
		Actions:   []protocol.ActionRecord{},
		CreatedAt: "2026-01-01T00:00:00Z",
		UpdatedAt: "2026-01-01T00:00:00Z",
		Usage:     protocol.UsageTotals{},
	}
	if err := protocol.NewTraceStore(dir).Save(older); err != nil {
		t.Fatalf("save older trace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "turn_broken.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write malformed trace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.name.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write invalid-name trace: %v", err)
	}

	for _, args := range [][]string{nil, {"list"}} {
		var listOut bytes.Buffer
		if err := traceCommand(args, &listOut); err != nil {
			t.Fatalf("trace %v: %v", args, err)
		}
		var entries []traceListEntry
		if err := json.Unmarshal(listOut.Bytes(), &entries); err != nil {
			t.Fatalf("decode list %q: %v", listOut.String(), err)
		}
		if len(entries) != 2 {
			t.Fatalf("expected 2 valid entries, got %+v", entries)
		}
		if entries[0].TurnID != record.TurnID || entries[0].Mode != protocol.ModeStrict || entries[0].Purpose != "main" {
			t.Fatalf("newest entry mismatch: %+v", entries[0])
		}
		if entries[0].Attempts != 1 || entries[0].Segments != 1 || entries[0].Actions != 1 {
			t.Fatalf("counts mismatch: %+v", entries[0])
		}
		if entries[1].TurnID != "turn_older_0001" || entries[1].Mode != protocol.ModeCompat || entries[1].Purpose != "background" {
			t.Fatalf("older entry mismatch: %+v", entries[1])
		}
	}

	var traceOut bytes.Buffer
	if err := traceCommand([]string{record.TurnID}, &traceOut); err != nil {
		t.Fatalf("trace show: %v", err)
	}
	var shown protocol.Record
	if err := json.Unmarshal(traceOut.Bytes(), &shown); err != nil {
		t.Fatalf("decode trace JSON: %v\n%s", err, traceOut.String())
	}
	if shown.TurnID != record.TurnID || shown.Mode != protocol.ModeStrict || shown.PolicyRev != protocol.PolicyRev {
		t.Fatalf("shown header mismatch: %+v", shown)
	}
	if !strings.HasPrefix(shown.SessionRef, "session_") || len(shown.SessionRef) != len("session_")+16 {
		t.Fatalf("session ref must be a truncated digest, got %q", shown.SessionRef)
	}
	if len(shown.Requests) != 1 || !shown.Requests[0].Stream || shown.Requests[0].RequestedModel != "alias-a" {
		t.Fatalf("requests mismatch: %+v", shown.Requests)
	}
	if len(shown.InputPlan) != 1 || len(shown.Attachments) != 1 || shown.Attachments[0].Disposition != "delivered" {
		t.Fatalf("input/attachment evidence mismatch: plan=%+v attachments=%+v", shown.InputPlan, shown.Attachments)
	}
	if len(shown.Segments) != 1 || shown.Segments[0].Terminal != "stop" {
		t.Fatalf("segments mismatch: %+v", shown.Segments)
	}
	if len(shown.Attempts) != 1 {
		t.Fatalf("attempts mismatch: %+v", shown.Attempts)
	}
	attempt := shown.Attempts[0]
	if attempt.RequestedModel != "alias-a" || attempt.SentModel != "gemini-4-neon" || attempt.ReportedModel != "gemini-4-neon" || attempt.SelectionAck != "accepted" {
		t.Fatalf("attempt model fields mismatch: %+v", attempt)
	}
	if attempt.RequestedEffort != "high" || attempt.SentEffort != "high" || attempt.ReportedEffort != "high" || attempt.ModelEvidenceSource == "" || attempt.HistoryReuse != "exact" {
		t.Fatalf("attempt effort/evidence mismatch: %+v", attempt)
	}
	if attempt.Usage == nil || attempt.Usage.InputTokens == nil || *attempt.Usage.InputTokens != 100 || attempt.Usage.OutputTokens == nil || *attempt.Usage.OutputTokens != 20 || attempt.Usage.CacheReadTokens == nil || *attempt.Usage.CacheReadTokens != 30 || attempt.Usage.Source != "upstream" {
		t.Fatalf("attempt usage mismatch: %+v", attempt.Usage)
	}
	if shown.Usage.Complete != true || shown.Usage.InputTokens != 100 || shown.Usage.OutputTokens != 20 || shown.Usage.CacheReadTokens != 30 || shown.Usage.UpstreamAttempts != 1 {
		t.Fatalf("usage totals mismatch: %+v", shown.Usage)
	}
	if len(shown.Actions) != 1 || shown.Actions[0].Result != "pending" || shown.Actions[0].Delivery != "delivered" {
		t.Fatalf("actions mismatch: %+v", shown.Actions)
	}
	if len(shown.ToolLinks) != 1 || shown.ToolLinks[0].Result != "pending" || shown.ToolLinks[0].Tool != "Read" {
		t.Fatalf("tool links mismatch: %+v", shown.ToolLinks)
	}
	if len(shown.Diagnostics) != 2 {
		t.Fatalf("diagnostics mismatch: %+v", shown.Diagnostics)
	}
	for _, d := range shown.Diagnostics {
		if d.Code == "model_mismatch" && (d.ReasonCode != protocol.ReasonModelMismatch || d.Stage != protocol.StageUpstream) {
			t.Fatalf("diagnostic metadata mismatch: %+v", d)
		}
	}
	if shown.ExternalAcceptance != nil {
		t.Fatalf("trace must not invent external acceptance: %+v", shown.ExternalAcceptance)
	}

	raw, err := os.ReadFile(filepath.Join(dir, record.TurnID+".json"))
	if err != nil {
		t.Fatalf("read persisted trace: %v", err)
	}
	for _, target := range []string{traceOut.String(), string(raw)} {
		for _, secret := range []string{promptSecret, sessionSecret, answerSecret} {
			if strings.Contains(target, secret) {
				t.Fatalf("trace leaked secret %q:\n%s", secret, target)
			}
		}
		if !strings.Contains(target, digest) {
			t.Fatalf("trace should keep the prompt digest %q:\n%s", digest, target)
		}
		if !strings.Contains(target, protocol.Digest(answerSecret)) {
			t.Fatalf("trace should keep the repair digest:\n%s", target)
		}
		if strings.Contains(target, `"external_acceptance": {`) {
			t.Fatalf("trace should not fabricate external acceptance:\n%s", target)
		}
	}
}

func TestTraceCommandMissingInvalidAndUsage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NEOSWITCH_TRACE_DIR", dir)

	var out bytes.Buffer
	err := traceCommand([]string{"turn_missing_0000"}, &out)
	if err == nil || !strings.Contains(err.Error(), "unavailable (evidence missing)") {
		t.Fatalf("missing trace must report evidence missing, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("missing trace must not print a record, got %q", out.String())
	}

	err = traceCommand([]string{"../outside"}, &out)
	if err == nil || !strings.Contains(err.Error(), "invalid trace id") {
		t.Fatalf("invalid trace id must be rejected, got %v", err)
	}

	err = traceCommand([]string{"one", "two"}, &out)
	if err == nil || !strings.Contains(err.Error(), "usage: neoswitch trace") {
		t.Fatalf("extra args must return usage, got %v", err)
	}
}

func TestCapabilitiesCommandPrintsBackendTable(t *testing.T) {
	isolateBackendEnv(t, false)
	if err := capabilitiesCommand(); !errors.Is(err, errNoBackend) {
		t.Fatalf("unconfigured capabilities must fail with errNoBackend, got %v", err)
	}

	t.Setenv(backendEnv, backendOpenAI)
	t.Setenv("OPENAI_API_KEY", "test-key-not-real")
	t.Setenv("OPENAI_MODEL", "test-model")

	capture, err := os.CreateTemp(t.TempDir(), "capabilities-*.json")
	if err != nil {
		t.Fatalf("create capture file: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = capture
	callErr := capabilitiesCommand()
	os.Stdout = oldStdout
	closeErr := capture.Close()
	if callErr != nil {
		t.Fatalf("capabilities command: %v", callErr)
	}
	if closeErr != nil {
		t.Fatalf("close capture: %v", closeErr)
	}

	data, err := os.ReadFile(capture.Name())
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var output struct {
		Backend      string `json:"backend"`
		Model        string `json:"model"`
		PolicyRev    string `json:"policy_rev"`
		Capabilities []struct {
			Name  string                `json:"name"`
			Level protocol.SupportLevel `json:"level"`
			Note  string                `json:"note"`
		} `json:"capabilities"`
		Table protocol.CapabilityTable `json:"table"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatalf("decode capabilities JSON: %v\n%s", err, string(data))
	}
	if !strings.Contains(output.Backend, "OpenAI") || output.Model != "test-model" || output.PolicyRev != protocol.PolicyRev {
		t.Fatalf("unexpected capabilities header: %+v", output)
	}
	if len(output.Capabilities) != len(protocol.ConstraintNames()) || len(output.Table) == 0 {
		t.Fatalf("capabilities table incomplete: %+v", output)
	}
	levels := map[string]protocol.SupportLevel{}
	for _, row := range output.Capabilities {
		levels[row.Name] = row.Level
	}
	if levels[protocol.ConstraintMaxTokens] != protocol.SupportNative {
		t.Fatalf("max_tokens must be native for OpenAI, got %q", levels[protocol.ConstraintMaxTokens])
	}
	if levels[protocol.ConstraintParallelToolUse] != protocol.SupportUnsupported {
		t.Fatalf("parallel_tool_use must be unsupported for OpenAI, got %q", levels[protocol.ConstraintParallelToolUse])
	}
	if output.Table[protocol.ConstraintMaxTokens].Level != protocol.SupportNative {
		t.Fatalf("raw table mismatch: %+v", output.Table)
	}
}
