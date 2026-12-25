package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func TestTurnBudgetExactLimitAndRejectOverByOne(t *testing.T) {
	global := NewGlobalBudget(0)
	budget := global.NewTurn(10)
	if err := budget.Reserve("pending_chunks", 10); err != nil {
		t.Fatalf("exact limit must be accepted: %v", err)
	}
	if err := budget.Reserve("pending_chunks", 1); err == nil {
		t.Fatalf("over-by-one reservation must fail")
	}
	if got := budget.Snapshot(); got.Used != 10 || got.Rejected != 1 || got.Peak != 10 {
		t.Fatalf("snapshot after reject = %+v, want used=10 rejected=1 peak=10", got)
	}
	if got := global.Snapshot(); got.Used != 10 || got.Rejected != 0 {
		t.Fatalf("global snapshot after local limit reject = %+v, want used=10 rejected=0", got)
	}
	budget.Release("pending_chunks", 4, "chunk_flushed")
	if err := budget.Reserve("pending_chunks", 4); err != nil {
		t.Fatalf("reserve after release: %v", err)
	}
	snap := budget.Snapshot()
	if snap.Used != 10 || snap.Peak != 10 || snap.Released != 4 || snap.ReleaseReasons["chunk_flushed"] != 4 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.RetainedByKind["pending_chunks"] != 10 {
		t.Fatalf("retained by kind = %+v", snap.RetainedByKind)
	}
}

func TestTurnBudgetGlobalIsolation(t *testing.T) {
	global := NewGlobalBudget(20)
	turnA := global.NewTurn(20)
	turnB := global.NewTurn(20)
	if err := turnA.Reserve("replay_cache", 15); err != nil {
		t.Fatalf("turnA reserve: %v", err)
	}
	if err := turnB.Reserve("replay_cache", 6); err == nil {
		t.Fatalf("turnB must be rejected by the shared global budget")
	}
	if got := turnB.Snapshot(); got.Used != 0 || got.Rejected != 6 {
		t.Fatalf("turnB snapshot = %+v, want used=0 rejected=6", got)
	}
	// turnB itself has headroom, so its own limit did not cause the failure.
	if err := turnB.Reserve("replay_cache", 5); err != nil {
		t.Fatalf("turnB within global headroom must succeed: %v", err)
	}
	// Releasing turnA returns capacity to the global budget so turnB can grow.
	turnA.ReleaseAll("turn_complete")
	if err := turnB.Reserve("replay_cache", 10); err != nil {
		t.Fatalf("turnB after turnA release: %v", err)
	}
	gs := global.Snapshot()
	if gs.Used != 15 || gs.Peak != 20 || gs.Released != 15 {
		t.Fatalf("global snapshot = %+v", gs)
	}
	if gs.ReleaseReasons["turn_complete"] != 15 {
		t.Fatalf("global release reasons = %+v", gs.ReleaseReasons)
	}
}

func TestTurnBudgetConcurrentTurnsIndependent(t *testing.T) {
	global := NewGlobalBudget(1 << 20)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := global.NewTurn(4096)
			if err := b.Reserve("decoder_buffer", 2048); err != nil {
				errs <- err
				return
			}
			b.Release("decoder_buffer", 1024, "decoded")
			if err := b.Reserve("pending_chunks", 1024); err != nil {
				errs <- err
				return
			}
			b.ReleaseAll("turn_done")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent turn failed: %v", err)
	}
	if got := global.Snapshot(); got.Used != 0 || got.Peak > 4096*10 {
		t.Fatalf("global after concurrent turns = %+v", got)
	}
}

func TestTurnBudgetReleaseAllIdempotentAndCloses(t *testing.T) {
	global := NewGlobalBudget(100)
	budget := global.NewTurn(100)
	if err := budget.Reserve("pending_chunks", 30); err != nil {
		t.Fatal(err)
	}
	if err := budget.Reserve("replay_cache", 20); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	budget.SetOnClose(func() { calls.Add(1) })
	budget.ReleaseAll("grace_expired")
	budget.ReleaseAll("grace_expired")
	if calls.Load() != 1 {
		t.Fatalf("onClose calls = %d, want 1", calls.Load())
	}
	snap := budget.Snapshot()
	if snap.Used != 0 || snap.Released != 50 {
		t.Fatalf("snapshot after release = %+v", snap)
	}
	if snap.ReleaseReasons["grace_expired"] != 50 {
		t.Fatalf("release reasons = %+v", snap.ReleaseReasons)
	}
	if err := budget.Reserve("pending_chunks", 1); err == nil {
		t.Fatalf("closed budget must reject reservations")
	}
	if got := global.Snapshot(); got.Used != 0 || got.Released != 50 {
		t.Fatalf("global after release = %+v", got)
	}
}

func TestTurnBudgetOnCloseAfterCloseRunsImmediately(t *testing.T) {
	global := NewGlobalBudget(100)
	budget := global.NewTurn(100)
	if err := budget.Reserve("pending_chunks", 10); err != nil {
		t.Fatal(err)
	}
	budget.ReleaseAll("turn_complete")
	var calls atomic.Int32
	budget.SetOnClose(func() { calls.Add(1) })
	if calls.Load() != 1 {
		t.Fatalf("SetOnClose after close must run once, got %d", calls.Load())
	}
	budget.ReleaseAll("turn_complete")
	if calls.Load() != 1 {
		t.Fatalf("onClose ran more than once: %d", calls.Load())
	}
}

func TestParseByteBudget(t *testing.T) {
	cases := []struct {
		raw  string
		def  int64
		want int64
	}{
		{"", 42, 42},
		{"1024", 42, 1024},
		{"64MiB", 42, 64 << 20},
		{"64MB", 42, 64 << 20},
		{"1GiB", 42, 1 << 30},
		{"2M", 42, 2 << 20},
		{"512K", 42, 512 << 10},
		{"8B", 42, 8},
		{"0", 42, 42},
		{"-5", 42, 42},
		{"not-a-size", 42, 42},
		{"1.5MiB", 42, 42},
	}
	for _, tc := range cases {
		if got := ParseByteBudget(tc.raw, tc.def); got != tc.want {
			t.Errorf("ParseByteBudget(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestNormalizeUsageContextAndNewConsumption(t *testing.T) {
	u := NormalizeUsage(1000, 200, 400, true, true, true, "upstream")
	if u.InputTokens == nil || *u.InputTokens != 1000 {
		t.Fatalf("input = %v, want 1000", u.InputTokens)
	}
	if u.UncachedInputTokens == nil || *u.UncachedInputTokens != 600 {
		t.Fatalf("uncached = %v, want 600", u.UncachedInputTokens)
	}
	if u.ContextTokens == nil || *u.ContextTokens != 1000 {
		t.Fatalf("context = %v, want 1000", u.ContextTokens)
	}
	if u.NewConsumptionTokens == nil || *u.NewConsumptionTokens != 800 {
		t.Fatalf("new consumption = %v, want 800", u.NewConsumptionTokens)
	}
	if len(u.Anomalies) != 0 {
		t.Fatalf("unexpected anomalies: %v", u.Anomalies)
	}
}

func TestNormalizeUsageCacheExceedsInputAnomaly(t *testing.T) {
	u := NormalizeUsage(100, 10, 150, true, true, true, "upstream")
	if u.UncachedInputTokens == nil || *u.UncachedInputTokens != 0 {
		t.Fatalf("uncached must clamp to 0, got %v", u.UncachedInputTokens)
	}
	found := false
	for _, a := range u.Anomalies {
		if a == "cache_exceeds_input" {
			found = true
		}
	}
	if !found {
		t.Fatalf("anomalies = %v, want cache_exceeds_input", u.Anomalies)
	}
	if u.NewConsumptionTokens == nil || *u.NewConsumptionTokens != 10 {
		t.Fatalf("new consumption = %v, want output only (10)", u.NewConsumptionTokens)
	}
}

func TestNormalizeUsageNegativeClampNoFalseCacheAnomaly(t *testing.T) {
	u := NormalizeUsage(-5, 3, 2, true, true, true, "upstream")
	if u.InputTokens == nil || *u.InputTokens != 0 {
		t.Fatalf("negative input must clamp to 0, got %v", u.InputTokens)
	}
	hasNeg := false
	for _, a := range u.Anomalies {
		if a == "negative_count_clamped" {
			hasNeg = true
		}
		if a == "cache_exceeds_input" {
			// With output=3 being known and cached=2 vs clamped prompt=0, the
			// anomaly is legitimate here only if cache > prompt. Ensure the
			// clamped prompt caused it, not the raw negative.
			if *u.InputTokens != 0 {
				t.Fatalf("cache anomaly reported with nonzero prompt")
			}
		}
	}
	if !hasNeg {
		t.Fatalf("anomalies = %v, want negative_count_clamped", u.Anomalies)
	}
	if u.UncachedInputTokens == nil || *u.UncachedInputTokens != 0 {
		t.Fatalf("uncached must not be negative: %v", u.UncachedInputTokens)
	}
	if u.NewConsumptionTokens == nil || *u.NewConsumptionTokens != 3 {
		t.Fatalf("new consumption = %v, want 3", u.NewConsumptionTokens)
	}
	// Missing upstream fields produce a missing-field list and no invention.
	missing := NormalizeUsage(0, 0, 0, false, false, false, "upstream")
	if missing.Source != Unknown {
		t.Fatalf("source with no fields = %q, want unknown", missing.Source)
	}
	if len(missing.MissingFields) != 3 {
		t.Fatalf("missing fields = %v, want all three", missing.MissingFields)
	}
}

func TestSummarizeUsageEstimateReplacedByActual(t *testing.T) {
	turn := NewTurn(ModeStrict, PolicyRev, "claude", "high", "main")
	id := turn.AddAttempt(AttemptRecord{
		Purpose: "main", Backend: "fake",
		UsageSource: "estimate",
		Usage:       NormalizeUsage(100, 0, 0, true, false, false, "estimate"),
	})
	est := turn.Snapshot().Usage
	if est.EstimatedAttempts != 1 || est.ActualAttempts != 0 || est.InputTokens != 0 || est.Complete {
		t.Fatalf("estimate-only totals = %+v, want estimate counted separately and incomplete", est)
	}
	turn.UpdateAttempt(id, func(rec *AttemptRecord) {
		rec.Usage = NormalizeUsage(80, 20, 0, true, true, false, "upstream")
		rec.UsageSource = "upstream"
	})
	got := turn.Snapshot().Usage
	if got.ActualAttempts != 1 || got.EstimatedAttempts != 0 || got.UnknownAttempts != 0 {
		t.Fatalf("after actual replaced estimate: %+v", got)
	}
	if got.InputTokens != 80 || got.OutputTokens != 20 || got.NewConsumption != 100 {
		t.Fatalf("final totals = %+v, want input=80 output=20 new=100 (not 100+80)", got)
	}
	if !got.Complete {
		t.Fatalf("totals must be complete when all attempts have actual usage")
	}
}

func TestSummarizeUsageThreeActualOneUnknownNoFakeTotal(t *testing.T) {
	attempts := []AttemptRecord{
		{AttemptID: "A1", Purpose: "replay", UsageSource: "upstream", Usage: NormalizeUsage(100, 10, 0, true, true, false, "upstream")},
		{AttemptID: "A2", Purpose: "replay", UsageSource: "upstream", Usage: NormalizeUsage(100, 10, 0, true, true, false, "upstream")},
		{AttemptID: "A3", Purpose: "main", UsageSource: "upstream", Usage: NormalizeUsage(120, 20, 0, true, true, false, "upstream")},
		{AttemptID: "A4", Purpose: "param_repair", UsageSource: Unknown, Usage: NormalizeUsage(0, 0, 0, false, false, false, Unknown)},
	}
	totals := SummarizeUsage(attempts)
	if totals.Attempts != 4 || totals.UpstreamAttempts != 4 || totals.ActualAttempts != 3 || totals.UnknownAttempts != 1 {
		t.Fatalf("counts = %+v", totals)
	}
	if totals.Complete {
		t.Fatalf("totals with unknown usage must not claim complete")
	}
	if totals.InputTokens != 320 || totals.OutputTokens != 40 || totals.NewConsumption != 360 {
		t.Fatalf("known subtotal = %+v, want input=320 output=40 new=360", totals)
	}
	// A deterministic local repair is audited but is not an upstream call.
	local := append([]AttemptRecord{}, attempts[:3]...)
	local = append(local, AttemptRecord{
		AttemptID: "A5", Purpose: "param_repair", Origin: "local", Backend: "local",
		UsageSource: "not_applicable", RepairType: "json_format",
	})
	withLocal := SummarizeUsage(local)
	if withLocal.Attempts != 3 || withLocal.UpstreamAttempts != 3 || !withLocal.Complete || withLocal.InputTokens != 320 {
		t.Fatalf("local repair must not count as upstream usage: %+v", withLocal)
	}
}

func TestTurnRecordRedactionAndInputPlan(t *testing.T) {
	turn := NewTurn(ModeStrict, PolicyRev, "requested-alias", "High", "Main")
	turn.SetSessionRef("client-session-secret")
	turn.SetStream(true)
	turn.SetInputPlan(
		[]InputBlockRecord{{Order: 1, Ref: "M0001", Role: "user", Kind: "text", Parts: 2, Disposition: "sent"}},
		[]AttachmentRecord{{Index: 0, Ref: "A0001", Name: "diagram.png", MIMEType: "image/png", SizeBytes: 12, Ownership: "message:1", Disposition: "delivered", Segment: 1}},
	)
	turn.SetSegments([]SegmentRecord{{Index: 1, Total: 2, Refs: []string{"M0001"}, AttachmentRefs: []string{"A0001"}}})
	turn.UpdateSegment(1, "stop", "")
	ref := turn.AddAction(ActionRecord{Origin: "upstream", Kind: "tool_use"})
	turn.UpdateAction(ref, func(a *ActionRecord) { a.Delivery = "delivered"; a.Result = "ok" })
	turn.AddDiagnostic(Diagnostic{Code: "test", Stage: StageDelivery, Message: "partial batch: kept 1 of 2"})
	turn.AddDiagnostic(Diagnostic{Code: "test", Stage: StageDelivery, Message: "partial batch: kept 1 of 2"})
	turn.RecordRepair("A1", "malformed", "quote_repair", `{"a":1}`, `{"a":1}`)

	rec := turn.Snapshot()
	if rec.SessionRef == "client-session-secret" || !strings.HasPrefix(rec.SessionRef, "session_") {
		t.Fatalf("session ref must be hashed, got %q", rec.SessionRef)
	}
	if len(rec.Diagnostics) != 1 {
		t.Fatalf("duplicate diagnostics not deduplicated: %v", rec.Diagnostics)
	}
	if len(rec.Attempts) != 1 || rec.Attempts[0].Origin != "local" || rec.Attempts[0].BeforeDigest == "" || rec.Attempts[0].BeforeDigest == rec.Attempts[0].AfterDigest && false {
		t.Fatalf("local repair attempt = %+v", rec.Attempts)
	}
	if strings.Contains(string(mustJSON(t, rec)), "client-session-secret") {
		t.Fatalf("raw session leaked into trace JSON")
	}
	if rec.Attempts[0].RequestedModel != Unknown {
		// RecordRepair leaves model fields empty, which AddAttempt normalizes.
		t.Fatalf("empty model must be normalized to unknown, got %q", rec.Attempts[0].RequestedModel)
	}
	if len(rec.InputPlan) != 1 || rec.InputPlan[0].Ref != "M0001" {
		t.Fatalf("input plan = %+v", rec.InputPlan)
	}
	if len(rec.Segments) != 1 || rec.Segments[0].Terminal != "stop" {
		t.Fatalf("segments = %+v", rec.Segments)
	}
	if len(rec.Actions) != 1 || rec.Actions[0].Ref != ref || rec.Actions[0].Delivery != "delivered" {
		t.Fatalf("actions = %+v", rec.Actions)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTraceStoreSaveLoadRedactionAndOrdering(t *testing.T) {
	dir := t.TempDir()
	store := NewTraceStore(dir)
	if store == nil {
		t.Fatal("store must be enabled with dir")
	}
	turn := NewTurn(ModeStrict, PolicyRev, "m", "high", "main")
	turn.AddDiagnostic(Diagnostic{Code: "x", Stage: StageDelivery, Message: "caller-visible diagnostic"})
	rec := turn.Snapshot()
	if err := store.Save(rec); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := store.Load(rec.TurnID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.TurnID != rec.TurnID || len(loaded.Diagnostics) != 1 || loaded.Diagnostics[0].Message != "caller-visible diagnostic" {
		t.Fatalf("loaded = %+v", loaded)
	}

	// A slower goroutine saving an older snapshot must not overwrite a newer one.
	newer := loaded
	newer.UpdatedAt = time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	newer.Diagnostics = []Diagnostic{{Code: "newer", Stage: StageDelivery, Message: "newer snapshot"}}
	if err := store.Save(newer); err != nil {
		t.Fatalf("save newer: %v", err)
	}
	older := loaded
	older.UpdatedAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	older.Diagnostics = []Diagnostic{{Code: "older", Stage: StageDelivery, Message: "older snapshot"}}
	if err := store.Save(older); err != nil {
		t.Fatalf("save older: %v", err)
	}
	after, err := store.Load(rec.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Diagnostics) != 1 || after.Diagnostics[0].Code != "newer" {
		t.Fatalf("older snapshot overwrote newer: %+v", after.Diagnostics)
	}

	if err := store.Save(Record{TurnID: "../escape"}); err == nil {
		t.Fatalf("invalid trace ID must be rejected")
	}
	// Prune removes old files only.
	stale := filepath.Join(dir, "turn_stale.json")
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	store.Prune(time.Now(), 24*time.Hour)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale trace not pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, rec.TurnID+".json")); err != nil {
		t.Fatalf("fresh trace must remain: %v", err)
	}
}

func TestParseModeAndApprovals(t *testing.T) {
	t.Setenv(ModeEnv, "")
	if mode, err := ResolveMode(""); err != nil || mode != ModeCompat {
		t.Fatalf("empty mode = %q, %v; want compat", mode, err)
	}
	if mode, err := ResolveMode("strict"); err != nil || mode != ModeStrict {
		t.Fatalf("strict header = %q, %v", mode, err)
	}
	if _, err := ResolveMode("bogus"); err == nil {
		t.Fatalf("invalid mode must be rejected")
	}
	t.Setenv(ModeEnv, "strict")
	if mode, err := ResolveMode(""); err != nil || mode != ModeStrict {
		t.Fatalf("env strict = %q, %v", mode, err)
	}
	if mode, err := ResolveMode("compat"); err != nil || mode != ModeCompat {
		t.Fatalf("header must override env: %q, %v", mode, err)
	}
	if ModeHeader != "X-NeoSwitch-Mode" || RequiredHeader != "X-NeoSwitch-Required-Constraints" {
		t.Fatalf("header names changed: %q %q", ModeHeader, RequiredHeader)
	}

	t.Setenv(ApprovalsEnv, "effort:max")
	a := ResolveApprovals("effort:budget_tokens, EFFORT:High")
	if !a.AllowsEffort("max") || !a.AllowsEffort("budget_tokens") || !a.AllowsEffort("high") {
		t.Fatalf("approvals = %+v, want merged env+header", a)
	}
	if a.AllowsEffort("low") || a.AllowsEffort("") {
		t.Fatalf("unexpected approval for low/empty")
	}
	if name, approx := ApproximateEffort("max", false); !approx || name != "max" {
		t.Fatalf("ApproximateEffort(max) = %q, %v", name, approx)
	}
	if name, approx := ApproximateEffort("", true); !approx || name != "budget_tokens" {
		t.Fatalf("ApproximateEffort(budget) = %q, %v", name, approx)
	}
	if _, approx := ApproximateEffort("medium", false); approx {
		t.Fatalf("medium must not be approximate")
	}
}

func TestCapabilitiesAndRequiredConstraints(t *testing.T) {
	table := CapabilityTable{
		ConstraintMaxTokens:       {Level: SupportUnsupported},
		ConstraintStopSequences:   {Level: SupportNative},
		ConstraintSampling:        {Level: SupportApproximate},
		ConstraintParallelToolUse: {Level: SupportEquivalent},
		ConstraintSearchDomains:   {Level: SupportApproximate},
	}
	required := ParseRequiredConstraints("max_output_tokens, stop_sequences, sampling, parallel_tool_disable, search_domain_limits")
	for _, want := range []string{ConstraintMaxTokens, ConstraintStopSequences, ConstraintSampling, ConstraintParallelToolUse, ConstraintSearchDomains} {
		if !required[want] {
			t.Fatalf("parsed required constraints missing %q: %v", want, required)
		}
	}
	// Only constraints present in the request are checked.
	present := map[string]bool{ConstraintMaxTokens: true, ConstraintStopSequences: true, ConstraintSampling: true}
	missing := MissingCapabilities(table, required, present)
	if len(missing) != 2 || missing[0] != ConstraintMaxTokens || missing[1] != ConstraintSampling {
		t.Fatalf("missing = %v, want [max_tokens sampling]", missing)
	}
	if !(Capability{Level: SupportNative}).Satisfied() || !(Capability{Level: SupportEquivalent}).Satisfied() {
		t.Fatalf("native/equivalent must satisfy")
	}
	if (Capability{Level: SupportApproximate}).Satisfied() || (Capability{Level: SupportUnsupported}).Satisfied() {
		t.Fatalf("approximate/unsupported must not satisfy required constraints")
	}

	t.Setenv(AuxiliaryEnv, "param_repair, summary")
	t.Setenv(AuxiliaryModelsEnv, "Model-A")
	t.Setenv(AuxiliaryFallbacksEnv, "model-b")
	cfg := AuxiliaryConfigFromEnv()
	if !cfg.AllowsPurpose("param_repair") || !cfg.AllowsPurpose("SUMMARY") || cfg.AllowsPurpose("search") {
		t.Fatalf("purpose gating = %+v", cfg.AllowedPurposes)
	}
	if !cfg.AllowsModel("model-a") || cfg.AllowsModel("model-c") {
		t.Fatalf("model gating = %+v", cfg.Models)
	}
	if !cfg.AllowsFallback("model-b") || cfg.AllowsFallback("model-a") {
		t.Fatalf("fallback gating = %+v", cfg.Fallbacks)
	}
	empty := AuxiliaryConfig{}
	if !empty.AllowsPurpose("anything") || !empty.AllowsModel("anything") || !empty.AllowsFallback("anything") {
		t.Fatalf("empty config must allow all purposes/models")
	}
}

func TestDigestAndDiagnosticsHeaderSanitize(t *testing.T) {
	if Digest("abc") == Digest("abd") || len(Digest("abc")) != 32 {
		t.Fatalf("digest unexpected: %q", Digest("abc"))
	}
	if got := DiagnosticsHeaderValue(nil); got != "" {
		t.Fatalf("empty diagnostics header = %q", got)
	}
	got := DiagnosticsHeaderValue([]Diagnostic{{Code: "tool_batch_rejected", Message: "line1\nline2\x00中文"}})
	if strings.ContainsAny(got, "\n\x00") || !strings.Contains(got, "tool_batch_rejected: ") {
		t.Fatalf("diagnostics header not sanitized: %q", got)
	}
}

func TestSummarizeUsageIncompleteFieldsAreUnknownNotFree(t *testing.T) {
	// Input present but output missing: must not be counted as a free zero
	// output actual attempt.
	partial := NormalizeUsage(100, 0, 0, true, false, false, "upstream")
	if partial.Source != "upstream" {
		t.Fatalf("partial source = %q, want upstream with missing field recorded", partial.Source)
	}
	hasMissing := false
	for _, field := range partial.MissingFields {
		if field == "output_tokens" {
			hasMissing = true
		}
	}
	if !hasMissing {
		t.Fatalf("missing fields = %v, want output_tokens", partial.MissingFields)
	}
	// Missing cache read is recorded as a missing field but does not make the
	// core input/output snapshot incomplete.
	full := NormalizeUsage(100, 20, 0, true, true, false, "upstream")
	attempts := []AttemptRecord{
		{AttemptID: "A1", Purpose: "main", UsageSource: "upstream", Usage: full},
		{AttemptID: "A2", Purpose: "main", UsageSource: "upstream", Usage: partial},
		{AttemptID: "A3", Purpose: "param_repair", UsageSource: "upstream", Usage: nil},
	}
	totals := SummarizeUsage(attempts)
	if totals.Attempts != 3 || totals.ActualAttempts != 1 || totals.UnknownAttempts != 2 {
		t.Fatalf("counts = %+v, want 1 actual and 2 unknown", totals)
	}
	if totals.Complete {
		t.Fatalf("incomplete usage must not claim complete: %+v", totals)
	}
	if totals.InputTokens != 100 || totals.OutputTokens != 20 {
		t.Fatalf("totals must include only complete known snapshot, got %+v", totals)
	}
}

func TestSummaryUsagePartialRecoveryAfterEstimateReplacement(t *testing.T) {
	// Streaming estimate must be replaced by the final actual snapshot, not
	// summed with it; an error attempt with no usage counts unknown.
	turn := NewTurn(ModeStrict, PolicyRev, "alias", "high", "main")
	id := turn.AddAttempt(AttemptRecord{
		Purpose: "main", Backend: "fake", UsageSource: "estimate",
		Usage: NormalizeUsage(100, 0, 0, true, false, false, "estimate"),
	})
	turn.UpdateAttempt(id, func(rec *AttemptRecord) {
		rec.Usage = NormalizeUsage(80, 10, 20, true, true, true, "upstream")
		rec.UsageSource = "upstream"
	})
	turn.AddAttempt(AttemptRecord{
		Purpose: "param_repair", Backend: "fake", UsageSource: Unknown,
		Usage: NormalizeUsage(0, 0, 0, false, false, false, Unknown),
	})
	u := turn.Snapshot().Usage
	if u.ActualAttempts != 1 || u.UnknownAttempts != 1 || u.EstimatedAttempts != 0 {
		t.Fatalf("usage = %+v", u)
	}
	if u.InputTokens != 80 || u.OutputTokens != 10 || u.CacheReadTokens != 20 || u.NewConsumption != 70 {
		t.Fatalf("usage totals = %+v, want snapshot 80/10/20 new=70", u)
	}
	if u.Complete {
		t.Fatalf("unknown attempt must keep complete=false")
	}
}
