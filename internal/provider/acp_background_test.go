package provider

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

type modelAnswer struct{ session, model, level string }

func askModel(t *testing.T, a *AntigravityACP, req translate.Request) modelAnswer {
	t.Helper()
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var m modelAnswer
	if _, err := fmt.Sscanf(generatedText(t, resp), "%s %s %s", &m.session, &m.model, &m.level); err != nil {
		t.Fatalf("answer %q", generatedText(t, resp))
	}
	return m
}

func originRequest(text string, origin translate.Origin, tools bool) translate.Request {
	req := textRequest(text)
	req.Origin = origin
	if tools {
		req.Config = &genai.GenerateContentConfig{Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "Read"}}}}}
	}
	return req
}

func TestBackgroundRequestsUseTheBackgroundModel(t *testing.T) {
	a := newFakeACP(t, "model")
	a.background = "gemini-a-flash"
	for _, tc := range []struct {
		name   string
		origin translate.Origin
		tools  bool
		want   string
	}{
		{"main thread", translate.Origin{Session: "s", Class: "main", Kind: "main"}, true, DefaultModel},
		{"prompt suggestion", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true, "gemini-a-flash"},
		{"session title", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}, false, "gemini-a-flash"},
		{"memory extraction", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}, true, DefaultModel},
		{"compaction", translate.Origin{Session: "s", Class: "compaction"}, false, DefaultModel},
		{"subagent", translate.Origin{Session: "s", Class: "subagent", Agent: "a1"}, false, DefaultModel},
		{"agent in the background", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction", Agent: "dream"}, false, DefaultModel},
		{"subagent summary extraction", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction", Agent: "sub-1"}, true, DefaultModel},
		{"agent followup stays on main", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation", Agent: "sub-1"}, false, DefaultModel},
		{"older Claude Code", translate.Origin{}, false, DefaultModel},
	} {
		if got := askModel(t, a, originRequest(tc.name, tc.origin, tc.tools)); got.model != tc.want {
			t.Errorf("%s: answered by %s, want %s", tc.name, got.model, tc.want)
		}
	}
	// Session-level summary-extraction carrying tools with tool_choice: none has no callable tools and routes to the background model, while agent-scoped summary-extraction still keeps the main model.
	for _, tc := range []struct {
		name   string
		origin translate.Origin
		want   string
	}{
		{"session summary with tool_choice none", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}, "gemini-a-flash"},
		{"agent summary with tool_choice none stays on main", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction", Agent: "sub-1"}, DefaultModel},
	} {
		req := originRequest(tc.name, tc.origin, true)
		req.Config.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone}}
		if got := askModel(t, a, req); got.model != tc.want || got.level != "low" {
			t.Errorf("%s: got %+v, want model %s level low", tc.name, got, tc.want)
		}
	}
}

// A session is continued only by a request for the model that answers it. Requests of one owner can ask for different models: a session title and memory extraction are both summary-extraction, without and with tools.
func TestSessionsAreNotContinuedAcrossModels(t *testing.T) {
	a := newFakeACP(t, "model")
	a.background = "gemini-a-flash"
	origin := translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}
	title := originRequest("name this session", origin, false)
	resp, err := a.Generate(context.Background(), title)
	if err != nil {
		t.Fatal(err)
	}
	answer := generatedText(t, resp)
	memory := continueWith(title, answer, "now extract memories")
	memory.Origin = origin
	memory.Config = originRequest("", origin, true).Config
	if got := askModel(t, a, memory); got.model != DefaultModel || strings.HasPrefix(answer, got.session+" ") {
		t.Fatalf("memory extraction continued the flash session: %+v after %q", got, answer)
	}
}

// Background requests and auxiliary summary-extraction (including agent-scoped subagent progress summaries) cap thinking to low so neither fast models that also offer xhigh (such as gemini-4-hydrogen) nor main-model background summaries stall on high/xhigh reasoning, while main-thread, subagent, and non-summary auxiliary agent requests follow Claude Code's effort setting (skipping levels their model lacks).
func TestThoughtLevelFollowsTheSessionsModel(t *testing.T) {
	a := newFakeACP(t, "model")
	a.background = "gemini-a-flash"
	req := originRequest("suggest", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true)
	req.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, req); got.model != "gemini-a-flash" || got.level != "low" {
		t.Fatalf("got %+v; background request should cap thought level to low", got)
	}
	mem := originRequest("extract memory", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}, true)
	mem.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, mem); got.model != DefaultModel || got.level != "low" {
		t.Fatalf("tool-bearing summary-extraction = %+v, want model %s and level low", got, DefaultModel)
	}
	title := originRequest("name session", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction"}, false)
	title.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, title); got.model != "gemini-a-flash" || got.level != "low" {
		t.Fatalf("tool-free summary-extraction = %+v, want model gemini-a-flash and level low", got)
	}
	subSummary := originRequest("subagent summary", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction", Agent: "sub-1"}, true)
	subSummary.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, subSummary); got.model != DefaultModel || got.level != "low" {
		t.Fatalf("subagent summary-extraction = %+v, want model %s and level low", got, DefaultModel)
	}
	dreamSummary := originRequest("auto dream summary", translate.Origin{Session: "s", Class: "auxiliary", Kind: "summary-extraction", Agent: "dream"}, false)
	dreamSummary.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, dreamSummary); got.model != DefaultModel || got.level != "low" {
		t.Fatalf("named auxiliary summary-extraction = %+v, want model %s and level low", got, DefaultModel)
	}
	namedAux := originRequest("auto dream", translate.Origin{Session: "s", Class: "auxiliary", Kind: "main", Agent: "dream"}, false)
	namedAux.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, namedAux); got.model != DefaultModel || got.level != "high" {
		t.Fatalf("non-summary named auxiliary agent = %+v, want model %s and level high", got, DefaultModel)
	}
	subagent := originRequest("blocking subagent", translate.Origin{Session: "s", Class: "subagent", Kind: "blocking-subagent", Agent: "sub-1"}, true)
	subagent.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, subagent); got.model != DefaultModel || got.level != "high" {
		t.Fatalf("blocking subagent = %+v, want model %s and level high", got, DefaultModel)
	}
	main := originRequest("main", translate.Origin{Session: "s", Class: "main", Kind: "main"}, true)
	main.ThinkingLevel = genai.ThinkingLevelHigh
	if got := askModel(t, a, main); got.level != "high" {
		t.Fatalf("main thread level %+v", got)
	}
	mainXHigh := originRequest("main-xhigh", translate.Origin{Session: "s", Class: "main", Kind: "main"}, true)
	mainXHigh.ThinkingLevel = genai.ThinkingLevel("XHIGH")
	if got := askModel(t, a, mainXHigh); got.level != "unset" {
		t.Fatalf("main thread unavailable xhigh level = %+v, want unset", got)
	}
}

func TestBackgroundModelFallbackLadderAndSessionReuse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offered string
		want    string
	}{
		{"current agy picks hydrogen", DefaultModel + ",gemini-4-carbon,gemini-4-hydrogen", "gemini-4-hydrogen"},
		{"carbon fallback", DefaultModel + ",gemini-4-carbon", "gemini-4-carbon"},
		{"older agy picks 3.8-flash", DefaultModel + ",gemini-3.8-flash", "gemini-3.8-flash"},
		{"main only falls back", DefaultModel, DefaultModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FAKE_ACP_MODELS", tc.offered)
			a := newFakeACP(t, "model")
			a.background = DefaultBackgroundModel
			origin := translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}
			req1 := originRequest("first", origin, true)
			resp1, err := a.Generate(context.Background(), req1)
			if err != nil {
				t.Fatalf("turn 1: %v", err)
			}
			var m1 modelAnswer
			if _, err := fmt.Sscanf(generatedText(t, resp1), "%s %s %s", &m1.session, &m1.model, &m1.level); err != nil {
				t.Fatalf("turn 1 answer %q", generatedText(t, resp1))
			}
			if m1.model != tc.want {
				t.Fatalf("turn 1 model = %s, want %s", m1.model, tc.want)
			}
			// Second turn must reuse the same ACP session with the resolved model.
			req2 := continueWith(req1, generatedText(t, resp1), "second")
			req2.Origin = origin
			m2 := askModel(t, a, req2)
			if m2.model != tc.want || m2.session != m1.session {
				t.Fatalf("turn 2 = %+v, want same session %s and model %s", m2, m1.session, tc.want)
			}
		})
	}
}

func TestBackgroundResolutionResetsAcrossConnections(t *testing.T) {
	a := &AntigravityACP{model: DefaultModel, background: DefaultBackgroundModel}
	req := originRequest("suggest", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true)
	c1 := &acpConn{}
	c1.resolveBackground([]string{DefaultModel}, DefaultModel, a.backgroundCandidates())
	if got := a.modelFor(c1, req); got != DefaultModel {
		t.Fatalf("conn 1 modelFor = %s, want %s", got, DefaultModel)
	}
	c2 := &acpConn{}
	c2.resolveBackground([]string{DefaultModel, "gemini-4-hydrogen"}, DefaultModel, a.backgroundCandidates())
	if got := a.modelFor(c2, req); got != "gemini-4-hydrogen" {
		t.Fatalf("conn 2 modelFor = %s, want gemini-4-hydrogen", got)
	}
}

func TestMultiPromptReplayUsesLowThinkingForIntermediateChunks(t *testing.T) {
	a := newFakeACP(t, "effort-history")
	big := strings.Repeat("a", acpPromptBudget/2+10_000)
	req := translate.Request{
		Contents: []*genai.Content{
			genai.NewContentFromText(big, genai.RoleUser),
			genai.NewContentFromText("ok", genai.RoleModel),
			genai.NewContentFromText(big, genai.RoleUser),
		},
		ThinkingLevel: genai.ThinkingLevelHigh,
		Origin:        translate.Origin{Session: "s", Class: "main", Kind: "main"},
	}
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	got := generatedText(t, resp)
	if !strings.HasPrefix(got, "low,") || !strings.HasSuffix(got, ",high") {
		t.Fatalf("replay thought levels = %q, want low,... then high", got)
	}
}

func TestBackgroundModelTheirPlanLacksUsesTheMainModel(t *testing.T) {
	a := newFakeACP(t, "model")
	a.background = "gemini-not-offered"
	suggestion := originRequest("suggest", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true)
	for i := 0; i < 2; i++ {
		if got := askModel(t, a, suggestion); got.model != DefaultModel {
			t.Fatalf("request %d answered by %s", i, got.model)
		}
	}
}

func TestBackgroundModelSetting(t *testing.T) {
	for _, tc := range []struct {
		env        *string
		main, want string
	}{
		{nil, DefaultModel, DefaultBackgroundModel},
		{ptr("main"), DefaultModel, ""},
		{ptr("MAIN"), DefaultModel, ""},
		{ptr("gemini-other"), DefaultModel, "gemini-other"},
		{ptr(DefaultModel), DefaultModel, ""},
		// A main model the user chose is theirs: without the variable, background requests use it too.
		{nil, "gemini-chosen", ""},
		{ptr(DefaultBackgroundModel), "gemini-chosen", DefaultBackgroundModel},
	} {
		if tc.env != nil {
			t.Setenv("NEOSWITCH_BACKGROUND_MODEL", *tc.env)
		} else {
			unsetEnv(t, "NEOSWITCH_BACKGROUND_MODEL")
		}
		if got := backgroundModel(tc.main); got != tc.want {
			t.Errorf("env %v, main %s: %q, want %q", tc.env, tc.main, got, tc.want)
		}
	}
}

func TestAutoModeCheckFallbackUsesFastModelLowThinkingAndEphemeralSession(t *testing.T) {
	t.Setenv("FAKE_ACP_MODELS", DefaultModel+",gemini-4-carbon,gemini-4-hydrogen")
	unsetEnv(t, "NEOSWITCH_SAFEGUARD_MODEL")
	a := newFakeACP(t, "model")
	a.background = DefaultBackgroundModel

	// Client-side Auto Mode check (even with Agent set and High effort) must use fast background model + low thinking and never linger in c.idle.
	req := originRequest("check safety", translate.Origin{Session: "s", Class: "auxiliary", Kind: "main", Agent: "sub-1", AutoModeCheck: true}, false)
	req.ThinkingLevel = genai.ThinkingLevelHigh
	got := askModel(t, a, req)
	if got.model != "gemini-4-hydrogen" || got.level != "low" {
		t.Fatalf("auto mode check got %+v, want model=gemini-4-hydrogen level=low", got)
	}
	a.mu.Lock()
	mainConn := a.conn
	a.mu.Unlock()
	if mainConn != nil {
		t.Fatal("main stateful connection was started by ephemeral AutoModeCheck")
	}
	a.ephMu.Lock()
	c := a.ephemeralConn
	a.ephMu.Unlock()
	if c == nil {
		t.Fatal("ephemeral connection was not started by AutoModeCheck")
	}
	c.mu.Lock()
	idleCount := len(c.idle)
	c.mu.Unlock()
	if idleCount != 0 {
		t.Fatalf("ephemeralConn.idle has %d sessions after ephemeral auto mode check, want 0", idleCount)
	}

	// NEOSWITCH_SAFEGUARD_MODEL overrides the model used for Auto Mode checks.
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-4-carbon")
	got2 := askModel(t, a, req)
	if got2.model != "gemini-4-carbon" || got2.level != "low" {
		t.Fatalf("with NEOSWITCH_SAFEGUARD_MODEL got %+v, want model=gemini-4-carbon level=low", got2)
	}

	// turnKeyFor and turnOwner isolate AutoModeCheck from regular auxiliary requests sharing the same headers.
	plainAux := originRequest("check safety", translate.Origin{Session: "s", Class: "auxiliary", Kind: "main"}, false)
	checkAux := originRequest("check safety", translate.Origin{Session: "s", Class: "auxiliary", Kind: "main", AutoModeCheck: true}, false)
	if turnOwner(plainAux.Origin) == turnOwner(checkAux.Origin) {
		t.Fatalf("turnOwner collided between plain auxiliary and AutoModeCheck: %q", turnOwner(plainAux.Origin))
	}
	if turnKeyFor(plainAux) == turnKeyFor(checkAux) {
		t.Fatal("turnKeyFor collided between plain auxiliary and AutoModeCheck")
	}
}

func ptr(s string) *string { return &s }

// unsetEnv removes a variable for the rest of the test; t.Setenv restores it afterwards.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	_ = os.Unsetenv(key)
}
