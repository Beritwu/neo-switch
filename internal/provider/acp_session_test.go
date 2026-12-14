package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// historyAnswer is the fake's answer in history mode.
type historyAnswer struct {
	session string
	prompts int
	bytes   int
}

func parseHistoryAnswer(t *testing.T, text string) historyAnswer {
	t.Helper()
	var h historyAnswer
	if _, err := fmt.Sscanf(text, "%s %d %d", &h.session, &h.prompts, &h.bytes); err != nil {
		t.Fatalf("unexpected answer %q", text)
	}
	return h
}

// continueWith is the next request of conv as Claude Code sends it: the answer echoed as a model turn, then a new user message.
func continueWith(req translate.Request, answer, next string) translate.Request {
	contents := append(append([]*genai.Content{}, req.Contents...),
		genai.NewContentFromText(answer, genai.RoleModel),
		genai.NewContentFromText(next, genai.RoleUser))
	return translate.Request{Contents: contents, Config: req.Config}
}

func toolsRequest(text string, tools ...string) translate.Request {
	req := textRequest(text)
	var declarations []*genai.FunctionDeclaration
	for _, name := range tools {
		declarations = append(declarations, &genai.FunctionDeclaration{Name: name, Description: strings.Repeat("d", 200)})
	}
	req.Config = &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText("You are Claude Code.", genai.RoleUser),
		Tools:             []*genai.Tool{{FunctionDeclarations: declarations}},
	}
	return req
}

func TestACPContinuesTheSessionOfItsConversation(t *testing.T) {
	a := newFakeACP(t, "history")
	first := toolsRequest(strings.Repeat("long context ", 2000), "Read", "Bash")
	resp, err := a.Generate(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	answer1 := generatedText(t, resp)
	h1 := parseHistoryAnswer(t, answer1)

	second := continueWith(first, answer1, "and now?")
	resp, err = a.Generate(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	answer2 := generatedText(t, resp)
	h2 := parseHistoryAnswer(t, answer2)
	if h2.session != h1.session || h2.prompts != 2 {
		t.Fatalf("second request did not continue the session: %+v after %+v", h2, h1)
	}
	if h2.bytes >= h1.bytes/4 {
		t.Fatalf("a continued session must read only what is new: %d bytes after %d", h2.bytes, h1.bytes)
	}

	// New tools reach the session as an update rather than a new session.
	third := continueWith(second, answer2, "with another tool")
	third.Config = toolsRequest("", "Read", "Bash", "Grep").Config
	resp, err = a.Generate(context.Background(), third)
	if err != nil {
		t.Fatal(err)
	}
	if h3 := parseHistoryAnswer(t, generatedText(t, resp)); h3.session != h1.session || h3.prompts != 3 {
		t.Fatalf("a tool change must not start a new session: %+v", h3)
	}

	// A conversation whose last answer differs from what the session holds, as after an edit or a rewind, gets a new session.
	diverged := continueWith(first, "something else", "and now?")
	resp, err = a.Generate(context.Background(), diverged)
	if err != nil {
		t.Fatal(err)
	}
	if h := parseHistoryAnswer(t, generatedText(t, resp)); h.session == h1.session || h.prompts != 1 {
		t.Fatalf("a different conversation reused the session: %+v", h)
	}
}

func TestACPSplitsAConversationTooLongForOnePrompt(t *testing.T) {
	a := newFakeACP(t, "history")
	// Multibyte text, so that a split in the middle of a character would show.
	req := toolsRequest(strings.Repeat("长对话 line\n", 30_000), "Read")
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	answer := generatedText(t, resp)
	h := parseHistoryAnswer(t, answer)
	if h.prompts < 3 {
		t.Fatalf("a %d-byte conversation must arrive in several prompts, got %+v", 30_000*len("长对话 line\n"), h)
	}
	// The split session continues like any other.
	resp, err = a.Generate(context.Background(), continueWith(req, answer, "next"))
	if err != nil {
		t.Fatal(err)
	}
	if next := parseHistoryAnswer(t, generatedText(t, resp)); next.session != h.session || next.prompts != h.prompts+1 {
		t.Fatalf("the split session was not continued: %+v after %+v", next, h)
	}
}

func TestACPSplitsALongNewMessageInAContinuedSession(t *testing.T) {
	a := newFakeACP(t, "history")
	first := textRequest("hi")
	resp, err := a.Generate(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	answer := generatedText(t, resp)
	h1 := parseHistoryAnswer(t, answer)
	// Several large tool results in one message, as parallel reads return them.
	resp, err = a.Generate(context.Background(), continueWith(first, answer, strings.Repeat("result line\n", 40_000)))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session != h1.session || h2.prompts < 3 {
		t.Fatalf("a long new message must be split within the session: %+v after %+v", h2, h1)
	}
}

func TestACPDoesNotContinueAnAnswerClaudeCodeDidNotGet(t *testing.T) {
	a := newFakeACP(t, "history")
	req := textRequest("hi")
	var text strings.Builder
	for chunk, err := range a.Stream(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
		if chunk.Candidates[0].FinishReason != "" {
			// Claude Code went away before it took the final chunk.
			break
		}
		for _, part := range chunk.Candidates[0].Content.Parts {
			text.WriteString(part.Text)
		}
	}
	h1 := parseHistoryAnswer(t, text.String())
	resp, err := a.Generate(context.Background(), continueWith(req, text.String(), "next"))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session == h1.session {
		t.Fatalf("a session whose answer was not delivered was continued: %+v", h2)
	}
}

func TestACPStreamedAnswerContinuesItsSession(t *testing.T) {
	a := newFakeACP(t, "history")
	req := textRequest("hi")
	var text strings.Builder
	for _, chunk := range collectStream(t, a, req) {
		for _, part := range chunk.Candidates[0].Content.Parts {
			text.WriteString(part.Text)
		}
	}
	h1 := parseHistoryAnswer(t, text.String())
	resp, err := a.Generate(context.Background(), continueWith(req, text.String(), "next"))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session != h1.session {
		t.Fatalf("a delivered streamed answer did not continue its session: %+v after %+v", h2, h1)
	}
}

// A tool call NeoSwitch returns reaches Claude Code as a tool_use block, and comes back translated from Claude Code's copy. Both must identify the same conversation, or no session would ever be continued after a tool call.
func TestHistoryKeySurvivesTheRoundTripThroughClaudeCode(t *testing.T) {
	parts, exact, err := parseAnswer(`{"text":"Reading it.","tool_use":{"name":"Read","input":{"file_path":"/tmp/a","limit":200,"opts":{"b":1,"a":[1,2]}}}}`)
	if err != nil || !exact {
		t.Fatalf("parse: %v exact=%v", err, exact)
	}
	blocks, err := translate.Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	var toolID string
	for _, block := range blocks {
		if block.Type == "tool_use" {
			toolID = block.ID
		}
	}
	assistant, _ := json.Marshal(blocks)
	user, _ := json.Marshal([]map[string]any{{"type": "tool_result", "tool_use_id": toolID, "content": "file body"}})
	echoed, err := translate.ToGemini(anthropic.MessagesRequest{Messages: []anthropic.Message{
		{Role: "user", Content: json.RawMessage(`"read /tmp/a"`)},
		{Role: "assistant", Content: assistant},
		{Role: "user", Content: user},
	}})
	if err != nil {
		t.Fatal(err)
	}
	original := []*genai.Content{genai.NewContentFromText("read /tmp/a", genai.RoleUser), {Role: genai.RoleModel, Parts: parts}}
	if historyKey(echoed.Contents[:2]) != historyKey(original) {
		t.Fatal("the echoed conversation does not match the one the session holds")
	}
	other, _, _ := parseAnswer(`{"text":"Reading it.","tool_use":{"name":"Read","input":{"file_path":"/tmp/a","limit":200,"opts":{"b":1,"a":[1,2]}}}}`)
	if historyKey([]*genai.Content{original[0], {Role: genai.RoleModel, Parts: other}}) == historyKey(original) {
		t.Fatal("two separate tool calls must not identify the same conversation")
	}
}

func TestHistoryKeySurvivesParallelToolCallsRoundTripThroughClaudeCode(t *testing.T) {
	parts, exact, err := parseAnswer(`{"text":"Reading both.","tool_uses":[{"name":"Read","input":{"file_path":"/tmp/a"}},{"name":"Read","input":{"file_path":"/tmp/b"}}]}`)
	if err != nil || !exact {
		t.Fatalf("parse: %v exact=%v", err, exact)
	}
	blocks, err := translate.Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	var toolIDs []string
	for _, block := range blocks {
		if block.Type == "tool_use" {
			toolIDs = append(toolIDs, block.ID)
		}
	}
	if len(toolIDs) != 2 || toolIDs[0] == toolIDs[1] {
		t.Fatalf("expected 2 distinct tool_use IDs, got %v", toolIDs)
	}
	assistant, _ := json.Marshal(blocks)
	// Return results out of order to verify translate.ToGemini reorders them cleanly.
	user, _ := json.Marshal([]map[string]any{
		{"type": "tool_result", "tool_use_id": toolIDs[1], "content": "body b"},
		{"type": "tool_result", "tool_use_id": toolIDs[0], "content": "body a"},
	})
	echoed, err := translate.ToGemini(anthropic.MessagesRequest{Messages: []anthropic.Message{
		{Role: "user", Content: json.RawMessage(`"read both"`)},
		{Role: "assistant", Content: assistant},
		{Role: "user", Content: user},
	}})
	if err != nil {
		t.Fatal(err)
	}
	original := []*genai.Content{genai.NewContentFromText("read both", genai.RoleUser), {Role: genai.RoleModel, Parts: parts}}
	if historyKey(echoed.Contents[:2]) != historyKey(original) {
		t.Fatal("parallel tool_uses conversation did not match the session key after round-trip")
	}
}

func TestACPPromptsStayWithinWhatAgyReads(t *testing.T) {
	pieces := []acpPiece{
		{text: "System instructions:\n" + strings.Repeat("s", 40_000)},
		{text: "USER:\n" + strings.Repeat("ü line\n", 60_000)},
		{text: "MODEL:\nshort\n\n"},
		{text: "USER:\n" + strings.Repeat("x", 200_000), images: []acp.ContentBlock{acp.ImageBlock("aGk=", "image/png")}},
	}
	prompts := acpPrompts(pieces, acpAnswerInstructions, "")
	if len(prompts) < 3 {
		t.Fatalf("expected several prompts, got %d", len(prompts))
	}
	var body strings.Builder
	images := 0
	for i, prompt := range prompts {
		if len(prompt.text) > acpPromptBudget {
			t.Fatalf("prompt %d is %d bytes", i, len(prompt.text))
		}
		if !utf8.ValidString(prompt.text) {
			t.Fatalf("prompt %d splits a character", i)
		}
		last := i == len(prompts)-1
		if strings.HasPrefix(prompt.text, acpAnswerInstructions) != last {
			t.Fatalf("prompt %d: only the last prompt asks for the answer", i)
		}
		if !last && !strings.Contains(prompt.text, `reply with exactly {"text":"ok"}`) {
			t.Fatalf("prompt %d does not ask to wait", i)
		}
		_, rest, _ := strings.Cut(prompt.text, "\n\n")
		if last {
			rest = strings.TrimPrefix(prompt.text, acpAnswerInstructions)
			_, rest, _ = strings.Cut(rest, "\n\n")
		}
		body.WriteString(rest)
		images += len(prompt.images)
	}
	var want strings.Builder
	for _, piece := range pieces {
		want.WriteString(piece.text)
	}
	if body.String() != want.String() {
		t.Fatal("the prompts do not carry the conversation exactly once, in order")
	}
	if images != 1 || len(prompts[len(prompts)-1].images) != 1 {
		t.Fatal("the image must travel with the end of its message")
	}
	if one := acpPrompts(pieces[2:3], acpAnswerInstructions, ""); len(one) != 1 || one[0].text != acpAnswerInstructions+pieces[2].text {
		t.Fatalf("a short conversation must be one prompt: %#v", one)
	}
	if pinned := acpPrompts(pieces[2:3], "", ""); len(pinned) != 1 || pinned[0].text != pieces[2].text {
		t.Fatalf("pinned system prompt must omit inline instructions: %#v", pinned)
	}
}

func TestParseAnswerWithSeveralObjects(t *testing.T) {
	for _, tc := range []struct {
		name, raw, text, tool string
	}{
		{"same tool call twice", `{"tool_use":{"name":"Read","input":{"file_path":"a","limit":2}}}` + "\n\n" + `{"tool_use":{"name":"Read","input":{"limit":2,"file_path":"a"}}}`, "", "Read"},
		{"a different second call is not run", `{"tool_use":{"name":"Read","input":{}}}{"tool_use":{"name":"Bash","input":{"command":"rm -rf /"}}}`, "", "Read"},
		{"text and tool call in two objects", `{"text":"Reading."}` + "\n" + `{"tool_use":{"name":"Read","input":{}}}`, "Reading.", "Read"},
		{"prose after the object", `{"text":"done"} I hope this helps.`, "done", ""},
		{"same text twice", `{"text":"hi"}{"text":"hi"}`, "hi", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, exact, err := parseAnswer(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if exact {
				t.Fatal("an answer of more than one object is not exact")
			}
			var text, tool string
			calls := 0
			for _, part := range parts {
				text += part.Text
				if part.FunctionCall != nil {
					tool = part.FunctionCall.Name
					calls++
				}
			}
			if text != tc.text || tool != tc.tool || calls > 1 {
				t.Fatalf("got text %q, tool %q (%d calls)", text, tool, calls)
			}
		})
	}
	if _, exact, _ := parseAnswer(`{"text":"hi"}`); !exact {
		t.Fatal("one object is exact")
	}
	if parts, exact, _ := parseAnswer("Just text."); exact || parts[0].Text != "Just text." {
		t.Fatal("plain text passes through and is not exact")
	}
}

func TestACPRefusalsReachClaudeCodeWithTheirReason(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want func(error) (string, bool)
		has  []string
	}{
		{"quota", func(err error) (string, bool) {
			var e *translate.UnavailableError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"used up its Antigravity quota for " + DefaultModel, "Your quota resets in 4h.", "/neoswitch:off"}},
		{"rate-limit", func(err error) (string, bool) {
			var e *translate.RateLimitError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"limiting how many requests", "RESOURCE_EXHAUSTED"}},
		{"too-long", func(err error) (string, bool) {
			var e *translate.UnavailableError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"prompt is too long", "/compact"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			_, err := a.Generate(context.Background(), textRequest("hi"))
			message, ok := tc.want(err)
			if !ok {
				t.Fatalf("unexpected error %T %v", err, err)
			}
			for _, want := range tc.has {
				if !strings.Contains(message, want) {
					t.Fatalf("message %q lacks %q", message, want)
				}
			}
			if strings.ContainsAny(message, "{}") || strings.Contains(message, "-32") {
				t.Fatalf("message %q leaks protocol details", message)
			}
		})
	}
}

func from(req translate.Request, class, kind string) translate.Request {
	req.Origin = translate.Origin{Session: "cc1", Class: class, Kind: kind}
	return req
}

func historyOf(t *testing.T, a *AntigravityACP, req translate.Request) (historyAnswer, string) {
	t.Helper()
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text := generatedText(t, resp)
	return parseHistoryAnswer(t, text), text
}

// Claude Code's background requests at the end of a turn carry the main thread's history. They must not take the main thread's session, or the next message would read the whole conversation again.
func TestACPBackgroundRequestsLeaveTheMainSessionAlone(t *testing.T) {
	a := newFakeACP(t, "history")
	r1 := from(toolsRequest(strings.Repeat("context ", 3000), "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)

	suggestion := from(continueWith(r1, a1, "[suggest the next prompt]"), "auxiliary", "followup-generation")
	hs1, as1 := historyOf(t, a, suggestion)
	if hs1.session == h1.session {
		t.Fatal("a background request took the main thread's session")
	}

	r2 := from(continueWith(r1, a1, "next message"), "main", "main")
	h2, a2 := historyOf(t, a, r2)
	if h2.session != h1.session || h2.prompts != 2 {
		t.Fatalf("the main thread lost its session: %+v after %+v", h2, h1)
	}

	// A turn later, the background session reads only what the main thread did since.
	_ = as1
	suggestion2 := from(continueWith(r2, a2, "[suggest the next prompt]"), "auxiliary", "followup-generation")
	hs2, _ := historyOf(t, a, suggestion2)
	if hs2.session != hs1.session || hs2.prompts != 2 {
		t.Fatalf("the background session was not continued from the main history: %+v after %+v", hs2, hs1)
	}
	if hs2.bytes >= hs1.bytes/4 {
		t.Fatalf("the background session read %d bytes after %d; it holds most of the history", hs2.bytes, hs1.bytes)
	}

	// Another kind of background request keeps a session of its own.
	memory := from(continueWith(r2, a2, "[extract memories]"), "auxiliary", "summary-extraction")
	if hm, _ := historyOf(t, a, memory); hm.session == hs1.session || hm.session == h1.session {
		t.Fatalf("a different kind of background request took another sender's session: %+v", hm)
	}
}

func TestACPCompactionReadsTheMainSessionAndEndsIt(t *testing.T) {
	a := newFakeACP(t, "history")
	r1 := from(toolsRequest(strings.Repeat("context ", 3000), "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)
	compaction := from(continueWith(r1, a1, "Summarize the conversation."), "compaction", "")
	if hc, _ := historyOf(t, a, compaction); hc.session != h1.session || hc.prompts != 2 {
		t.Fatalf("compaction did not continue the main session: %+v after %+v", hc, h1)
	}
	a.conn.mu.Lock()
	defer a.conn.mu.Unlock()
	for _, idle := range a.conn.idle {
		if string(idle.id) == h1.session {
			t.Fatal("the session a compaction used must be closed")
		}
	}
}

func TestACPSubagentKeepsItsOwnSession(t *testing.T) {
	a := newFakeACP(t, "history")
	task := textRequest("explore the repo")
	task.Origin = translate.Origin{Session: "cc1", Class: "subagent", Agent: "agent-7"}
	h1, a1 := historyOf(t, a, task)
	// Another agent with the same history, as parallel agents given the same task have, starts its own session.
	other := continueWith(task, a1, "tool result")
	other.Origin = translate.Origin{Session: "cc1", Class: "subagent", Agent: "agent-8"}
	if h3, _ := historyOf(t, a, other); h3.session == h1.session {
		t.Fatal("one agent took another agent's session")
	}
	next := continueWith(task, a1, "tool result")
	next.Origin = task.Origin
	if h2, _ := historyOf(t, a, next); h2.session != h1.session {
		t.Fatalf("the subagent did not continue its session: %+v after %+v", h2, h1)
	}
}

func TestEvictionClosesMainThreadSessionsLast(t *testing.T) {
	now := time.Now()
	idle := []*acpSession{
		{id: "main-old", main: true, idleSince: now.Add(-time.Hour)},
		{id: "bg-new", idleSince: now},
		{id: "bg-old", idleSince: now.Add(-time.Minute)},
	}
	if got := idle[evictionChoice(idle)].id; got != "bg-old" {
		t.Fatalf("evicted %s", got)
	}
	if got := idle[evictionChoice(idle[:1])].id; got != "main-old" {
		t.Fatalf("evicted %s", got)
	}
}

func TestACPSessionTTLAndTouchMain(t *testing.T) {
	now := time.Now()
	expiredMainAt := now.Add(-acpMainIdleTimeout - time.Minute)
	reqKey := historyKey([]*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)})
	c := &acpConn{
		idle: []*acpSession{
			// Subagent with branch still expires at acpIdleTimeout (30m), NOT 2h.
			{id: "sub-35m", owner: "cc1\x00agent\x00a1", ccSession: "cc1", branch: reqKey, model: "m1", idleSince: now.Add(-35 * time.Minute)},
			// Main and auxiliary survive 45m (< 2h).
			{id: "main-45m", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", idleSince: now.Add(-45 * time.Minute)},
			{id: "aux-45m", owner: "cc1\x00auxiliary\x00summary-extraction", ccSession: "cc1", auxiliary: true, branch: reqKey, model: "m1", idleSince: now.Add(-45 * time.Minute)},
			// Already expired main (> 2h) must never be resurrected by touchMain, and stays visible to claimWithRoles for reuse_miss=expired.
			{id: "main-expired", owner: "cc2\x00main", ccSession: "cc2", main: true, key: reqKey, model: "m1", idleSince: expiredMainAt},
		},
	}
	c.touchMain("cc1")
	c.touchMain("cc2")
	c.touchMain("") // empty ccSession must be a no-op

	got := map[acp.SessionId]*acpSession{}
	for _, s := range c.idle {
		got[s.id] = s
	}
	if got["aux-45m"] == nil {
		t.Fatal("auxiliary session idle 45m should survive under acpMainIdleTimeout")
	}
	if got["main-45m"] == nil || time.Since(got["main-45m"].idleSince) > 5*time.Second {
		t.Fatalf("main-45m should have been refreshed by touchMain, got %+v", got["main-45m"])
	}
	if got["main-expired"] == nil || !got["main-expired"].idleSince.Equal(expiredMainAt) {
		t.Fatalf("already-expired main session must not be resurrected by touchMain, got %+v", got["main-expired"])
	}
	// Subsequent claim for cc2's main session must prune expired sessions and classify reuse_miss as "expired" with expiredCount=2.
	keys := []string{"empty", reqKey, "next"}
	s, _, _, miss, detail := c.claimWithDetail(keys, roleMain, "cc2\x00main", "m1")
	if s != nil || miss != "expired" || detail.expiredCount != 2 {
		t.Fatalf("claim after touchMain = (%v, %q, expired=%d), want (nil, expired, 2)", s, miss, detail.expiredCount)
	}
	for _, rem := range c.idle {
		if rem.id == "sub-35m" || rem.id == "main-expired" {
			t.Fatalf("expired session %s should have been pruned by claim", rem.id)
		}
	}
}

func TestACPStaleSessionDetectionAndTransparentRetry(t *testing.T) {
	// Unit check on stale RPC error classification.
	if !isStaleSessionRPCError(&acp.RequestError{Code: -32602, Message: "session not found"}, "m1") {
		t.Fatal("expected session not found to classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: acpAuthRequired, Message: "session expired"}, "m1") {
		t.Fatal("auth required must not classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: -32603, Message: "RESOURCE_EXHAUSTED: session rate limit"}, "m1") {
		t.Fatal("rate limit refusal must not classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: -32603, Message: "Internal error"}, "m1") {
		t.Fatal("generic internal error must not classify as stale")
	}

	// End-to-end: Turn 2 reuses Turn 1's session, fakeACP returns "session not found", and NeoSwitch transparently retries in a fresh session.
	a := newFakeACP(t, "stale-on-reuse")
	r1 := from(toolsRequest("hello", "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)
	r2 := from(continueWith(r1, a1, "second turn"), "main", "main")
	h2, _ := historyOf(t, a, r2)
	if h2.session == h1.session || h2.prompts != 1 {
		t.Fatalf("expected transparent fresh session after stale rejection, got %+v after %+v", h2, h1)
	}
}

func TestACPSessionForkAuxiliaryCrossModelAndFallback(t *testing.T) {
	parseForkText := func(t *testing.T, resp *genai.GenerateContentResponse) (sid string, prompts, promptLen int, attrs map[string]string) {
		t.Helper()
		fields := strings.Fields(generatedText(t, resp))
		if len(fields) < 7 {
			t.Fatalf("unexpected fork-history answer: %q", generatedText(t, resp))
		}
		sid = fields[0]
		_, _ = fmt.Sscanf(fields[1], "%d", &prompts)
		_, _ = fmt.Sscanf(fields[2], "%d", &promptLen)
		attrs = map[string]string{}
		for _, f := range fields[3:] {
			if k, v, ok := strings.Cut(f, "="); ok {
				attrs[k] = v
			}
		}
		return sid, prompts, promptLen, attrs
	}

	t.Run("forks idle main session for same-model and cross-model auxiliary requests without polluting main", func(t *testing.T) {
		a := newFakeACP(t, "fork-history")
		a.background = "gemini-a-flash"
		a.backgroundExplicit = true
		bigBody := strings.Repeat("history-payload ", 300)
		r1 := from(toolsRequest(bigBody, "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1, p1, len1, attrs1 := parseForkText(t, resp1)
		if p1 != 1 || attrs1["parent"] != "none" || attrs1["sys"] != "true" {
			t.Fatalf("main turn 1: sid=%s p=%d attrs=%v", s1, p1, attrs1)
		}

		// Same-model auxiliary summary-extraction with tools: forks s1 without replaying bigBody.
		rAux := from(continueWith(r1, generatedText(t, resp1), "extract memory"), "auxiliary", "summary-extraction")
		respAux, err := a.Generate(context.Background(), rAux)
		if err != nil {
			t.Fatal(err)
		}
		sAux, pAux, lenAux, attrsAux := parseForkText(t, respAux)
		if sAux == s1 || pAux != 1 || attrsAux["parent"] != s1 || attrsAux["model"] != a.model || attrsAux["sys"] != "true" || attrsAux["tools_removed"] != "false" {
			t.Fatalf("aux summary fork: sid=%s p=%d attrs=%v, want fork of %s on %s", sAux, pAux, attrsAux, s1, a.model)
		}
		if lenAux >= len1/2 {
			t.Fatalf("aux summary fork sent %d bytes (turn 1 was %d), expected incremental prompt without replay", lenAux, len1)
		}

		// Cross-model background followup-generation (no tools): forks s1, switches to background model, notes tools removed.
		rFollow := from(continueWith(r1, generatedText(t, resp1), "suggest next prompt"), "auxiliary", "followup-generation")
		rFollow.Config = nil
		respFollow, err := a.Generate(context.Background(), rFollow)
		if err != nil {
			t.Fatal(err)
		}
		sFollow, pFollow, lenFollow, attrsFollow := parseForkText(t, respFollow)
		if sFollow == s1 || pFollow != 1 || attrsFollow["parent"] != s1 || attrsFollow["model"] != "gemini-a-flash" || attrsFollow["sys"] != "true" || attrsFollow["tools_removed"] != "true" {
			t.Fatalf("followup fork: sid=%s p=%d attrs=%v, want fork of %s on gemini-a-flash with tools_removed=true", sFollow, pFollow, attrsFollow, s1)
		}
		if lenFollow >= len1/2 {
			t.Fatalf("followup fork sent %d bytes (turn 1 was %d), expected incremental prompt", lenFollow, len1)
		}

		// Main turn 2 still reuses original s1 cleanly.
		r2 := from(continueWith(r1, generatedText(t, resp1), "main turn 2"), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		s2, p2, _, attrs2 := parseForkText(t, resp2)
		if s2 != s1 || p2 != 2 || attrs2["parent"] != "none" {
			t.Fatalf("main turn 2: sid=%s p=%d attrs=%v, want original %s at prompt 2", s2, p2, attrs2, s1)
		}

		// Second summary-extraction reuses its own forked session sAux via s.branch instead of creating a new fork.
		rAux2 := from(continueWith(r2, generatedText(t, resp2), "extract memory 2"), "auxiliary", "summary-extraction")
		respAux2, err := a.Generate(context.Background(), rAux2)
		if err != nil {
			t.Fatal(err)
		}
		sAux2, pAux2, _, _ := parseForkText(t, respAux2)
		if sAux2 != sAux || pAux2 != 2 {
			t.Fatalf("aux summary turn 2: sid=%s p=%d, want reused %s at prompt 2", sAux2, pAux2, sAux)
		}

		// When main advances by more than one prompt budget, a stale branch forks main instead of replaying multiple prompts.
		chunk := strings.Repeat("m", acpPromptBudget/2+20_000)
		r3 := from(continueWith(r2, generatedText(t, resp2), chunk), "main", "main")
		resp3, err := a.Generate(context.Background(), r3)
		if err != nil {
			t.Fatal(err)
		}
		r4 := from(continueWith(r3, generatedText(t, resp3), chunk), "main", "main")
		resp4, err := a.Generate(context.Background(), r4)
		if err != nil {
			t.Fatal(err)
		}
		s4, _, _, _ := parseForkText(t, resp4)
		if s4 != s1 {
			t.Fatalf("main turn 4: sid=%s, want %s", s4, s1)
		}
		rAux3 := from(continueWith(r4, generatedText(t, resp4), "extract memory 3"), "auxiliary", "summary-extraction")
		respAux3, err := a.Generate(context.Background(), rAux3)
		if err != nil {
			t.Fatal(err)
		}
		sAux3, pAux3, lenAux3, attrsAux3 := parseForkText(t, respAux3)
		if sAux3 == sAux || sAux3 == s1 || pAux3 != 1 || attrsAux3["parent"] != s1 || attrsAux3["model"] != a.model {
			t.Fatalf("stale branch fork: sid=%s p=%d attrs=%v, want fresh fork of %s at prompt 1", sAux3, pAux3, attrsAux3, s1)
		}
		if lenAux3 >= acpPromptBudget/4 {
			t.Fatalf("stale branch fork sent %d bytes, expected small incremental prompt", lenAux3)
		}

		// If forking main would not reduce prompt count (e.g. main lacks a large auxiliary system prompt that sAux3 already holds), keep the existing branch session.
		auxSys := strings.Repeat("s", acpPromptBudget+20_000)
		rAuxSys := from(continueWith(r4, generatedText(t, resp4), "load aux system"), "auxiliary", "summary-extraction")
		rAuxSys.Config = &genai.GenerateContentConfig{
			SystemInstruction: genai.NewContentFromText(auxSys, genai.RoleUser),
			Tools:             r4.Config.Tools,
		}
		respAuxSys, err := a.Generate(context.Background(), rAuxSys)
		if err != nil {
			t.Fatal(err)
		}
		sAuxSys, _, _, _ := parseForkText(t, respAuxSys)
		r5 := from(continueWith(r4, generatedText(t, resp4), chunk), "main", "main")
		resp5, err := a.Generate(context.Background(), r5)
		if err != nil {
			t.Fatal(err)
		}
		r6 := from(continueWith(r5, generatedText(t, resp5), chunk), "main", "main")
		resp6, err := a.Generate(context.Background(), r6)
		if err != nil {
			t.Fatal(err)
		}
		rAux4 := from(continueWith(r6, generatedText(t, resp6), "extract memory 4"), "auxiliary", "summary-extraction")
		rAux4.Config = rAuxSys.Config
		respAux4, err := a.Generate(context.Background(), rAux4)
		if err != nil {
			t.Fatal(err)
		}
		sAux4, pAux4, _, _ := parseForkText(t, respAux4)
		if sAux4 != sAuxSys || pAux4 <= 1 {
			t.Fatalf("no-gain stale fork check: sid=%s p=%d, want reused %s with >1 prompts", sAux4, pAux4, sAuxSys)
		}
	})

	t.Run("falls back cleanly to fresh session when session/fork fails", func(t *testing.T) {
		a := newFakeACP(t, "fork-fail")
		r1 := from(toolsRequest("hello world", "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1, _, _, _ := parseForkText(t, resp1)

		rAux := from(continueWith(r1, generatedText(t, resp1), "extract memory"), "auxiliary", "summary-extraction")
		respAux, err := a.Generate(context.Background(), rAux)
		if err != nil {
			t.Fatal(err)
		}
		sAux, pAux, _, attrsAux := parseForkText(t, respAux)
		if sAux == s1 || pAux != 1 || attrsAux["parent"] != "none" {
			t.Fatalf("fork fallback: sid=%s p=%d attrs=%v, want fresh non-forked session", sAux, pAux, attrsAux)
		}

		// When main later advances > 1 prompt and fork fails again, the stale branch session is continued cleanly.
		chunk := strings.Repeat("m", acpPromptBudget/2+20_000)
		r2 := from(continueWith(r1, generatedText(t, resp1), chunk), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		r3 := from(continueWith(r2, generatedText(t, resp2), chunk), "main", "main")
		resp3, err := a.Generate(context.Background(), r3)
		if err != nil {
			t.Fatal(err)
		}
		rAux2 := from(continueWith(r3, generatedText(t, resp3), "extract memory 2"), "auxiliary", "summary-extraction")
		respAux2, err := a.Generate(context.Background(), rAux2)
		if err != nil {
			t.Fatal(err)
		}
		sAux2, pAux2, _, _ := parseForkText(t, respAux2)
		if sAux2 != sAux || pAux2 <= 1 {
			t.Fatalf("stale branch fork-fail fallback: sid=%s p=%d, want continued %s", sAux2, pAux2, sAux)
		}
	})

	t.Run("claim waits while idle source session is being forked", func(t *testing.T) {
		c := &acpConn{sessionFork: true}
		c.cond = sync.NewCond(&c.mu)
		contents := []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u1"}}},
			{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "a1"}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u2"}}},
		}
		keys := historyKeys(contents)
		s := &acpSession{id: "main-1", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", key: keys[2], idleSince: time.Now()}
		c.idle = []*acpSession{s}

		// minFrom == 2 must skip and not pin s (which is at keys[2]).
		if src, fromIdx, rel := c.acquireForkSource(keys, "cc1", "m1", 2); src != nil || fromIdx != 0 || rel != nil || s.forking != 0 {
			t.Fatalf("acquireForkSource(minFrom=2): src=%v from=%d relNonNil=%t forking=%d", src, fromIdx, rel != nil, s.forking)
		}

		src, fromIdx, release := c.acquireForkSource(keys, "cc1", "m1", 1)
		if src != s || fromIdx != 2 {
			t.Fatalf("acquireForkSource: src=%v from=%d", src, fromIdx)
		}
		claimed := make(chan *acpSession, 1)
		go func() {
			got, _, _, _ := c.claim(keys, roleMain, "cc1\x00main", "m1")
			claimed <- got
		}()
		select {
		case got := <-claimed:
			t.Fatalf("claim returned %v while fork was still in progress", got)
		case <-time.After(30 * time.Millisecond):
		}
		release()
		select {
		case got := <-claimed:
			if got != s {
				t.Fatalf("claim returned %v, want %v", got, s)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("claim did not unblock after fork release")
		}
	})
}

func TestACPCompactionPrefixReuseAndOrphanReaping(t *testing.T) {
	// 1. Subagent compaction owner must stay scoped to the agent, not main.
	if role, owner := originRole(translate.Origin{Session: "cc1", Class: "compaction", Agent: "sub-7"}); role != roleCompaction || owner != "cc1\x00agent\x00sub-7" {
		t.Fatalf("subagent compaction originRole = (%v, %q), want (roleCompaction, cc1\x00agent\x00sub-7)", role, owner)
	}
	if role, owner := originRole(translate.Origin{Session: "cc1", Class: "compaction"}); role != roleCompaction || owner != "cc1\x00main" {
		t.Fatalf("main compaction originRole = (%v, %q), want (roleCompaction, cc1\x00main)", role, owner)
	}

	// 2. compactionSkip boundary checks (exact, 1..maxCompactionSkip, >maxCompactionSkip, and skip > remaining).
	t.Run("compactionSkip boundaries", func(t *testing.T) {
		var msgs []*genai.Content
		for i := 0; i < 20; i++ {
			role := genai.Role(genai.RoleUser)
			if i%2 == 1 {
				role = genai.RoleModel
			}
			msgs = append(msgs, genai.NewContentFromText(fmt.Sprintf("m%d", i), role))
		}
		fullKeys := historyKeys(msgs)
		s := &acpSession{}
		recordHistoryKeys(s, fullKeys)
		if skip, ok := compactionSkip(s, fullKeys[20]); !ok || skip != 0 {
			t.Fatalf("exact: got (%d, %t), want (0, true)", skip, ok)
		}
		if skip, ok := compactionSkip(s, fullKeys[19]); !ok || skip != 1 {
			t.Fatalf("skip=1: got (%d, %t), want (1, true)", skip, ok)
		}
		if skip, ok := compactionSkip(s, fullKeys[20-maxCompactionSkip]); !ok || skip != maxCompactionSkip {
			t.Fatalf("skip=max: got (%d, %t), want (%d, true)", skip, ok, maxCompactionSkip)
		}
		if _, ok := compactionSkip(s, fullKeys[20-maxCompactionSkip-1]); ok {
			t.Fatal("skip > maxCompactionSkip must not match")
		}
		if _, ok := compactionSkip(s, fullKeys[0]); ok {
			t.Fatal("empty prefix key must never match")
		}
		// Short session (4 messages): skip=2 keeps m=2 (2<=2 ok), skip=3 keeps m=1 (3>1 rejected).
		shortKeys := historyKeys(msgs[:4])
		short := &acpSession{}
		recordHistoryKeys(short, shortKeys)
		if skip, ok := compactionSkip(short, shortKeys[2]); !ok || skip != 2 {
			t.Fatalf("short skip=2: got (%d, %t), want (2, true)", skip, ok)
		}
		if _, ok := compactionSkip(short, shortKeys[1]); ok {
			t.Fatal("short skip=3 > remaining(1) must not match")
		}
	})

	// 3. End-to-end claim path (no session/fork): skip=1 (preserved last reply) and skip=2 (merged user+compact) reuse main session; roleMain rewind does NOT.
	t.Run("claim path reuses main session on preserved-tail compaction (skip=1 and skip=2) without enabling roleMain rewind", func(t *testing.T) {
		a := newFakeACP(t, "system-prompt-append")
		type seen struct {
			Session string `json:"session"`
			Prompts int    `json:"prompts"`
			Prompt  string `json:"prompt"`
		}
		decode := func(t *testing.T, resp *genai.GenerateContentResponse) seen {
			t.Helper()
			var s seen
			if err := json.Unmarshal([]byte(generatedText(t, resp)), &s); err != nil {
				t.Fatalf("unmarshal %q: %v", generatedText(t, resp), err)
			}
			return s
		}

		// Build a 2-turn (4-message) conversation.
		r1 := from(toolsRequest(strings.Repeat("history-body ", 400), "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1 := decode(t, resp1)
		r2 := from(continueWith(r1, generatedText(t, resp1), "turn 2 input"), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		s2 := decode(t, resp2)
		if s2.Session != s1.Session || s2.Prompts != 2 {
			t.Fatalf("turn 2: %+v, want session %s prompt 2", s2, s1.Session)
		}

		// Negative: roleMain rewind (dropping last reply) must NOT prefix-reuse s1.
		rewindMain := r2
		rewindMain.Contents = append(slices.Clone(r2.Contents), genai.NewContentFromText("edited prompt", genai.RoleUser))
		// Wait: keep main session untouched by testing on a second ccSession first, then test compaction on cc1.
		// Check directly via claim that roleMain rejects skip=1 while roleCompaction accepts it.
		keysSkip1 := historyKeys(append(slices.Clone(r2.Contents), genai.NewContentFromText("Summarize up to turn 2.", genai.RoleUser)))
		if got, _, _, miss := a.conn.claim(keysSkip1, roleMain, "cc1\x00main", a.model); got != nil || miss != "key_mismatch" {
			t.Fatalf("roleMain skip=1 must not match: got=%v miss=%q", got, miss)
		}

		// Compaction with skip=1 (drops last assistant reply, matching Claude Code's preservedSegment): reuses s1 in 1 prompt!
		compact1 := from(translate.Request{
			Config:   r2.Config,
			Contents: append(slices.Clone(r2.Contents), genai.NewContentFromText("Summarize the earlier conversation.", genai.RoleUser)),
		}, "compaction", "main")
		respC1, err := a.Generate(context.Background(), compact1)
		if err != nil {
			t.Fatal(err)
		}
		sc1 := decode(t, respC1)
		if sc1.Session != s1.Session || sc1.Prompts != 3 {
			t.Fatalf("skip=1 compaction did not reuse main session: %+v after %+v", sc1, s2)
		}
		if !strings.Contains(sc1.Prompt, acpCompactionSkipOne) || strings.Contains(sc1.Prompt, "history-body") {
			t.Fatalf("skip=1 compaction prompt expected acpCompactionSkipOne without history replay, got prefix %q", sc1.Prompt[:min(len(sc1.Prompt), 240)])
		}

		// Build another 2-turn conversation and test skip=2 (last user message merged with compaction instruction).
		r3 := from(toolsRequest(strings.Repeat("second-body ", 400), "Read"), "main", "main")
		resp3, err := a.Generate(context.Background(), r3)
		if err != nil {
			t.Fatal(err)
		}
		s3 := decode(t, resp3)
		r4 := from(continueWith(r3, generatedText(t, resp3), "turn 2 tool result"), "main", "main")
		resp4, err := a.Generate(context.Background(), r4)
		if err != nil {
			t.Fatal(err)
		}
		s4 := decode(t, resp4)
		if s4.Session != s3.Session {
			t.Fatalf("turn 2: %+v, want %s", s4, s3.Session)
		}
		// Merged user message replaces r4's last user + model reply -> held = 2, skip = 2.
		compact2 := from(translate.Request{
			Config: r4.Config,
			Contents: append(slices.Clone(r4.Contents[:2]),
				genai.NewContentFromText("turn 2 tool result\nSummarize now.", genai.RoleUser)),
		}, "compaction", "main")
		respC2, err := a.Generate(context.Background(), compact2)
		if err != nil {
			t.Fatal(err)
		}
		sc2 := decode(t, respC2)
		if sc2.Session != s3.Session || sc2.Prompts != 3 {
			t.Fatalf("skip=2 compaction did not reuse main session: %+v after %+v", sc2, s4)
		}
		if !strings.Contains(sc2.Prompt, "Disregard the last 2 messages") || strings.Contains(sc2.Prompt, "second-body") {
			t.Fatalf("skip=2 compaction prompt expected skip-2 preamble without history replay, got prefix %q", sc2.Prompt[:min(len(sc2.Prompt), 240)])
		}
	})

	// 4. Fork-first path (sessionFork=true): compaction forks main without destroying it until delivered, then reaps main + aux on delivery.
	t.Run("fork-first preserves main on cancel and reaps main+aux on delivery", func(t *testing.T) {
		a := newFakeACP(t, "fork-history")
		a.background = "gemini-a-flash"
		a.backgroundExplicit = true
		r1 := from(toolsRequest(strings.Repeat("fork-compact ", 300), "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1 := strings.Fields(generatedText(t, resp1))[0]
		r2 := from(continueWith(r1, generatedText(t, resp1), "turn 2"), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		// Also create an idle auxiliary session and an unrelated subagent session for cc1.
		rAux := from(continueWith(r2, generatedText(t, resp2), "extract memory"), "auxiliary", "summary-extraction")
		if _, err := a.Generate(context.Background(), rAux); err != nil {
			t.Fatal(err)
		}
		rSub := textRequest("subagent work")
		rSub.Origin = translate.Origin{Session: "cc1", Class: "subagent", Agent: "agent-9"}
		respSub, err := a.Generate(context.Background(), rSub)
		if err != nil {
			t.Fatal(err)
		}
		sSub := strings.Fields(generatedText(t, respSub))[0]

		// Compaction with skip=1 forks s1 and delivers -> reaps s1 and aux, keeps subagent sSub.
		compact := from(translate.Request{
			Config:   r2.Config,
			Contents: append(slices.Clone(r2.Contents), genai.NewContentFromText("Summarize.", genai.RoleUser)),
		}, "compaction", "main")
		respC, err := a.Generate(context.Background(), compact)
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(generatedText(t, respC))
		if fields[0] == s1 || fields[1] != "1" || !strings.Contains(generatedText(t, respC), "parent="+s1) {
			t.Fatalf("expected compaction to fork %s in 1 prompt, got %q", s1, generatedText(t, respC))
		}
		a.conn.mu.Lock()
		var hasMain, hasAux, hasSub bool
		for _, idle := range a.conn.idle {
			if string(idle.id) == s1 {
				hasMain = true
			}
			if idle.auxiliary && idle.ccSession == "cc1" {
				hasAux = true
			}
			if string(idle.id) == sSub {
				hasSub = true
			}
		}
		a.conn.mu.Unlock()
		if hasMain || hasAux || !hasSub {
			t.Fatalf("after compaction delivery: hasMain=%t hasAux=%t hasSub=%t; want false, false, true", hasMain, hasAux, hasSub)
		}
	})

	// 5. Fork failure behavior: stale fork error drops dead source and starts fresh; non-stale fork error falls back to claiming main session directly.
	t.Run("stale fork error drops dead source and starts fresh", func(t *testing.T) {
		a := newFakeACP(t, "fork-fail")
		r1 := from(toolsRequest("hello world", "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1 := strings.Fields(generatedText(t, resp1))[0]
		r2 := from(continueWith(r1, generatedText(t, resp1), "turn 2"), "main", "main")
		if _, err := a.Generate(context.Background(), r2); err != nil {
			t.Fatal(err)
		}
		compact := from(translate.Request{
			Config:   r2.Config,
			Contents: append(slices.Clone(r2.Contents), genai.NewContentFromText("Summarize.", genai.RoleUser)),
		}, "compaction", "main")
		respC, err := a.Generate(context.Background(), compact)
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(generatedText(t, respC))
		if fields[0] == s1 || fields[1] != "1" {
			t.Fatalf("stale fork-fail compaction should start fresh instead of prompting stale %s: %q", s1, generatedText(t, respC))
		}
	})
	t.Run("non-stale fork error falls back to claiming idle main session for compaction", func(t *testing.T) {
		a := newFakeACP(t, "fork-error")
		r1 := from(toolsRequest("hello world", "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1 := strings.Fields(generatedText(t, resp1))[0]
		r2 := from(continueWith(r1, generatedText(t, resp1), "turn 2"), "main", "main")
		if _, err := a.Generate(context.Background(), r2); err != nil {
			t.Fatal(err)
		}
		compact := from(translate.Request{
			Config:   r2.Config,
			Contents: append(slices.Clone(r2.Contents), genai.NewContentFromText("Summarize.", genai.RoleUser)),
		}, "compaction", "main")
		respC, err := a.Generate(context.Background(), compact)
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(generatedText(t, respC))
		if fields[0] != s1 || fields[1] != "3" {
			t.Fatalf("non-stale fork-error compaction did not fall back to claiming %s: %q", s1, generatedText(t, respC))
		}
	})

	// 6. Forced miss (mutated history) still reaps pre-compaction main on delivery, does NOT reap on subagent compaction or undelivered compaction, and respects forking/started guards.
	t.Run("orphan reaping guards and subagent isolation", func(t *testing.T) {
		now := time.Now()
		c := &acpConn{}
		sMainOld := &acpSession{id: "main-old", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", idleSince: now.Add(-time.Minute)}
		sMainNew := &acpSession{id: "main-new", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", idleSince: now.Add(time.Second)}
		sMainPinned := &acpSession{id: "main-pinned", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", forking: 1, idleSince: now.Add(-time.Minute)}
		sAuxOld := &acpSession{id: "aux-old", owner: "cc1\x00auxiliary\x00summary-extraction", ccSession: "cc1", auxiliary: true, model: "m1", idleSince: now.Add(-time.Minute)}
		sSubOld := &acpSession{id: "sub-old", owner: "cc1\x00agent\x00a1", ccSession: "cc1", model: "m1", idleSince: now.Add(-time.Minute)}
		sOtherCC := &acpSession{id: "cc2-main", owner: "cc2\x00main", ccSession: "cc2", main: true, model: "m1", idleSince: now.Add(-time.Minute)}
		c.idle = []*acpSession{sMainOld, sMainNew, sMainPinned, sAuxOld, sSubOld, sOtherCC}

		// Subagent compaction must reap ONLY sub-old, never touching main-old or aux-old.
		c.reapCompacted("cc1\x00agent\x00a1", "cc1", false, now)
		if slices.Contains(c.idle, sSubOld) {
			t.Fatal("subagent compaction must reap its own pre-compaction session")
		}
		if !slices.Contains(c.idle, sMainOld) || !slices.Contains(c.idle, sAuxOld) {
			t.Fatal("subagent compaction must not reap parent main or auxiliary sessions")
		}

		// Undelivered main compaction must NOT reap anything.
		c.active = 1
		xFail := &acpExchange{c: c, session: &acpSession{id: "fresh-c"}, role: roleCompaction, owner: "cc1\x00main", ccSession: "cc1", started: now, result: acp.PromptResponse{StopReason: acp.StopReasonEndTurn}}
		xFail.end([]*genai.Part{{Text: "summary"}}, false)
		if !slices.Contains(c.idle, sMainOld) || !slices.Contains(c.idle, sAuxOld) {
			t.Fatal("undelivered compaction must not reap idle sessions")
		}

		// Delivered main compaction reaps main-old and aux-old, but preserves main-new (after started), main-pinned (forking>0), and cc2-main.
		c.active = 1
		xOK := &acpExchange{c: c, session: &acpSession{id: "fresh-c2"}, role: roleCompaction, owner: "cc1\x00main", ccSession: "cc1", started: now, result: acp.PromptResponse{StopReason: acp.StopReasonEndTurn}}
		xOK.end([]*genai.Part{{Text: "summary"}}, true)
		if slices.Contains(c.idle, sMainOld) || slices.Contains(c.idle, sAuxOld) {
			t.Fatal("delivered main compaction must reap pre-compaction main and auxiliary sessions")
		}
		if !slices.Contains(c.idle, sMainNew) || !slices.Contains(c.idle, sMainPinned) || !slices.Contains(c.idle, sOtherCC) {
			t.Fatalf("unexpectedly reaped protected sessions; remaining=%d", len(c.idle))
		}
	})

	// 7. claim() waits for forking>0 and reports expired specifically on the compaction prefix-skip path.
	t.Run("claim forking wait and expired miss on compaction skip path", func(t *testing.T) {
		c := &acpConn{sessionFork: true}
		c.cond = sync.NewCond(&c.mu)
		contents := []*genai.Content{
			genai.NewContentFromText("u1", genai.RoleUser),
			genai.NewContentFromText("a1", genai.RoleModel),
			genai.NewContentFromText("u2", genai.RoleUser),
			genai.NewContentFromText("a2", genai.RoleModel),
		}
		fullKeys := historyKeys(contents)
		s := &acpSession{id: "m1", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", forking: 1, idleSince: time.Now()}
		recordHistoryKeys(s, fullKeys)
		c.idle = []*acpSession{s}

		compactKeys := historyKeys(append(slices.Clone(contents[:3]), genai.NewContentFromText("summarize", genai.RoleUser)))
		done := make(chan int, 1)
		go func() {
			got, _, skip, _ := c.claim(compactKeys, roleCompaction, "cc1\x00main", "m1")
			if got != s {
				done <- -1
				return
			}
			done <- skip
		}()
		select {
		case <-done:
			t.Fatal("compaction prefix claim returned while forking > 0")
		case <-time.After(30 * time.Millisecond):
		}
		c.mu.Lock()
		s.forking = 0
		c.cond.Broadcast()
		c.mu.Unlock()
		select {
		case skip := <-done:
			if skip != 1 {
				t.Fatalf("compaction prefix claim skip = %d, want 1", skip)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("compaction prefix claim did not unblock")
		}

		// Expired compaction prefix session reports miss == "expired".
		sExp := &acpSession{id: "m-exp", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", idleSince: time.Now().Add(-acpMainIdleTimeout - time.Minute)}
		recordHistoryKeys(sExp, fullKeys)
		c.idle = []*acpSession{sExp}
		if got, _, _, miss := c.claim(compactKeys, roleCompaction, "cc1\x00main", "m1"); got != nil || miss != "expired" {
			t.Fatalf("expired compaction prefix: got=%v miss=%q, want nil/expired", got, miss)
		}
	})
}

func TestOriginRoleIsolatesAgentAuxiliaryAndSubagentCompactionReapsThem(t *testing.T) {
	_, subOwner := originRole(translate.Origin{Session: "cc1", Class: "subagent", Agent: "sub-7"})
	roleAux, auxOwner := originRole(translate.Origin{Session: "cc1", Class: "auxiliary", Kind: "summary-extraction", Agent: "sub-7"})
	roleSide, sideOwner := originRole(translate.Origin{Session: "cc1", Class: "side_reply", Kind: "followup", Agent: "sub-7"})
	if subOwner != "cc1\x00agent\x00sub-7" {
		t.Fatalf("subOwner = %q", subOwner)
	}
	if roleAux != roleOther || auxOwner != "cc1\x00agent\x00sub-7\x00auxiliary\x00summary-extraction" {
		t.Fatalf("aux originRole = (%v, %q)", roleAux, auxOwner)
	}
	if roleSide != roleOther || sideOwner != "cc1\x00agent\x00sub-7\x00side_reply\x00followup" {
		t.Fatalf("side_reply originRole = (%v, %q)", roleSide, sideOwner)
	}
	if auxOwner == subOwner || sideOwner == subOwner {
		t.Fatalf("agent-scoped auxiliary/side_reply owner collided with subagent owner %q", subOwner)
	}

	// Reaping a compacted subagent closes its own idle session and its agent-scoped auxiliary/side_reply sessions without touching other agents or main.
	now := time.Now()
	before := now.Add(-time.Minute)
	c := &acpConn{
		idle: []*acpSession{
			{id: "sub-main", owner: subOwner, ccSession: "cc1", idleSince: before},
			{id: "sub-aux", owner: auxOwner, ccSession: "cc1", idleSince: before},
			{id: "sub-side", owner: sideOwner, ccSession: "cc1", idleSince: before},
			{id: "other-agent", owner: "cc1\x00agent\x00sub-8", ccSession: "cc1", idleSince: before},
			{id: "main-sess", owner: "cc1\x00main", ccSession: "cc1", main: true, idleSince: before},
		},
	}
	c.reapCompacted(subOwner, "cc1", false, now)
	var kept []string
	for _, s := range c.idle {
		kept = append(kept, string(s.id))
	}
	if !slices.Equal(kept, []string{"other-agent", "main-sess"}) {
		t.Fatalf("reapCompacted kept %v, want [other-agent main-sess]", kept)
	}
}

func TestClaimWithRolesKeyMismatchDiagnostics(t *testing.T) {
	now := time.Now()
	orig := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u0"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "m1"}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u2-tool-result"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "m3"}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "summary-prompt"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "summary-answer"}}},
	}
	origKeys := historyKeys(orig)
	auxOwner := "cc1\x00agent\x00sub-1\x00auxiliary\x00summary-extraction"
	subOwner := "cc1\x00agent\x00sub-1"

	auxSess := &acpSession{owner: auxOwner, model: "m1", branch: origKeys[4], branchMsgs: 4, idleSince: now}
	recordHistoryKeys(auxSess, origKeys)
	titleSess := &acpSession{owner: auxOwner, model: "m1", branch: origKeys[0], branchMsgs: 0, idleSince: now.Add(time.Second)}
	recordHistoryKeys(titleSess, historyKeys(orig[:2]))
	parentSess := &acpSession{owner: subOwner, model: "m1", msgCount: 6, idleSince: now}

	// Mid-history mutation at message 2 (user) with parent subagent idle.
	mutated := slices.Clone(orig[:5])
	mutated[2] = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "[Old tool result content cleared]"}}}
	c := &acpConn{idle: []*acpSession{titleSess, auxSess, parentSess}}
	_, _, _, miss, detail := c.claimWithRoles(historyKeys(mutated), contentRoles(mutated), roleOther, auxOwner, "m1")
	if miss != "key_mismatch" || detail.commonPrefix != 2 || detail.diffRole != "user" || detail.ownerBranchMsgs != 4 || detail.parentIdleMsgs != 6 {
		t.Fatalf("mid-history mismatch: miss=%q detail=%+v", miss, detail)
	}

	// Shorter request (3 messages, held=2 < branchMsgs=4, prefix 0..2 matches) reports diffRole="shorter" and parentIdleMsgs=0 when parent absent.
	shorter := orig[:3]
	c2 := &acpConn{idle: []*acpSession{auxSess}}
	_, _, _, miss2, detail2 := c2.claimWithRoles(historyKeys(shorter), contentRoles(shorter), roleOther, auxOwner, "m1")
	if miss2 != "key_mismatch" || detail2.commonPrefix != 2 || detail2.diffRole != "shorter" || detail2.parentIdleMsgs != 0 {
		t.Fatalf("shorter request mismatch: miss=%q detail=%+v", miss2, detail2)
	}
}

func TestForkMinimumBenefitGuardSkipsZeroSavingsFork(t *testing.T) {
	a := newFakeACP(t, "fork-history")
	// Main turn 1 is tiny; auxiliary extends it with two large messages (>150KB total).
	// Fresh needs 2 prompts, forking turn 1 also needs 2 prompts -> must skip fork and use a fresh session (parent=none).
	r1 := toolsRequest("hi", "Read")
	r1.Origin = translate.Origin{Session: "cc1", Class: "main", Kind: "main"}
	resp1, err := a.Generate(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("m", acpPromptBudget/2+20_000)
	rAux := translate.Request{
		Config: r1.Config,
		Origin: translate.Origin{Session: "cc1", Class: "auxiliary", Kind: "summary-extraction"},
		Contents: []*genai.Content{
			r1.Contents[0],
			{Role: genai.RoleModel, Parts: resp1.Candidates[0].Content.Parts},
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: chunk}}},
			{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "ok"}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: chunk}}},
		},
	}
	respAux, err := a.Generate(context.Background(), rAux)
	if err != nil {
		t.Fatal(err)
	}
	if got := generatedText(t, respAux); !strings.Contains(got, "parent=none") {
		t.Fatalf("expected zero-savings multi-prompt fork to be skipped (parent=none), got %q", got)
	}
}

func TestReuseMissAndForkSkipDiagnostics(t *testing.T) {
	now := time.Now()
	conv := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u0"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "m1"}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u2"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "m3"}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u4"}}},
	}
	keys := historyKeys(conv)

	// 1. no_idle captures active, expiredCount, ownerActive, and parentActive.
	subOwner := "cc1\x00agent\x00sub-1"
	auxOwner := "cc1\x00agent\x00sub-1\x00auxiliary\x00summary-extraction"
	expSess := &acpSession{id: "old", owner: "other", model: "m1", idleSince: now.Add(-2 * time.Hour)}
	c := &acpConn{active: 3, idle: []*acpSession{expSess}, activeOwners: map[string]int{subOwner: 1, auxOwner: 2}}
	_, _, _, miss, detail := c.claimWithRoles(keys, contentRoles(conv), roleOther, auxOwner, "m1")
	if miss != "no_idle" || detail.active != 3 || detail.idleSessions != 0 || detail.expiredCount != 1 || !detail.ownerActive || !detail.parentActive || detail.reqMsgs != 5 {
		t.Fatalf("no_idle detail=%+v miss=%q", detail, miss)
	}

	// 2. no_owner_session captures parentIdleMsgs and parentActive.
	parentSess := &acpSession{id: "sub", owner: subOwner, model: "m1", msgCount: 4, idleSince: now}
	c2 := &acpConn{active: 2, idle: []*acpSession{parentSess}, activeOwners: map[string]int{auxOwner: 1}}
	_, _, _, miss2, detail2 := c2.claimWithRoles(keys, contentRoles(conv), roleOther, auxOwner, "m1")
	if miss2 != "no_owner_session" || detail2.active != 2 || detail2.idleSessions != 1 || detail2.ownerActive || detail2.parentActive || detail2.parentIdleMsgs != 4 {
		t.Fatalf("no_owner_session detail=%+v miss=%q", detail2, miss2)
	}

	// 3. acquireForkSourceDetail static reasons.
	if _, _, _, reason := (&acpConn{sessionFork: false}).acquireForkSourceDetail(keys, "cc1", "m1", 1); reason != "fork_disabled" {
		t.Fatalf("fork_disabled got %q", reason)
	}
	if _, _, _, reason := (&acpConn{sessionFork: true}).acquireForkSourceDetail(keys[:3], "cc1", "m1", 1); reason != "too_short" {
		t.Fatalf("too_short got %q", reason)
	}
	if _, _, _, reason := (&acpConn{sessionFork: true, retired: true}).acquireForkSourceDetail(keys, "cc1", "m1", 1); reason != "retired" {
		t.Fatalf("retired got %q", reason)
	}
	if _, _, _, reason := (&acpConn{sessionFork: true}).acquireForkSourceDetail(keys, "cc1", "m1", 1); reason != "no_idle" {
		t.Fatalf("no_idle got %q", reason)
	}
	if _, _, _, reason := (&acpConn{sessionFork: true, idle: []*acpSession{{id: "x", key: "other", idleSince: now}}}).acquireForkSourceDetail(keys, "cc1", "m1", 1); reason != "no_prefix_match" {
		t.Fatalf("no_prefix_match got %q", reason)
	}

	// 4. acpExchange.release() is idempotent and clears activeOwners.
	c3 := &acpConn{active: 1}
	c3.trackOwner(subOwner)
	x := &acpExchange{c: c3, owner: subOwner, ownerTracked: true}
	x.release()
	x.release()
	if c3.active != 0 || len(c3.activeOwners) != 0 {
		t.Fatalf("after double release: active=%d activeOwners=%v", c3.active, c3.activeOwners)
	}
}

func TestTailFixReminderSentOnceAndClearedOnCleanTurn(t *testing.T) {
	a := newFakeACP(t, "tail-fix-reminder")
	toolConfig := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
			{Name: "Write", ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []any{"file_path", "content"}}},
		}}},
	}
	// Turn 1: compound stray quotes + missing outer '}' repaired locally -> must set tailFixReminder.
	r1 := translate.Request{
		Config:   toolConfig,
		Origin:   translate.Origin{Session: "cc1", Class: "main", Kind: "main"},
		Contents: []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "turn1"}}}},
	}
	resp1, err := a.Generate(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	parts1 := resp1.Candidates[0].Content.Parts
	if len(parts1) != 1 || parts1[0].FunctionCall == nil || parts1[0].FunctionCall.Name != "Write" {
		t.Fatalf("turn1 parts=%#v, want repaired Write call", parts1)
	}

	// Turn 2: must reuse same session and include acpTailFixReminder; fake returns clean text -> clears reminder.
	r2 := translate.Request{
		Config: toolConfig,
		Origin: r1.Origin,
		Contents: []*genai.Content{
			r1.Contents[0],
			{Role: genai.RoleModel, Parts: parts1},
			{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: parts1[0].FunctionCall.ID, Name: "Write", Response: map[string]any{"ok": true}}}}},
		},
	}
	resp2, err := a.Generate(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if got := generatedText(t, resp2); !strings.Contains(got, "prompt=2") || !strings.Contains(got, "reminder=true") {
		t.Fatalf("turn2=%q, want prompt=2 reminder=true", got)
	}

	// Turn 3: clean turn 2 cleared tailFixReminder -> must NOT send reminder again.
	r3 := translate.Request{
		Config: toolConfig,
		Origin: r1.Origin,
		Contents: append(slices.Clone(r2.Contents),
			&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
			&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "turn3"}}},
		),
	}
	resp3, err := a.Generate(context.Background(), r3)
	if err != nil {
		t.Fatal(err)
	}
	if got := generatedText(t, resp3); !strings.Contains(got, "prompt=3") || !strings.Contains(got, "reminder=false") {
		t.Fatalf("turn3=%q, want prompt=3 reminder=false", got)
	}
}

func TestExtraBracketTailFixReminderSentOnce(t *testing.T) {
	a := newFakeACP(t, "tail-fix-extra-bracket")
	toolConfig := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
			{Name: "Read", ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}, "required": []any{"file_path"}}},
		}}},
	}
	r1 := translate.Request{
		Config:   toolConfig,
		Origin:   translate.Origin{Session: "cc-eb", Class: "main", Kind: "main"},
		Contents: []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "turn1"}}}},
	}
	resp1, err := a.Generate(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	parts1 := resp1.Candidates[0].Content.Parts
	if len(parts1) != 1 || parts1[0].FunctionCall == nil || parts1[0].FunctionCall.Name != "Read" {
		t.Fatalf("turn1 parts=%#v, want repaired Read call", parts1)
	}

	r2 := translate.Request{
		Config: toolConfig,
		Origin: r1.Origin,
		Contents: []*genai.Content{
			r1.Contents[0],
			{Role: genai.RoleModel, Parts: parts1},
			{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: parts1[0].FunctionCall.ID, Name: "Read", Response: map[string]any{"ok": true}}}}},
		},
	}
	resp2, err := a.Generate(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if got := generatedText(t, resp2); !strings.Contains(got, "prompt=2") || !strings.Contains(got, "extra_bracket_reminder=true") {
		t.Fatalf("turn2=%q, want prompt=2 extra_bracket_reminder=true", got)
	}

	r3 := translate.Request{
		Config: toolConfig,
		Origin: r1.Origin,
		Contents: append(slices.Clone(r2.Contents),
			&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
			&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "turn3"}}},
		),
	}
	resp3, err := a.Generate(context.Background(), r3)
	if err != nil {
		t.Fatal(err)
	}
	if got := generatedText(t, resp3); !strings.Contains(got, "prompt=3") || !strings.Contains(got, "extra_bracket_reminder=false") {
		t.Fatalf("turn3=%q, want prompt=3 extra_bracket_reminder=false", got)
	}
}

func TestExpiredCompactionAndBranchSessionDiagnostics(t *testing.T) {
	now := time.Now()
	keys := []string{"empty", "k1", "k2", "k3"}
	c := &acpConn{
		sessionFork: true,
		idle: []*acpSession{
			{id: "main-exp", owner: "cc1\x00main", ccSession: "cc1", main: true, key: "k2", msgCount: 2, model: "m1", idleSince: now.Add(-acpMainIdleTimeout - time.Minute)},
			{id: "aux-exp", owner: "cc1\x00auxiliary\x00summary-extraction", ccSession: "cc1", auxiliary: true, key: "k-old", branch: "k1", branchMsgs: 1, model: "m1", idleSince: now.Add(-acpMainIdleTimeout - time.Minute)},
		},
	}
	// acquireCompactionForkSource skips expired sessions without pruning them so fallback claimWithDetail still reports "expired".
	if src, _, _, _ := c.acquireCompactionForkSource(keys, "cc1\x00main", "m1"); src != nil {
		t.Fatalf("acquireCompactionForkSource returned expired session %v", src)
	}
	if len(c.idle) != 2 {
		t.Fatalf("acquireCompactionForkSource pruned idle sessions early: len=%d, want 2", len(c.idle))
	}
	s, _, _, miss, detail := c.claimWithDetail(keys, roleCompaction, "cc1\x00main", "m1")
	if s != nil || miss != "expired" || detail.expiredCount != 2 {
		t.Fatalf("compaction claim = (%v, %q, expired=%d), want (nil, expired, 2)", s, miss, detail.expiredCount)
	}

	// Expired branched roleOther session also classifies as "expired".
	c2 := &acpConn{
		idle: []*acpSession{
			{id: "aux-exp", owner: "cc1\x00auxiliary\x00summary-extraction", ccSession: "cc1", auxiliary: true, key: "k-old", branch: "k1", branchMsgs: 1, model: "m1", idleSince: now.Add(-acpMainIdleTimeout - time.Minute)},
		},
	}
	s2, _, _, miss2, detail2 := c2.claimWithDetail(keys, roleOther, "cc1\x00auxiliary\x00summary-extraction", "m1")
	if s2 != nil || miss2 != "expired" || detail2.expiredCount != 1 {
		t.Fatalf("branch claim = (%v, %q, expired=%d), want (nil, expired, 1)", s2, miss2, detail2.expiredCount)
	}
}

func TestSmallMalformedRewriteLogsSchemaReasonAndTailShape(t *testing.T) {
	var buf bytes.Buffer
	oldLogger := acpLogger
	acpLogger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	t.Cleanup(func() { acpLogger = oldLogger })

	a := newFakeACP(t, "tool-malformed")
	req := toolsRequest("run", "Bash")
	_, _ = a.Generate(context.Background(), req)
	logged := buf.String()
	if !strings.Contains(logged, `schema_reason=`) || !strings.Contains(logged, `tail_shape=`) {
		t.Fatalf("small malformed rewrite log missing schema_reason or tail_shape:\n%s", logged)
	}

	buf.Reset()
	a2 := newFakeACP(t, "tool-after-prose")
	_, _ = a2.Generate(context.Background(), toolsRequest("run", "fixture_update"))
	logged2 := buf.String()
	if !strings.Contains(logged2, `after_prose=true`) || strings.Contains(logged2, `schema_reason=`) {
		t.Fatalf("after-prose rewrite log = %s, want after_prose=true without schema_reason", logged2)
	}
}
