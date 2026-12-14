package provider

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// Models write regular expressions and shell commands into JSON strings with single backslashes (issue #83). They must reach Claude Code as the tool call the model meant, not as raw JSON text that ends the turn.
func TestParseAnswerRepairsBackslashesInToolCalls(t *testing.T) {
	cases := []struct{ name, answer, command string }{
		{"regex dot", `{"tool_use":{"name":"Bash","input":{"command":"rg 'hooks\.json'"}}}`, `rg 'hooks\.json'`},
		{"grep alternation", `{"tool_use":{"name":"Bash","input":{"command":"grep -rn 'printStatus\|status\(' cmd"}}}`, `grep -rn 'printStatus\|status\(' cmd`},
		{"digits and dollar", `{"tool_use":{"name":"Bash","input":{"command":"rg '\d+\s\$'"}}}`, `rg '\d+\s\$'`},
		{"windows path", `{"tool_use":{"name":"Bash","input":{"command":"dir C:\users\x"}}}`, `dir C:\users\x`},
		{"valid escapes kept", `{"tool_use":{"name":"Bash","input":{"command":"printf \"a\\tb\u00e9\"\n"}}}`, "printf \"a\\tb\u00e9\"\n"},
		{"word boundary", `{"tool_use":{"name":"Bash","input":{"command":"rg 'foo\b' -e '\f'"}}}`, `rg 'foo\b' -e '\f'`},
		{"word boundary with bad escape", `{"tool_use":{"name":"Bash","input":{"command":"rg '\bfoo\.go'"}}}`, `rg '\bfoo\.go'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parts, exact, err := parseAnswer(tc.answer)
			if err != nil {
				t.Fatal(err)
			}
			if !exact || len(parts) != 1 || parts[0].FunctionCall == nil {
				t.Fatalf("exact=%v parts=%#v", exact, parts)
			}
			if got := parts[0].FunctionCall.Args["command"]; got != tc.command {
				t.Fatalf("command %q, want %q", got, tc.command)
			}
		})
	}
}

func TestParseAnswerRestoresBackslashLettersInNestedInput(t *testing.T) {
	parts, _, err := parseAnswer(`{"tool_use":{"name":"MultiEdit","input":{"edits":[{"old_string":"a\bb","n":1}],"content":"page\fbreak"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	args := parts[0].FunctionCall.Args
	if args["edits"].([]any)[0].(map[string]any)["old_string"] != `a\bb` {
		t.Fatalf("backspace not restored: %#v", args)
	}
	// A file can hold real form feeds; only a command cannot.
	if args["content"] != "page\fbreak" {
		t.Fatalf("form feed in content changed: %#v", args)
	}
}

func TestParseAnswerReportsAMalformedToolCall(t *testing.T) {
	for _, answer := range []string{
		`{"tool_use":{"name":"Bash","input":{"command":"echo "hi""}}}`,
		`{"text":"Running \"it\".", "tool_use":{"name":"Bash","input":{"command":"echo "hi""}}}`,
		"```json\n" + `{"tool_use":{"name":"Bash","input":{"command":"ls`,
	} {
		_, _, err := parseAnswer(answer)
		var malformed *malformedToolUseError
		if !errors.As(err, &malformed) {
			t.Fatalf("%q: error %v, want a malformed tool call", answer, err)
		}
	}
	// An answer that is not an envelope at all is still passed on as text.
	parts, exact, err := parseAnswer(`{"thinking": "unclosed`)
	if err != nil || exact || len(parts) != 1 || parts[0].Text != `{"thinking": "unclosed` {
		t.Fatalf("parts=%#v exact=%v err=%v", parts, exact, err)
	}
}

func TestACPRewritesAToolCallAppendedToPlainText(t *testing.T) {
	req := textRequest("Update the fixture item.")
	req.Config = &genai.GenerateContentConfig{Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "fixture_update"}}}}}
	for _, base := range []string{"tool-after-prose", "text-tool-after-prose"} {
		for _, stream := range []bool{false, true} {
			name := "generate"
			if stream {
				name = "stream"
			}
			for _, twice := range []bool{false, true} {
				mode := base
				if twice {
					mode += "-twice"
				}
				t.Run(name+"/"+mode, func(t *testing.T) {
					a := newFakeACP(t, mode)
					var parts []*genai.Part
					var err error
					collect := func(resp *genai.GenerateContentResponse, callErr error) {
						if resp != nil {
							parts = append(parts, resp.Candidates[0].Content.Parts...)
						}
						if callErr != nil {
							err = callErr
						}
					}
					if stream {
						for resp, callErr := range a.Stream(context.Background(), req) {
							collect(resp, callErr)
						}
					} else {
						collect(a.Generate(context.Background(), req))
					}
					if twice {
						// The prose before the envelope may already be streamed; the envelope itself never is.
						var retryable *translate.RetryableError
						if !errors.As(err, &retryable) || (!stream && len(parts) != 0) {
							t.Fatalf("parts=%v, err=%v; want a retryable error", parts, err)
						}
						for _, part := range parts {
							if part.FunctionCall != nil || strings.Contains(part.Text, "{") {
								t.Fatalf("parts=%v; the envelope reached Claude Code", parts)
							}
						}
						return
					}
					// Streamed, the prose arrives in chunks as it is written; the tool call comes last.
					var text strings.Builder
					for _, part := range parts[:max(len(parts)-1, 0)] {
						text.WriteString(part.Text)
					}
					if err != nil || len(parts) < 2 || strings.TrimSpace(text.String()) != "Updating the item now." {
						t.Fatalf("parts=%v, err=%v; want clean text and a new tool call", parts, err)
					}
					call := parts[len(parts)-1].FunctionCall
					if call == nil || call.Name != "fixture_update" || call.Args["value"] != "sx 2" {
						t.Fatalf("call=%v; want the same session's second answer, not the original call", call)
					}
				})
			}
		}
	}
}

// A tool envelope after prose is recognized whatever separates the two, whether it carries tool_use(s) alone or with text, and while streaming the prose is shown at once and the envelope never.
func TestToolUseAfterProse(t *testing.T) {
	envelopes := []string{
		`{"tool_use":{"name":"Read","input":{"file_path":"a.go"}}}`,
		`{"text":"Reading it now.","tool_use":{"name":"Read","input":{"file_path":"a.go"}}}`,
		`{"text":"Reading both.","tool_uses":[{"name":"Read","input":{"file_path":"a.go"}}]}`,
		`{"tool_use":{"name":"Read","input":{"file_path":"a.go"}},"text":"Reading it now."}`,
		`{"text":"Reading it now.","tool_use":{"name":"Read","input":{"file_path":"a\.go"}}}`,
	}
	names := map[string]struct{}{"Read": {}}
	for _, envelope := range envelopes {
		for _, prose := range []string{"Reading it now.", "Reading it now. ", "Reading it now.\n", "Reading it now.\n\n", "Let me read the file:", "Let me read the file:\n", "Reading it now", "Map {a} first, then "} {
			answer := prose + envelope
			if !toolUseAfterProse(answer, names) {
				t.Errorf("%q: not recognized", answer)
			}
			d := envelopeDecoder{toolNames: names}
			var streamed string
			for i := range len(answer) {
				streamed += d.feed(answer[i : i+1])
			}
			if streamed != prose {
				t.Errorf("%q: streamed %q before the turn ended, want %q", answer, streamed, prose)
			}
			var malformed *malformedToolUseError
			if _, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn}); !errors.As(err, &malformed) || !malformed.afterProse {
				t.Errorf("%q: finish err %v, want a tool call after prose", answer, err)
			}
		}
	}
	for _, answer := range []string{
		"Reading it now." + `{"tool_use":{"name":"Read","input":{"file_path":"a.go"}}} and more`,
		"Reading it now." + `{"text":"x","tool_use":{"name":"Read","input":{"file_path":"a.go"}}} and more`,
		"Reading it now." + `{"tool_use":{"name":"Read","input":"a.go"}}`,
		"Reading it now." + `{"text":"x","tool_use":{"name":"Read","input":"a.go"}}`,
		"Reading it now." + `{"tool_use":{"name":"Read","input":{}},"extra":"x"}`,
		"Reading it now." + `{"text":123,"tool_use":{"name":"Read","input":{}}}`,
		"Reading it now." + `{"text":"only text"}`,
		"Reading it now." + `{"text":"only text","tool_uses":[]}`,
	} {
		if toolUseAfterProse(answer, names) {
			t.Errorf("%q: recognized", answer)
		}
	}
	// Plain text with tools offered streams as it arrives, including inline text-only JSON examples.
	d := envelopeDecoder{toolNames: names}
	if got := d.feed("A plain answer with {braces} and "); got != "A plain answer with {braces} and " {
		t.Errorf("streamed %q", got)
	}
	if got := d.feed(`{"text":"example"} and `); got != `{"text":"example"} and ` {
		t.Errorf("streamed %q", got)
	}
	if got := d.feed("more."); got != "more." {
		t.Errorf("streamed %q", got)
	}
	if got := d.feed(` See {"text":"C:\users\a"} for `); got != ` See {"text":"C:\users\a"} for ` {
		t.Errorf("streamed %q; a closed text-only example with a stray backslash was held", got)
	}
	if got := d.feed(`{"text":"C:\users","tool_use":{"name":"fixture_update","input":{}}}`); got != "" {
		t.Errorf("streamed %q; a text+tool envelope with a stray backslash reached the screen", got)
	}
}

func TestACPKeepsToolExamplesAsText(t *testing.T) {
	envelope := `{"tool_use":{"name":"fixture_update","input":{}}}`
	textEnvelope := `{"text":"x","tool_use":{"name":"fixture_update","input":{}}}`
	offered := map[string]struct{}{"fixture_update": {}}
	for _, tc := range []struct {
		name, text string
		names      map[string]struct{}
	}{
		{"fenced example", "Example:\n```json\n" + envelope + "\n```", offered},
		{"fenced text+tool example", "Example:\n```json\n" + textEnvelope + "\n```", offered},
		{"inline example", "Example: `" + envelope + "`", offered},
		{"inline text+tool example", "Example: `" + textEnvelope + "`", offered},
		{"plain prose", "The item was updated.", offered},
		{"text-only json", "Example: " + `{"text":"hello"}`, offered},
		{"unoffered name", "Example." + envelope, map[string]struct{}{"other": {}}},
		{"unoffered text+tool name", "Example.\n\n" + textEnvelope, map[string]struct{}{"other": {}}},
		{"tools disabled", "Example." + envelope, nil},
		{"tools disabled text+tool", "Example.\n\n" + textEnvelope, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := envelopeDecoder{toolNames: tc.names}
			first := d.feed(tc.text)
			parts, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range parts {
				if part.FunctionCall != nil {
					t.Fatal("an example must not become a tool call")
				}
				first += part.Text
			}
			if first != tc.text {
				t.Fatalf("text changed: %q, want %q", first, tc.text)
			}
		})
	}
}

// A text answer with quotes the model did not escape is read as text, and streamed byte by byte it shows exactly that text: the quote that ends the string is the last one, before the closing brace. With a tool call after the text the quotes cannot be resolved, so it is a malformed tool call.
func TestStrayQuotesInText(t *testing.T) {
	for _, tc := range []struct{ answer, want string }{
		{`{"text":"line one\nsay "hi""}`, "line one\nsay \"hi\""},
		{`{"text":"He said "use \"x\" here", then left."}`, `He said "use "x" here", then left.`},
		{"{\"text\":\"Run `grep \"foo\" a.go` and \"done\".\"}", "Run `grep \"foo\" a.go` and \"done\"."},
		{`{"text":"a map {"k": "v"} inline"}`, `a map {"k": "v"} inline`},
		{`{"text":"ends with a quote ""}`, `ends with a quote "`},
		{"```json\n{\"text\":\"fenced \"quote\"\"}\n```", `fenced "quote"`},
		{"{\"text\": \"spaced \"quote\" \" \n}", `spaced "quote" `},
	} {
		parts, exact, err := parseAnswer(tc.answer)
		if err != nil || !exact || len(parts) != 1 || parts[0].Text != tc.want {
			t.Errorf("%s: parts %#v, exact %v, err %v; want %q", tc.answer, parts, exact, err, tc.want)
			continue
		}
		var d envelopeDecoder
		var streamed string
		for i := range len(tc.answer) {
			streamed += d.feed(tc.answer[i : i+1])
		}
		rest, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
		for _, part := range rest {
			streamed += part.Text
		}
		if err != nil || streamed != tc.want {
			t.Errorf("%s: streamed %q, err %v; want %q", tc.answer, streamed, err, tc.want)
		}
	}
	var malformed *malformedToolUseError
	if _, _, err := parseAnswer(`{"text":"say "hi"","tool_use":{"name":"Read","input":{}}}`); !errors.As(err, &malformed) {
		t.Errorf("text with a stray quote before a tool call: err %v, want a malformed tool call", err)
	}
	cut := `{"text":"say "hi`
	if parts, exact, err := acpAnswerParts(cut, acp.PromptResponse{StopReason: acp.StopReasonMaxTokens}, nil); err != nil || exact || len(parts) != 1 || parts[0].Text != cut {
		t.Errorf("cut-off text: parts %#v, exact %v, err %v; want it passed on as written", parts, exact, err)
	}
}

// An unescaped "}" inside a {"text":"..."} answer closes the first decodeEnvelopes pass early; parseAnswerDetail must recover the full text without truncating it, while never corrupting genuine trailing prose that happens to end with a braced expression or silently dropping a following tool call.
func TestStrayQuoteBraceInText(t *testing.T) {
	for _, tc := range []struct{ name, answer, want string }{
		{"unescaped quote-brace mid-text", `{"text":"Look at "} and then more text."}`, `Look at "} and then more text.`},
		{"stray backslash before unescaped quote-brace", `{"text":"Path C:\users and "} then {\"k\":\"v\"} done."}`, `Path C:\users and "} then {"k":"v"} done.`},
		{"unescaped quote-brace with balanced inline object later", `{"text":"Look at "} and here is {"k":"v"} inline."}`, `Look at "} and here is {"k":"v"} inline.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, detail, err := parseAnswerDetail(tc.answer)
			if err != nil || !detail.exact || detail.envelopeKind != "text" || len(parts) != 1 || parts[0].Text != tc.want {
				t.Fatalf("parseAnswerDetail: parts=%#v detail=%+v err=%v; want %q", parts, detail, err, tc.want)
			}
			var d envelopeDecoder
			var streamed strings.Builder
			for i := range len(tc.answer) {
				streamed.WriteString(d.feed(tc.answer[i : i+1]))
			}
			rest, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
			if err != nil || !d.exact {
				t.Fatalf("finish: exact=%v err=%v", d.exact, err)
			}
			for _, part := range rest {
				streamed.WriteString(part.Text)
			}
			if streamed.String() != tc.want {
				t.Fatalf("streamed=%q, want %q", streamed.String(), tc.want)
			}
		})
	}

	// Trailing prose after a finished text envelope must NOT be merged even if it ends in "}.
	for _, tc := range []struct{ name, answer, wantText string }{
		{"trailing prose ending with JSON object", "{\"text\":\"Done.\"}\nHere is {\"k\":\"v\"}", "Done."},
		{"trailing prose ending with Go struct literal", "{\"text\":\"Done.\"}\nIn Go: Foo{Bar: \"baz\"}", "Done."},
		{"trailing prose ending with shell expansion", "{\"text\":\"Done.\"}\nUse ${FOO:-\"bar\"}", "Done."},
		{"trailing prose ending with JSON with stray backslash", "{\"text\":\"Done.\"}\nReturn {\"path\":\"C:\\users\"}", "Done."},
		{"trailing prose ending with JSON object containing brace in string", "{\"text\":\"Done.\"}\nHere is {\"k\":\"a}b\"}", "Done."},
		{"envelope with explicit null tool_use followed by trailing text", `{"text":"a","tool_use":null} more"}`, "a"},
	} {
		t.Run("no-corrupt/"+tc.name, func(t *testing.T) {
			parts, detail, err := parseAnswerDetail(tc.answer)
			if err != nil || detail.exact || detail.inexactReason != "trailing_after_envelope" || detail.envelopeKind != "text" || len(parts) != 1 || parts[0].Text != tc.wantText {
				t.Fatalf("parts=%#v detail=%+v err=%v; want inexact trailing_after_envelope text=%q", parts, detail, err, tc.wantText)
			}
		})
	}

	// Unescaped "}" inside text before a tool call must report malformedToolUseError rather than silently dropping the tool call.
	var malformed *malformedToolUseError
	if _, _, err := parseAnswerDetail(`{"text":"See {\"a\":\"b"} now.","tool_use":{"name":"Read","input":{}}}`); !errors.As(err, &malformed) {
		t.Fatalf("unescaped quote-brace before tool_use: err=%v, want malformedToolUseError", err)
	}
}

// The streamed text of an envelope with stray backslashes is what parseAnswer reads, so nothing is lost or repeated at the end.
func TestEnvelopeDecoderStreamsStrayBackslashes(t *testing.T) {
	for _, answer := range []string{
		`{"text":"use rg 'a\.b\|c' in C:\users and \uZZ or \u12"}`,
		`{"text":"tail \u00e9 \ud83d\ude00 \"q\" end\\"}`,
	} {
		var d envelopeDecoder
		var streamed strings.Builder
		for _, r := range answer {
			streamed.WriteString(d.feed(string(r)))
		}
		rest, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range rest {
			streamed.WriteString(part.Text)
		}
		parts, _, _ := parseAnswer(answer)
		if streamed.String() != parts[0].Text {
			t.Fatalf("streamed %q, parsed %q", streamed.String(), parts[0].Text)
		}
		if len(rest) != 0 {
			t.Fatalf("%q: text left for the end: %#v", answer, rest)
		}
	}
}

func TestACPAsksTheSessionToRewriteAMalformedToolCall(t *testing.T) {
	check := func(t *testing.T, parts []*genai.Part) {
		t.Helper()
		// The fake answers the repair prompt with its session and how many prompts that session received: the same session, second prompt.
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Args["command"] != "sx 2" {
			t.Fatalf("unexpected parts: %#v", parts)
		}
	}
	t.Run("generate", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed-once")
		resp, err := a.Generate(context.Background(), textRequest("hi"))
		if err != nil {
			t.Fatal(err)
		}
		check(t, resp.Candidates[0].Content.Parts)
	})
	t.Run("stream", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed-once")
		chunks := collectStream(t, a, textRequest("hi"))
		if len(chunks) != 1 {
			t.Fatalf("got %d chunks", len(chunks))
		}
		check(t, chunks[0].Candidates[0].Content.Parts)
	})
}

func TestACPRetriesAToolCallMalformedTwice(t *testing.T) {
	isRetryable := func(t *testing.T, err error) {
		t.Helper()
		var retryable *translate.RetryableError
		if !errors.As(err, &retryable) {
			t.Fatalf("error %v, want one Claude Code retries", err)
		}
	}
	t.Run("generate", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed")
		_, err := a.Generate(context.Background(), textRequest("hi"))
		isRetryable(t, err)
	})
	t.Run("stream", func(t *testing.T) {
		a := newFakeACP(t, "tool-malformed")
		var errs []error
		for resp, err := range a.Stream(context.Background(), textRequest("hi")) {
			if resp != nil {
				t.Fatalf("nothing must reach Claude Code before the error: %#v", resp)
			}
			errs = append(errs, err)
		}
		if len(errs) != 1 {
			t.Fatalf("errors %v", errs)
		}
		isRetryable(t, errs[0])
	})
}

// Claude Code sends a tool call back as its tool read the input: its Edit tool adds "replace_all": false. The conversation must still match the session that wrote the call, or every edit would make the next request read the whole conversation again.
func TestHistoryKeyIgnoresTheInputClaudeCodeEchoesForAToolCall(t *testing.T) {
	parts, _, err := parseAnswer(`{"tool_use":{"name":"Edit","input":{"file_path":"/tmp/a.go","old_string":"x","new_string":"y"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := translate.Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	var input map[string]any
	_ = json.Unmarshal(blocks[0].Input, &input)
	input["replace_all"] = false
	blocks[0].Input, _ = json.Marshal(input)
	assistant, _ := json.Marshal(blocks)
	echoed, err := translate.ToGemini(anthropic.MessagesRequest{Messages: []anthropic.Message{
		{Role: "user", Content: json.RawMessage(`"edit it"`)},
		{Role: "assistant", Content: assistant},
	}})
	if err != nil {
		t.Fatal(err)
	}
	original := []*genai.Content{genai.NewContentFromText("edit it", genai.RoleUser), {Role: genai.RoleModel, Parts: parts}}
	if historyKey(echoed.Contents) != historyKey(original) {
		t.Fatal("the echoed edit does not match the conversation the session holds")
	}
}

// A tool call cut off by the output limit is not written again, which would run into the same limit: it is passed on as text with that stop reason, as before.
func TestACPAnswerPartsPassesOnAToolCallCutOffByTheOutputLimit(t *testing.T) {
	raw := `{"tool_use":{"name":"Write","input":{"content":"long`
	parts, exact, err := acpAnswerParts(raw, acp.PromptResponse{StopReason: acp.StopReasonMaxTokens}, nil)
	if err != nil || exact || len(parts) != 1 || parts[0].Text != raw {
		t.Fatalf("parts=%#v exact=%v err=%v", parts, exact, err)
	}
}

func TestACPRewritesAMalformedToolCallAfterText(t *testing.T) {
	t.Run("generate", func(t *testing.T) {
		a := newFakeACP(t, "text-tool-malformed-once")
		resp, err := a.Generate(context.Background(), textRequest("hi"))
		if err != nil {
			t.Fatal(err)
		}
		parts := resp.Candidates[0].Content.Parts
		if len(parts) != 2 || parts[0].Text != "Running it." || parts[1].FunctionCall == nil || parts[1].FunctionCall.Args["command"] != "sx 2" {
			t.Fatalf("unexpected parts: %#v", parts)
		}
	})
	t.Run("stream", func(t *testing.T) {
		a := newFakeACP(t, "text-tool-malformed-once")
		var text strings.Builder
		var call *genai.FunctionCall
		for _, chunk := range collectStream(t, a, textRequest("hi")) {
			for _, part := range chunk.Candidates[0].Content.Parts {
				text.WriteString(part.Text)
				if part.FunctionCall != nil {
					call = part.FunctionCall
				}
			}
		}
		// The text streamed before the malformed call is shown once, and the rewritten call follows it.
		if text.String() != "Running it." || call == nil || call.Args["command"] != "sx 2" {
			t.Fatalf("text %q, call %#v", text.String(), call)
		}
	})
}

func TestParseAnswerParallelToolUses(t *testing.T) {
	t.Run("parallel calls with backslash repair", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Grep","input":{"pattern":"foo\.bar\b"}}]}`)
		if err != nil || !exact {
			t.Fatalf("err=%v exact=%v", err, exact)
		}
		if len(parts) != 2 || parts[0].FunctionCall == nil || parts[1].FunctionCall == nil {
			t.Fatalf("parts=%#v", parts)
		}
		c0, c1 := parts[0].FunctionCall, parts[1].FunctionCall
		if c0.ID == "" || c1.ID == "" || c0.ID == c1.ID {
			t.Fatalf("expected distinct non-empty IDs: %q %q", c0.ID, c1.ID)
		}
		if c0.Name != "Read" || c0.Args["file_path"] != "a.go" {
			t.Fatalf("call 0: %#v", c0)
		}
		if c1.Name != "Grep" || c1.Args["pattern"] != `foo\.bar\b` {
			t.Fatalf("call 1: %#v", c1)
		}
	})

	t.Run("text plus parallel calls", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"text":"Checking both.","tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Read","input":{"file_path":"b.go"}}]}`)
		if err != nil || !exact || len(parts) != 3 {
			t.Fatalf("err=%v exact=%v parts=%#v", err, exact, parts)
		}
		if parts[0].Text != "Checking both." || parts[1].FunctionCall.Args["file_path"] != "a.go" || parts[2].FunctionCall.Args["file_path"] != "b.go" {
			t.Fatalf("unexpected parts: %#v", parts)
		}
	})

	t.Run("empty tool_uses with text", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"text":"Nothing to run.","tool_uses":[]}`)
		if err != nil || !exact || len(parts) != 1 || parts[0].Text != "Nothing to run." {
			t.Fatalf("err=%v exact=%v parts=%#v", err, exact, parts)
		}
	})

	t.Run("tool_use and tool_uses combined", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"tool_use":{"name":"Read","input":{"file_path":"a.go"}},"tool_uses":[{"name":"Read","input":{"file_path":"b.go"}}]}`)
		if err != nil || !exact || len(parts) != 2 {
			t.Fatalf("err=%v exact=%v parts=%#v", err, exact, parts)
		}
		if parts[0].FunctionCall.Args["file_path"] != "a.go" || parts[1].FunctionCall.Args["file_path"] != "b.go" {
			t.Fatalf("unexpected calls: %#v", parts)
		}
	})

	t.Run("duplicate call in tool_uses is dropped and marks exact false", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"tool_uses":[{"name":"Read","input":{"file_path":"a.go","limit":10}},{"name":"Read","input":{"limit":10,"file_path":"a.go"}},{"name":"Read","input":{"file_path":"b.go"}}]}`)
		if err != nil || exact || len(parts) != 2 {
			t.Fatalf("err=%v exact=%v parts=%#v", err, exact, parts)
		}
		if parts[0].FunctionCall.Args["file_path"] != "a.go" || parts[1].FunctionCall.Args["file_path"] != "b.go" {
			t.Fatalf("unexpected calls: %#v", parts)
		}
	})

	t.Run("second top-level object calls are still dropped", func(t *testing.T) {
		parts, exact, err := parseAnswer(`{"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Read","input":{"file_path":"b.go"}}]}{"tool_use":{"name":"Bash","input":{"command":"rm -rf /"}}}`)
		if err != nil || exact || len(parts) != 2 {
			t.Fatalf("err=%v exact=%v parts=%#v", err, exact, parts)
		}
		for _, part := range parts {
			if part.FunctionCall == nil || part.FunctionCall.Name != "Read" {
				t.Fatalf("unexpected part: %#v", part)
			}
		}
	})
}

func TestParseAnswerMalformedToolUses(t *testing.T) {
	for _, answer := range []string{
		`{"tool_uses":[{"name":"Bash","input":{"command":"echo "hi""}}]}`,
		`{"text":"Running.","tool_uses":[{"name":"Bash","input":{"command":"ls`,
		`{"tool_uses":[null]}`,
		`{"tool_uses":"not-an-array"}`,
	} {
		_, _, err := parseAnswer(answer)
		var malformed *malformedToolUseError
		if !errors.As(err, &malformed) {
			t.Fatalf("%q: error %v, want *malformedToolUseError", answer, err)
		}
	}
	if _, _, err := parseAnswer(`{"tool_uses":[{"name":"","input":{}}]}`); err == nil {
		t.Fatal("empty tool name must return an error")
	}
}

func TestEnvelopeDecoderStreamsTextAndParallelToolUses(t *testing.T) {
	answer := `{"text":"Checking.","tool_uses":[{"name":"Read","input":{"file_path":"a.go"}},{"name":"Read","input":{"file_path":"b.go"}}]}`
	var d envelopeDecoder
	var streamed strings.Builder
	for _, r := range answer {
		streamed.WriteString(d.feed(string(r)))
	}
	rest, err := d.finish(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
	if err != nil {
		t.Fatal(err)
	}
	if streamed.String() != "Checking." {
		t.Fatalf("streamed %q, want %q", streamed.String(), "Checking.")
	}
	if len(rest) != 2 || rest[0].FunctionCall == nil || rest[1].FunctionCall == nil {
		t.Fatalf("rest=%#v", rest)
	}
	if !d.exact || len(d.answer) != 3 {
		t.Fatalf("exact=%v answer=%#v", d.exact, d.answer)
	}
}

func TestSyntaxErrorSnippetUTF8AndNotInError(t *testing.T) {
	raw := `{"tool_use":{"name":"Write","input":{"content":"前缀使用 "这里" 导致 JSON 报错"}}}`
	_, _, err := parseAnswer(raw)
	var malformed *malformedToolUseError
	if !errors.As(err, &malformed) {
		t.Fatalf("err=%v, want *malformedToolUseError", err)
	}
	if malformed.snippet == "" || !strings.Contains(malformed.snippet, "这里") {
		t.Fatalf("snippet=%q, want UTF-8 excerpt around error", malformed.snippet)
	}
	if strings.Contains(malformed.Error(), malformed.snippet) {
		t.Fatalf("snippet must not leak into Error(): %q", malformed.Error())
	}
}

func TestACPRepairUsesLowThinkingAndReusesSession(t *testing.T) {
	cases := []struct {
		name     string
		level    genai.ThinkingLevel
		wantNext string
	}{
		{"explicit high", genai.ThinkingLevelHigh, "high"},
		{"default empty", "", "high"},
		// Unoffered xhigh falls back to agy's default (high), never staying stuck at low.
		{"unoffered xhigh", genai.ThinkingLevelXhigh, "high"},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			modeName := "generate"
			if stream {
				modeName = "stream"
			}
			t.Run(tc.name+"/"+modeName, func(t *testing.T) {
				a := newFakeACP(t, "tool-malformed-reuse")
				req1 := textRequest("hi")
				req1.ThinkingLevel = tc.level
				var turn1Parts []*genai.Part
				if stream {
					for _, ch := range collectStream(t, a, req1) {
						turn1Parts = append(turn1Parts, ch.Candidates[0].Content.Parts...)
					}
				} else {
					resp, err := a.Generate(context.Background(), req1)
					if err != nil {
						t.Fatal(err)
					}
					turn1Parts = resp.Candidates[0].Content.Parts
				}
				if len(turn1Parts) != 1 || turn1Parts[0].FunctionCall == nil {
					t.Fatalf("turn1 parts=%#v", turn1Parts)
				}
				cmd, _ := turn1Parts[0].FunctionCall.Args["command"].(string)
				fields := strings.Fields(cmd)
				if len(fields) != 4 || fields[1] != "2" || fields[2] != "low" || fields[3] != "near=true" {
					t.Fatalf("repair command=%q, want '<sid> 2 low near=true'", cmd)
				}
				sid := fields[0]
				req2 := translate.Request{
					ThinkingLevel: tc.level,
					Contents: []*genai.Content{
						req1.Contents[0],
						{Role: genai.RoleModel, Parts: turn1Parts},
						{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
							ID: turn1Parts[0].FunctionCall.ID, Name: "Bash", Response: map[string]any{"output": "ok"},
						}}}},
					},
				}
				var turn2Text string
				if stream {
					for _, ch := range collectStream(t, a, req2) {
						for _, p := range ch.Candidates[0].Content.Parts {
							turn2Text += p.Text
						}
					}
				} else {
					resp2, err := a.Generate(context.Background(), req2)
					if err != nil {
						t.Fatal(err)
					}
					turn2Text = generatedText(t, resp2)
				}
				want2 := sid + " 3 " + tc.wantNext
				if turn2Text != want2 {
					t.Fatalf("turn2=%q, want %q (reused session with restored thought level)", turn2Text, want2)
				}
			})
		}
	}
}

func TestACPStreamDropsSessionWhenRepairedAnswerOmitsStreamedText(t *testing.T) {
	a := newFakeACP(t, "text-tool-malformed-drop-text")
	req1 := textRequest("hi")
	var streamed strings.Builder
	var call *genai.FunctionCall
	for _, ch := range collectStream(t, a, req1) {
		for _, p := range ch.Candidates[0].Content.Parts {
			streamed.WriteString(p.Text)
			if p.FunctionCall != nil {
				call = p.FunctionCall
			}
		}
	}
	if streamed.String() != "Running it." || call == nil {
		t.Fatalf("streamed=%q call=%#v", streamed.String(), call)
	}
	sid1 := strings.Fields(call.Args["command"].(string))[0]
	// Claude Code echoes both the streamed text and the tool call; the session must NOT be reused.
	req2 := translate.Request{
		Contents: []*genai.Content{
			req1.Contents[0],
			{Role: genai.RoleModel, Parts: []*genai.Part{{Text: streamed.String()}, {FunctionCall: call}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
				ID: call.ID, Name: "Bash", Response: map[string]any{"output": "ok"},
			}}}},
		},
	}
	resp2, err := a.Generate(context.Background(), req2)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh session starts with prompt 1, which in this fake mode triggers a malformed tool call and repairs at prompt 2 on a NEW session ID. Generate delivers what Stream would: the text sent before the repair, then the call.
	var call2 *genai.FunctionCall
	for _, part := range resp2.Candidates[0].Content.Parts {
		if part.FunctionCall != nil {
			call2 = part.FunctionCall
		}
	}
	if call2 == nil {
		t.Fatalf("turn2 parts=%#v", resp2.Candidates[0].Content.Parts)
	}
	sid2 := strings.Fields(call2.Args["command"].(string))[0]
	if sid2 == sid1 {
		t.Fatalf("session %s was reused despite omitted streamed text", sid1)
	}
}

func TestACPClosesSessionAfterTwoConsecutiveRepairs(t *testing.T) {
	a := newFakeACP(t, "tool-malformed-reuse")
	req1 := textRequest("hi")
	resp1, err := a.Generate(context.Background(), req1)
	if err != nil {
		t.Fatal(err)
	}
	call1 := resp1.Candidates[0].Content.Parts[0].FunctionCall
	sid1 := strings.Fields(call1.Args["command"].(string))[0]

	// Turn 2 triggers a second consecutive repair on the reused session.
	req2 := translate.Request{
		Contents: []*genai.Content{
			req1.Contents[0],
			{Role: genai.RoleModel, Parts: resp1.Candidates[0].Content.Parts},
			{Role: genai.RoleUser, Parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{ID: call1.ID, Name: "Bash", Response: map[string]any{"output": "trigger-malformed"}}},
			}},
		},
	}
	resp2, err := a.Generate(context.Background(), req2)
	if err != nil {
		t.Fatal(err)
	}
	call2 := resp2.Candidates[0].Content.Parts[0].FunctionCall
	fields2 := strings.Fields(call2.Args["command"].(string))
	if fields2[0] != sid1 || fields2[1] != "4" {
		t.Fatalf("turn2=%v, want reused session %s at prompt 4", fields2, sid1)
	}

	// Turn 3 must NOT reuse sid1 because consecutiveRepairs reached 2.
	req3 := translate.Request{
		Contents: append(slices.Clone(req2.Contents),
			&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
			&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{ID: call2.ID, Name: "Bash", Response: map[string]any{"output": "clean"}}},
			}},
		),
	}
	resp3, err := a.Generate(context.Background(), req3)
	if err != nil {
		t.Fatal(err)
	}
	call3 := resp3.Candidates[0].Content.Parts[0].FunctionCall
	sid3 := strings.Fields(call3.Args["command"].(string))[0]
	if sid3 == sid1 {
		t.Fatalf("session %s was reused after 2 consecutive repairs", sid1)
	}
}

func TestIsPlainProseNoEnvelope(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"plain prose", "Here is the answer.", true},
		{"prose with normal json map", `Step 1: use {"a": 1} as the payload.`, true},
		{"multiline prose", "Summary:\n- first item\n- second item", true},
		{"empty", "", false},
		{"whitespace", "   \n\t  ", false},
		{"fenced json", "```json\n{\"text\":\"hi\"}\n```", false},
		{"fenced non-json", "```\nhello\n```", false},
		{"leading brace broken", `{broken`, false},
		{"leading brace json", `{"text":"hi"}`, false},
		{"leading bracket", `[{"name":"Read","input":{}}]`, false},
		{"leading quote", `"hello"`, false},
		{"prose plus fenced tool call", "Let me check.\n```json\n{\"tool_use\":{\"name\":\"Read\",\"input\":{\"file_path\":\"a.go\"}}}\n```", false},
		{"prose plus tool call plus trailing prose", `Checking now. {"tool_use":{"name":"Read","input":{"file_path":"a.go"}}} Done.`, false},
		{"prose plus malformed tool call", `Checking now. {"tool_use":{"name":"Bash","input":{"command":"echo "hi""}}}`, false},
		{"prose plus unoffered tool call", `Checking now. {"tool_use":{"name":"Grep","input":{"pattern":"x"}}}`, false},
		{"prose plus tool_uses", `Checking now. {"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}}]}`, false},
		{"prose plus leaked text envelope", `Checking now. {"text":"Hello"}`, false},
		{"prose plus spaced leaked text envelope", `Checking now. { "text" : "Hello" }`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPlainProseNoEnvelope(tc.raw); got != tc.want {
				t.Fatalf("isPlainProseNoEnvelope(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestClassifyNoEnvelope(t *testing.T) {
	cases := []struct {
		raw      string
		wantOK   bool
		wantKind string
	}{
		{"", false, "empty"},
		{"```json\n{\"text\":\"hi\"}\n```", false, "starts_with_fence"},
		{"``json\n{broken", false, "starts_with_backtick"},
		{"`unclosed backtick", false, "starts_with_backtick"},
		{"`{\"text\":\"hi\"}`", false, "starts_with_backtick"},
		{"`[{\"name\":\"Read\"}]`", false, "starts_with_backtick"},
		{"`acp_session.go` was updated.", true, "plain_prose"},
		{"`acp_session.go` {" + `"tool_use":{"name":"Read","input":{}}}`, false, "embedded_envelope"},
		{`{broken`, false, "starts_with_brace"},
		{`[{"name":"Read"}]`, false, "starts_with_bracket"},
		{`"quoted"`, false, "starts_with_quote"},
		{`Done. {"tool_use":{"name":"Read","input":{}}}`, false, "embedded_envelope"},
		{"Plain answer.", true, "plain_prose"},
	}
	for _, tc := range cases {
		ok, kind := classifyNoEnvelope(tc.raw)
		if ok != tc.wantOK || kind != tc.wantKind {
			t.Fatalf("classifyNoEnvelope(%q) = (%v, %q), want (%v, %q)", tc.raw, ok, kind, tc.wantOK, tc.wantKind)
		}
	}
}

func TestACPPlainProseSingleTurnKeepAndCrossCounterCap(t *testing.T) {
	t.Run("single plain prose keeps session and sends reminder then resets", func(t *testing.T) {
		a := newFakeACP(t, "plain-prose-reuse")
		req1 := textRequest("trigger-plain")
		resp1, err := a.Generate(context.Background(), req1)
		if err != nil {
			t.Fatal(err)
		}
		got1 := resp1.Candidates[0].Content.Parts[0].Text
		if got1 != "Here is the plain answer without JSON." {
			t.Fatalf("turn1=%q", got1)
		}

		req2 := translate.Request{
			Contents: append(slices.Clone(req1.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp1.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "normal"}}},
			),
		}
		resp2, err := a.Generate(context.Background(), req2)
		if err != nil {
			t.Fatal(err)
		}
		fields2 := strings.Fields(resp2.Candidates[0].Content.Parts[0].Text)
		if len(fields2) != 3 || fields2[1] != "2" || fields2[2] != "reminder=true" {
			t.Fatalf("turn2=%v, want reused session at prompt 2 with reminder=true", fields2)
		}
		sid1 := fields2[0]

		req3 := translate.Request{
			Contents: append(slices.Clone(req2.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "normal2"}}},
			),
		}
		resp3, err := a.Generate(context.Background(), req3)
		if err != nil {
			t.Fatal(err)
		}
		fields3 := strings.Fields(resp3.Candidates[0].Content.Parts[0].Text)
		if len(fields3) != 3 || fields3[0] != sid1 || fields3[1] != "3" || fields3[2] != "reminder=false" {
			t.Fatalf("turn3=%v, want same session %s at prompt 3 with reminder=false", fields3, sid1)
		}
	})

	t.Run("two consecutive plain prose turns close session", func(t *testing.T) {
		a := newFakeACP(t, "plain-prose-reuse")
		req0 := textRequest("normal")
		resp0, err := a.Generate(context.Background(), req0)
		if err != nil {
			t.Fatal(err)
		}
		sid1 := strings.Fields(resp0.Candidates[0].Content.Parts[0].Text)[0]

		req1 := translate.Request{
			Contents: append(slices.Clone(req0.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp0.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "trigger-plain"}}},
			),
		}
		resp1, err := a.Generate(context.Background(), req1)
		if err != nil {
			t.Fatal(err)
		}

		req2 := translate.Request{
			Contents: append(slices.Clone(req1.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp1.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "trigger-plain"}}},
			),
		}
		resp2, err := a.Generate(context.Background(), req2)
		if err != nil {
			t.Fatal(err)
		}

		req3 := translate.Request{
			Contents: append(slices.Clone(req2.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "normal"}}},
			),
		}
		resp3, err := a.Generate(context.Background(), req3)
		if err != nil {
			t.Fatal(err)
		}
		fields3 := strings.Fields(resp3.Candidates[0].Content.Parts[0].Text)
		if len(fields3) != 3 || fields3[0] == sid1 || fields3[1] != "1" {
			t.Fatalf("turn3=%v, want fresh session (not %s) at prompt 1", fields3, sid1)
		}
	})

	t.Run("plain prose followed by malformed tool rewrite closes session", func(t *testing.T) {
		a := newFakeACP(t, "plain-prose-reuse")
		req0 := textRequest("normal")
		resp0, err := a.Generate(context.Background(), req0)
		if err != nil {
			t.Fatal(err)
		}
		sid1 := strings.Fields(resp0.Candidates[0].Content.Parts[0].Text)[0]

		req1 := translate.Request{
			Contents: append(slices.Clone(req0.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp0.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "trigger-plain"}}},
			),
		}
		resp1, err := a.Generate(context.Background(), req1)
		if err != nil {
			t.Fatal(err)
		}

		req2 := translate.Request{
			Contents: append(slices.Clone(req1.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp1.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "trigger-malformed"}}},
			),
		}
		resp2, err := a.Generate(context.Background(), req2)
		if err != nil {
			t.Fatal(err)
		}
		call2 := resp2.Candidates[0].Content.Parts[0].FunctionCall
		if call2 == nil {
			t.Fatalf("turn2 parts=%#v, want FunctionCall", resp2.Candidates[0].Content.Parts)
		}
		fields2 := strings.Fields(call2.Args["command"].(string))
		if len(fields2) != 2 || fields2[0] != sid1 || fields2[1] != "4" {
			t.Fatalf("turn2=%v, want repaired call on %s at prompt 4", fields2, sid1)
		}

		req3 := translate.Request{
			Contents: append(slices.Clone(req2.Contents),
				&genai.Content{Role: genai.RoleModel, Parts: resp2.Candidates[0].Content.Parts},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{ID: call2.ID, Name: "Bash", Response: map[string]any{"output": "ok"}}},
				}},
			),
		}
		resp3, err := a.Generate(context.Background(), req3)
		if err != nil {
			t.Fatal(err)
		}
		fields3 := strings.Fields(resp3.Candidates[0].Content.Parts[0].Text)
		if len(fields3) != 3 || fields3[0] == sid1 || fields3[1] != "1" {
			t.Fatalf("turn3=%v, want fresh session (not %s) at prompt 1 after plain+rewrite", fields3, sid1)
		}
	})
}

func TestPromptTextRunesMatchesACPPrompt(t *testing.T) {
	cases := []struct {
		name string
		req  translate.Request
	}{
		{"empty", translate.Request{}},
		{"empty system parts only", translate.Request{
			Config: &genai.GenerateContentConfig{
				SystemInstruction: &genai.Content{Parts: []*genai.Part{nil, {Text: ""}}},
			},
		}},
		{"system tools and rich history", translate.Request{
			Config: &genai.GenerateContentConfig{
				SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: "System prompt 中文 🚀"}, {Text: "Second line"}}},
				Tools: []*genai.Tool{{
					FunctionDeclarations: []*genai.FunctionDeclaration{{
						Name:        "Read",
						Description: "Read a file with <tags> & quotes \"ok\"",
					}},
				}},
			},
			Contents: []*genai.Content{
				{Role: genai.RoleUser, Parts: []*genai.Part{
					nil,
					{Text: "Hello 中文 🚀 <tag>&\"quote\"  \x00\x07\n\t" + string([]byte{0xff, 0xfe, 'a'})},
					{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
				}},
				{Role: genai.RoleModel, Parts: []*genai.Part{
					{Thought: true, Text: "thinking 中文"},
					{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "NoArgs", Args: nil}},
					{FunctionCall: &genai.FunctionCall{ID: "c2", Name: "EmptyArgs", Args: map[string]any{}}},
					{FunctionCall: &genai.FunctionCall{ID: "c3", Name: "Edit", Args: map[string]any{
						"str":    "line1\n<>&  \x01\"\\中文🚀" + string([]byte{0xff}),
						"bTrue":  true,
						"bFalse": false,
						"nilVal": nil,
						"zero":   0.0,
						"intF":   42.0,
						"tiny":   1e-7,
						"huge":   1e22,
						"neg":    -3.14159,
						"int":    int(-17),
						"int64":  int64(1234567890123),
						"uint64": uint64(42),
						"num":    json.Number("98765.4321"),
						"slice":  []any{1.0, "two", nil, map[string]any{"k": "v"}},
						"nested": map[string]any{"empty": []any{}, "sub": map[string]any{}},
					}}},
				}},
				{Role: genai.RoleUser, Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{
						ID:       "c3",
						Name:     "Edit",
						Response: map[string]any{"output": "ok <done>", "lines": []any{1, 2, 3}},
						Parts: []*genai.FunctionResponsePart{
							nil,
							{InlineData: &genai.FunctionResponseBlob{MIMEType: "application/pdf", Data: []byte{4, 5}}},
						},
					}},
				}},
			},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt, _ := acpPrompt(tc.req, false)
			want := len([]rune(prompt))
			got := promptTextRunes(tc.req)
			if got != want {
				t.Fatalf("promptTextRunes = %d, want %d", got, want)
			}
		})
	}

	// Without Config.Tools, promptTextRunes must do zero heap allocations.
	noToolsReq := cases[2].req
	noToolsReq.Config = &genai.GenerateContentConfig{SystemInstruction: cases[2].req.Config.SystemInstruction}
	allocs := testing.AllocsPerRun(100, func() {
		if promptTextRunes(noToolsReq) <= 0 {
			t.Fatal("unexpected non-positive rune count")
		}
	})
	if allocs != 0 {
		t.Fatalf("promptTextRunes allocs = %v, want 0", allocs)
	}
}

func TestParseAnswerExtraBraceAndStrictKeyGuard(t *testing.T) {
	t.Run("name-first extra brace repaired locally", func(t *testing.T) {
		raw := `{"tool_uses":[{"name":"Read","input":{"file_path":"a.go"}}}]}`
		parts, detail, err := parseAnswerDetail(raw)
		if err != nil {
			t.Fatalf("parseAnswerDetail err = %v", err)
		}
		if !detail.exact || detail.repairedTail != "extra_brace" {
			t.Fatalf("detail = %+v, want exact=true repairedTail=extra_brace", detail)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Read" || parts[0].FunctionCall.Args["file_path"] != "a.go" {
			t.Fatalf("parts = %#v", parts)
		}
	})

	t.Run("input-first extra brace repaired locally", func(t *testing.T) {
		raw := `{"tool_uses":[{"input":{"file_path":"a.go"},"name":"Read"}}]}`
		parts, detail, err := parseAnswerDetail(raw)
		if err != nil {
			t.Fatalf("parseAnswerDetail err = %v", err)
		}
		if !detail.exact || detail.repairedTail != "extra_brace" {
			t.Fatalf("detail = %+v, want exact=true repairedTail=extra_brace", detail)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Read" {
			t.Fatalf("parts = %#v", parts)
		}
	})

	t.Run("missing brace on nested object input is not shadowed by extra brace", func(t *testing.T) {
		raw := `{"tool_uses":[{"name":"Tool","input":{"nested":{"k":"v"}}]}`
		parts, detail, err := parseAnswerDetail(raw)
		if err != nil {
			t.Fatalf("parseAnswerDetail err = %v", err)
		}
		if !detail.exact || detail.repairedTail != "missing_brace" {
			t.Fatalf("detail = %+v, want exact=true repairedTail=missing_brace", detail)
		}
		if len(parts) != 1 || parts[0].FunctionCall == nil || parts[0].FunctionCall.Name != "Tool" {
			t.Fatalf("parts = %#v", parts)
		}
	})

	// Adversarial negative controls: unescaped quotes that close input early and smuggle unknown/duplicate keys MUST be rejected so schema/quote repair handles them instead of silently truncating input.
	adversarial := []struct {
		name string
		raw  string
	}{
		{"unknown key in tool call", `{"tool_uses":[{"name":"Write","input":{"file_path":"a.go","content":"a"},"x":"b"}}]}`},
		{"duplicate name key in tool call", `{"tool_uses":[{"name":"Write","input":{"file_path":"a.go","content":"a"},"name":"Write"}}]}`},
		{"duplicate input key in tool call", `{"tool_uses":[{"name":"Write","input":{"file_path":"a.go","content":"a"},"input":{"file_path":"a.go","content":"b"}}}]}`},
		{"unknown top-level key on missing outer brace", `{"tool_uses":[{"name":"Write","input":{"file_path":"a.go","content":"a"}}],"extra":"bad"`},
	}
	for _, tc := range adversarial {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseAnswerDetail(tc.raw)
			var malformed *malformedToolUseError
			if !errors.As(err, &malformed) {
				t.Fatalf("parseAnswerDetail(%s) err = %v, want *malformedToolUseError (must reject unknown/duplicate keys)", tc.name, err)
			}
		})
	}
}

func TestTailFixReminderForKindsAndSingleCanonicalPromptShape(t *testing.T) {
	for _, prompt := range []struct {
		name string
		text string
	}{
		{"acpAnswerInstructions", acpAnswerInstructions},
		{"acpToolUseRepair", acpToolUseRepair},
		{"acpProseToolUseRepair", acpProseToolUseRepair},
	} {
		if strings.Contains(prompt.text, `"tool_use":`) {
			t.Fatalf("%s must teach only canonical tool_uses array, got: %s", prompt.name, prompt.text)
		}
		if !strings.Contains(prompt.text, `"tool_uses":[`) {
			t.Fatalf("%s missing canonical tool_uses array example: %s", prompt.name, prompt.text)
		}
	}
	if got := tailFixReminderFor(""); got != "" {
		t.Fatalf("tailFixReminderFor(\"\") = %q, want empty", got)
	}
	if got := tailFixReminderFor("extra_bracket"); got != acpExtraBracketTailFixReminder {
		t.Fatalf("extra_bracket reminder = %q, want targeted extra_bracket reminder", got)
	}
	for _, k := range []string{"extra_brace", "extra_closing"} {
		if got := tailFixReminderFor(k); got != acpExtraClosingTailFixReminder {
			t.Fatalf("%s reminder = %q, want extra_closing reminder", k, got)
		}
	}
	for _, k := range []string{"missing_outer_brace", "missing_bracket", "missing_brace"} {
		if got := tailFixReminderFor(k); got != acpTailFixReminder {
			t.Fatalf("%s reminder = %q, want missing-closing reminder", k, got)
		}
	}
}
