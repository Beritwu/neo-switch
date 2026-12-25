package provider

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// Escaping stray quotes by the tool's parameters.
//
// A model writing a long document into a tool call by hand leaves some of its double quotes unescaped: a 100 KB design document holds 38-226 of them, and on 2026-12-02 every one of 27 malformed tool calls in a 2.5-hour loop failed this way ("invalid character X after object key:value pair"). Asking a model which quotes are literal costs a call per cluster (tagged-quote repair stops after 6), and asking for the whole call again costs as long as writing it.
//
// The tool's input schema settles it without a model. Where a string value ends is known from what follows it: the next parameter of the tool that has not appeared yet (`", "replace_all":`), or, for the last parameter, the end of the envelope. Every unescaped quote between a value's opening quote and that end is text, so it is escaped. The result is used only when that end is unambiguous and the repaired call has exactly the parameters the schema allows, its required ones, and values of the declared types; otherwise the existing repairs run.

// toolShape is what a tool's input schema says about its top-level parameters.
type toolShape struct {
	// types maps each parameter to its JSON Schema type, "" when the schema names none.
	types    map[string]string
	required []string
}

// answerToolShapes are the shapes of the tools the model may call in this request.
func answerToolShapes(req translate.Request) map[string]toolShape {
	names := answerToolNames(req)
	if len(names) == 0 {
		return nil
	}
	shapes := make(map[string]toolShape)
	for _, tool := range req.Config.Tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl == nil {
				continue
			}
			if _, ok := names[decl.Name]; !ok {
				continue
			}
			schema, _ := decl.ParametersJsonSchema.(map[string]any)
			properties, _ := schema["properties"].(map[string]any)
			if len(properties) == 0 {
				continue
			}
			shape := toolShape{types: make(map[string]string, len(properties))}
			for name, property := range properties {
				kind, _ := property.(map[string]any)["type"].(string)
				shape.types[name] = kind
			}
			for _, name := range jsonStringList(schema["required"]) {
				shape.required = append(shape.required, name)
			}
			shapes[decl.Name] = shape
		}
	}
	return shapes
}

func jsonStringList(value any) []string {
	items, _ := value.([]any)
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

var (
	// schemaEnvelopeHead matches the start of an envelope with a tool_use or tool_uses field; group 1 captures an optional leading text field (which must be a valid JSON string).
	schemaEnvelopeHead = regexp.MustCompile(`^\{\s*("text"\s*:\s*"(?:[^"\\]|\\.)*"\s*,\s*)?"tool_uses?"\s*:\s*`)
	// schemaTrailingTextTail matches a trailing ,"text":"..." field at the end of an envelope when no leading text was present.
	schemaTrailingTextTail = regexp.MustCompile(`(,\s*"text"\s*:\s*"(?:[^"\\]|\\.)*")\s*\}\s*$`)
	// schemaCallHead matches a name-first tool call object up to the opening brace of its input.
	schemaCallHead = regexp.MustCompile(`^\{\s*"name"\s*:\s*"([^"\\]+)"\s*,\s*"input"\s*:\s*\{`)
	// schemaInputFirstHead matches an input-first tool call object up to the opening brace of its input.
	schemaInputFirstHead = regexp.MustCompile(`^\{\s*"input"\s*:\s*\{`)
	// schemaToolUseTail closes an unanchored name-first single tool_use/tool_uses object. Extra trailing braces are not stripped here because without a structural anchor after input, a missing closing quote before `}}}` is indistinguishable from an extra `}`.
	schemaToolUseTail = regexp.MustCompile(`(\}\s*\}\s*\})\s*$`)
	// schemaToolUseExtraBracketTail closes a name-first single tool_use/tool_uses object that slipped one stray `]` before the final `}` (`}}]}` -> `}}}`), with no extra braces allowed so single-error missing quotes before `}}}]}` stay rejected.
	schemaToolUseExtraBracketTail = regexp.MustCompile(`(\}\s*\})\s*\]\s*(\})\s*$`)
	// schemaToolUsesArrayTail closes a name-first single-element tool_uses array, optionally stripping a stray `]}` or 1-2 stray closing braces after the anchored `]}`.
	schemaToolUsesArrayTail = regexp.MustCompile(`(\}\s*\}\s*\]\s*\})\s*(?:\]\s*\}|\}{0,2})\s*$`)
	// schemaToolUsesArrayExactTail closes a name-first tool_uses array without extra-brace stripping (used with trailing text or multi-call batches).
	schemaToolUsesArrayExactTail = regexp.MustCompile(`(\}\s*\}\s*\]\s*\})\s*$`)
	// schemaToolUsesArrayMissingOuterBraceTail matches a name-first single-element tool_uses array that omitted its final outer `}` on end_turn without an unclosed fence.
	schemaToolUsesArrayMissingOuterBraceTail = regexp.MustCompile(`(\}\s*\}\s*\])\s*$`)
	// schemaInputFirstObjTail closes an input-first single tool_use/tool_uses object, capturing the clean tail and tool name while optionally stripping a stray `]}` or 1-2 stray closing braces.
	schemaInputFirstObjTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\})\s*(?:\]\s*\}|\}{0,2})\s*$`)
	// schemaInputFirstObjExtraBracketTail closes an input-first single tool_use/tool_uses object with a single stray `]` before the final `}` (`,"name":"..." }]}` -> `,"name":"..." }}`).
	schemaInputFirstObjExtraBracketTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\})\s*\]\s*(\})\s*$`)
	// schemaInputFirstObjExactTail closes an input-first single tool_use/tool_uses object without extra-brace stripping.
	schemaInputFirstObjExactTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\})\s*$`)
	// schemaInputFirstObjMissingOuterBraceTail matches an anchored input-first single tool_use/tool_uses object that omitted its final outer `}` on end_turn without an unclosed fence.
	schemaInputFirstObjMissingOuterBraceTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\})\s*$`)
	// schemaInputFirstArrayTail closes an input-first single-element tool_uses array, capturing the clean tail and tool name while optionally stripping a stray `]}` or 1-2 stray closing braces.
	schemaInputFirstArrayTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\]\s*\})\s*(?:\]\s*\}|\}{0,2})\s*$`)
	// schemaInputFirstArrayExactTail closes an input-first tool_uses array without extra-brace stripping.
	schemaInputFirstArrayExactTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\]\s*\})\s*$`)
	// schemaInputFirstArrayMissingOuterBraceTail matches an anchored input-first single-element tool_uses array that omitted its final outer `}` on end_turn without an unclosed fence.
	schemaInputFirstArrayMissingOuterBraceTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\])\s*$`)
	// schemaElemNameFirstTail closes one name-first element inside a multi-call tool_uses array.
	schemaElemNameFirstTail = regexp.MustCompile(`(\}\s*\})\s*$`)
	// schemaElemInputFirstTail closes one input-first element inside a multi-call tool_uses array, capturing the clean tail and tool name.
	schemaElemInputFirstTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\})\s*$`)
	// schemaElemInputFirstMissingBraceTail matches the anchored input-first last Edit element inside a multi-Edit tool_uses array that omitted its closing `}` before `]}` (`},"name":"Edit"]}`). Restricted to anchored input-first Edit so unanchored name-first `}]}` can never steal a closing brace from string content.
	schemaElemInputFirstMissingBraceTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"Edit")\s*$`)
	// schemaArrayCloseTail closes the outer array and envelope without extra-brace stripping (used when trailing text is present).
	schemaArrayCloseTail = regexp.MustCompile(`(\]\s*\})\s*$`)
	// schemaMultiArrayCloseTail closes a multi-Edit outer array and envelope, optionally stripping a stray `]}` or 1-2 stray closing braces after the anchored `]}` (capturing the stray suffix in group 2 so callers know whether punctuation was actually stripped).
	schemaMultiArrayCloseTail = regexp.MustCompile(`(\]\s*\})\s*(\]\s*\}|\}{1,2})?\s*$`)
	// schemaMultiArrayMissingOuterBraceTail matches a multi-call tool_uses array that closed with `]` but omitted its final outer `}` on end_turn without an unclosed fence (each element must still close cleanly; never combined with missing-brace element repair).
	schemaMultiArrayMissingOuterBraceTail = regexp.MustCompile(`(\]\s*)$`)
	// schemaMultiEditMissingBracketTail closes a multi-Edit tool_uses array whose last element is anchored input-first (`,"name":"Edit"}}`) and omitted the closing `]` before the final `}`.
	schemaMultiEditMissingBracketTail = regexp.MustCompile(`\}\s*,\s*"name"\s*:\s*"Edit"\s*\}\s*(\})\s*$`)
	// schemaToolNameField extracts tool names from malformed envelopes for bounded, allowlist-filtered diagnostics.
	schemaToolNameField = regexp.MustCompile(`"name"\s*:\s*"([^"\\]+)"`)

	// schemaNextCall detects another call object inside a tool_uses array (or unescaped embedded call JSON) without filtering by known schemas, so a multi-call array is never swallowed into one call and a single Write embedding call JSON is never split.
	schemaNextCall = regexp.MustCompile(`\}\s*,\s*\{\s*"(?:name|input)"\s*:`)
	// schemaNextEnvelope detects a second top-level envelope so concatenated envelopes are never merged into the first call's string argument.
	schemaNextEnvelope = regexp.MustCompile(`\}\s*\{\s*"(?:tool_uses?|text)"\s*:`)
	// schemaKey is a parameter name and its colon.
	schemaKey = regexp.MustCompile(`^"([^"\\]+)"\s*:\s*`)
)

// schemaTailShape summarizes the structural punctuation at the end of rawAnswer without leaking any user or document text.
func schemaTailShape(rawAnswer string) string {
	clean := strings.TrimSpace(stripCodeFence(rawAnswer))
	if clean == "" {
		return ""
	}
	var runes []rune
	for _, r := range clean {
		if !unicode.IsSpace(r) {
			runes = append(runes, r)
		}
	}
	if len(runes) > 12 {
		runes = runes[len(runes)-12:]
	}
	var out strings.Builder
	lastX := false
	for _, r := range runes {
		switch r {
		case '{', '}', '[', ']', '"', ',', ':':
			out.WriteRune(r)
			lastX = false
		default:
			if !lastX {
				out.WriteByte('X')
				lastX = true
			}
		}
	}
	return out.String()
}

// detectedOfferedToolNames returns the deduplicated offered tool names referenced by "name":"..." fields in rawAnswer (capped at 8), so diagnostics never leak arbitrary prompt or document text.
func detectedOfferedToolNames(rawAnswer string, allowed map[string]struct{}) []string {
	if len(allowed) == 0 {
		return nil
	}
	const maxTools = 8
	clean := stripCodeFence(rawAnswer)
	var found []string
	seen := make(map[string]struct{}, maxTools)
	for _, m := range schemaToolNameField.FindAllStringSubmatchIndex(clean, -1) {
		if !isUnescapedQuote(clean, m[0]) {
			continue
		}
		name := clean[m[2]:m[3]]
		if _, ok := allowed[name]; !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		found = append(found, name)
		if len(found) == maxTools {
			break
		}
	}
	return found
}

// hasUnescapedMatch reports whether pat matches in s at a position whose first double quote is unescaped in s.
func hasUnescapedMatch(s string, pat *regexp.Regexp) bool {
	for _, match := range pat.FindAllStringIndex(s, -1) {
		rel := strings.IndexByte(s[match[0]:match[1]], '"')
		if rel >= 0 && isUnescapedQuote(s, match[0]+rel) {
			return true
		}
	}
	return false
}

// escapeStrayQuotesBySchema returns rawAnswer with the stray quotes in its tool call(s) escaped (accepting "tool_use":{...}, "tool_uses":{...}, single-element "tool_uses":[{...}], or homogeneous multi-Edit "tool_uses":[{...},...], with either "name" or "input" first and optional leading or trailing "text"), and how many it escaped. ok is false, with the reason, when the answer is not one such call or the ends of its values are not certain.
func escapeStrayQuotesBySchema(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape) (patched string, escaped int, reason string, ok bool) {
	patched, escaped, reason, _, ok = escapeStrayQuotesBySchemaDetail(rawAnswer, malformed, shapes)
	return patched, escaped, reason, ok
}

// multiToolRepairCandidate is a schema-validated repair of a heterogeneous multi-call tool_uses array awaiting fast-model boundary verification (so a single Write/Edit string containing a fake call separator can never escalate into extra tool calls deterministically).
type multiToolRepairCandidate struct {
	patched      string
	escaped      int
	calls        int
	tailRepaired bool
	tailFixed    string
	clean        string
	splitOffsets []int
}

// planMultiToolSchemaRepair produces a schema-validated candidate for a heterogeneous multi-call tool_uses array along with the byte offsets (in clean) of every call separator comma that must be confirmed by an isolated boundary verifier before execution.
func planMultiToolSchemaRepair(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape, allowedNames map[string]struct{}) (multiToolRepairCandidate, bool) {
	return planMultiToolSchemaRepairWithOptions(rawAnswer, malformed, shapes, allowedNames, false)
}

// planMultiToolSchemaRepairWithOptions is planMultiToolSchemaRepair with optional missing-outer-brace recovery for anchored tool_uses arrays on end_turn without an unclosed code fence.
func planMultiToolSchemaRepairWithOptions(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape, allowedNames map[string]struct{}, allowMissingOuterBrace bool) (multiToolRepairCandidate, bool) {
	if malformed == nil || malformed.afterProse || errors.Is(malformed.cause, io.ErrUnexpectedEOF) {
		return multiToolRepairCandidate{}, false
	}
	clean := strings.TrimSpace(stripCodeFence(rawAnswer))
	envHead := schemaEnvelopeHead.FindStringSubmatchIndex(clean)
	if envHead == nil {
		return multiToolRepairCandidate{}, false
	}
	hasLeadingText := envHead[2] >= 0
	work := clean
	trailingText := ""
	if !hasLeadingText {
		if tailText := schemaTrailingTextTail.FindStringSubmatchIndex(clean); tailText != nil && tailText[0] >= envHead[1] {
			trailingText = clean[tailText[2]:tailText[3]]
			work = clean[:tailText[0]] + "}"
		}
	}
	arrayOpen := envHead[1]
	if arrayOpen >= len(work) || work[arrayOpen] != '[' {
		return multiToolRepairCandidate{}, false
	}
	if hasUnescapedMatch(work[arrayOpen+1:], schemaNextEnvelope) || !hasUnescapedMatch(work[arrayOpen+1:], schemaNextCall) {
		return multiToolRepairCandidate{}, false
	}
	patched, escaped, calls, tailRepaired, tailFixed, splitOffsets, _, ok := repairMultiCallArray(work, arrayOpen, trailingText, shapes, allowedNames, false, allowMissingOuterBrace)
	if !ok {
		return multiToolRepairCandidate{}, false
	}
	return multiToolRepairCandidate{
		patched:      patched,
		escaped:      escaped,
		calls:        calls,
		tailRepaired: tailRepaired,
		tailFixed:    tailFixed,
		clean:        clean,
		splitOffsets: splitOffsets,
	}, true
}

// escapeStrayQuotesBySchemaDetail is escapeStrayQuotesBySchema plus a static sub-reason when a multi-call tool_uses batch is rejected by repairMultiEditArray.
func escapeStrayQuotesBySchemaDetail(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape) (patched string, escaped int, reason, multiReason string, ok bool) {
	patched, escaped, reason, multiReason, _, ok = escapeStrayQuotesBySchemaWithOptions(rawAnswer, malformed, shapes, false)
	return patched, escaped, reason, multiReason, ok
}

// escapeStrayQuotesBySchemaWithOptions is escapeStrayQuotesBySchemaDetail with optional missing-outer-brace recovery on anchored tails (never unanchored name-first tool_use:{...}) for end_turn answers without an unclosed code fence, returning tailFixed when structural tail punctuation was repaired.
func escapeStrayQuotesBySchemaWithOptions(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape, allowMissingOuterBrace bool) (patched string, escaped int, reason, multiReason, tailFixed string, ok bool) {
	if malformed == nil || malformed.afterProse || errors.Is(malformed.cause, io.ErrUnexpectedEOF) {
		return "", 0, "not a complete tool call", "", "", false
	}
	clean := strings.TrimSpace(stripCodeFence(rawAnswer))
	envHead := schemaEnvelopeHead.FindStringSubmatchIndex(clean)
	if envHead == nil {
		return "", 0, "envelope head mismatch", "", "", false
	}
	hasLeadingText := envHead[2] >= 0
	work := clean
	trailingText := ""
	if !hasLeadingText {
		if tailText := schemaTrailingTextTail.FindStringSubmatchIndex(clean); tailText != nil && tailText[0] >= envHead[1] {
			trailingText = clean[tailText[2]:tailText[3]]
			work = clean[:tailText[0]] + "}"
		}
	}
	callStart := envHead[1]
	inArray := false
	arrayOpen := -1
	if callStart < len(work) && work[callStart] == '[' {
		inArray = true
		arrayOpen = callStart
		callStart++
		for callStart < len(work) && unicode.IsSpace(rune(work[callStart])) {
			callStart++
		}
	}
	var name string
	var bodyStart int
	var body, cleanTail string
	if inArray {
		if hasUnescapedMatch(work[arrayOpen+1:], schemaNextEnvelope) {
			return "", 0, "multiple envelopes", "", "", false
		}
		if hasUnescapedMatch(work[arrayOpen+1:], schemaNextCall) {
			if patched, escaped, multiTailFixed, subReason, ok := repairMultiEditArrayWithOptions(work, arrayOpen, trailingText, shapes, allowMissingOuterBrace); ok {
				return patched, escaped, "", "", multiTailFixed, true
			} else {
				return "", 0, "multiple tool calls in tool_uses", subReason, "", false
			}
		}
	}
	if callHead := schemaCallHead.FindStringSubmatchIndex(work[callStart:]); callHead != nil {
		name = work[callStart+callHead[2] : callStart+callHead[3]]
		bodyStart = callStart + callHead[1]
		tailPat := schemaToolUseTail
		if inArray {
			if trailingText != "" {
				tailPat = schemaToolUsesArrayExactTail
			} else {
				tailPat = schemaToolUsesArrayTail
			}
		}
		if tail := tailPat.FindStringSubmatchIndex(work[bodyStart:]); tail != nil {
			body = work[bodyStart : bodyStart+tail[0]]
			cleanTail = work[bodyStart+tail[2] : bodyStart+tail[3]]
		} else if inArray && allowMissingOuterBrace && trailingText == "" {
			mo := schemaToolUsesArrayMissingOuterBraceTail.FindStringSubmatchIndex(work[bodyStart:])
			if mo == nil {
				return "", 0, "envelope tail mismatch", "", "", false
			}
			body = work[bodyStart : bodyStart+mo[0]]
			cleanTail = work[bodyStart+mo[2]:bodyStart+mo[3]] + "}"
			tailFixed = "missing_outer_brace"
		} else if !inArray && trailingText == "" {
			extra := schemaToolUseExtraBracketTail.FindStringSubmatchIndex(work[bodyStart:])
			if extra == nil {
				return "", 0, "envelope tail mismatch", "", "", false
			}
			body = work[bodyStart : bodyStart+extra[0]]
			cleanTail = work[bodyStart+extra[2]:bodyStart+extra[3]] + work[bodyStart+extra[4]:bodyStart+extra[5]]
			tailFixed = "extra_bracket"
		} else {
			return "", 0, "envelope tail mismatch", "", "", false
		}
	} else if inputHead := schemaInputFirstHead.FindStringIndex(work[callStart:]); inputHead != nil {
		bodyStart = callStart + inputHead[1]
		tailPat := schemaInputFirstObjTail
		if trailingText != "" {
			tailPat = schemaInputFirstObjExactTail
		}
		if inArray {
			if trailingText != "" {
				tailPat = schemaInputFirstArrayExactTail
			} else {
				tailPat = schemaInputFirstArrayTail
			}
		}
		if tail := tailPat.FindStringSubmatchIndex(work[bodyStart:]); tail != nil {
			name = work[bodyStart+tail[4] : bodyStart+tail[5]]
			body = work[bodyStart : bodyStart+tail[0]]
			cleanTail = work[bodyStart+tail[2] : bodyStart+tail[3]]
		} else if inArray && allowMissingOuterBrace && trailingText == "" {
			mo := schemaInputFirstArrayMissingOuterBraceTail.FindStringSubmatchIndex(work[bodyStart:])
			if mo == nil {
				return "", 0, "envelope tail mismatch", "", "", false
			}
			name = work[bodyStart+mo[4] : bodyStart+mo[5]]
			body = work[bodyStart : bodyStart+mo[0]]
			cleanTail = work[bodyStart+mo[2]:bodyStart+mo[3]] + "}"
			tailFixed = "missing_outer_brace"
		} else if !inArray && trailingText == "" {
			if extra := schemaInputFirstObjExtraBracketTail.FindStringSubmatchIndex(work[bodyStart:]); extra != nil {
				name = work[bodyStart+extra[4] : bodyStart+extra[5]]
				body = work[bodyStart : bodyStart+extra[0]]
				cleanTail = work[bodyStart+extra[2]:bodyStart+extra[3]] + work[bodyStart+extra[6]:bodyStart+extra[7]]
				tailFixed = "extra_bracket"
			} else if allowMissingOuterBrace {
				mo := schemaInputFirstObjMissingOuterBraceTail.FindStringSubmatchIndex(work[bodyStart:])
				if mo == nil {
					return "", 0, "envelope tail mismatch", "", "", false
				}
				name = work[bodyStart+mo[4] : bodyStart+mo[5]]
				body = work[bodyStart : bodyStart+mo[0]]
				cleanTail = work[bodyStart+mo[2]:bodyStart+mo[3]] + "}"
				tailFixed = "missing_outer_brace"
			} else {
				return "", 0, "envelope tail mismatch", "", "", false
			}
		} else {
			return "", 0, "envelope tail mismatch", "", "", false
		}
	} else {
		return "", 0, "call head mismatch", "", "", false
	}
	if hasUnescapedMatch(body, schemaNextEnvelope) {
		return "", 0, "multiple envelopes", "", "", false
	}
	shape, known := shapes[name]
	if !known {
		return "", 0, "tool has no parameter schema", "", "", false
	}
	repairedBody, seen, escaped, reason := repairInputBody(body, shape)
	if reason != "" {
		return "", 0, reason, "", "", false
	}
	if escaped == 0 {
		return "", 0, "no stray quote found", "", "", false
	}
	var out strings.Builder
	out.WriteString(work[:bodyStart])
	out.WriteString(repairedBody)
	if trailingText != "" {
		// cleanTail ends with the outer envelope's '}'; splice trailingText right before it.
		out.WriteString(cleanTail[:len(cleanTail)-1])
		out.WriteString(trailingText)
		out.WriteByte('}')
	} else {
		out.WriteString(cleanTail)
	}
	patched = out.String()
	if reason := checkRepairedCalls(patched, []repairedCallSpec{{name: name, shape: shape, seen: seen}}); reason != "" {
		return "", 0, reason, "", "", false
	}
	return patched, escaped, "", "", tailFixed, true
}

// repairMultiEditArray escapes stray quotes across a homogeneous parallel Edit batch in tool_uses:[...].
// Restricting deterministic multi-call splitting strictly to homogeneous Edit batches avoids prompt-injection escalation from a single Write/Edit document into Bash or Write calls while covering parallel Edit batches observed in long workflows. Heterogeneous batches instead use planMultiToolSchemaRepair + fast-model boundary verification. On rejection it returns a static, content-free sub-reason for diagnostics.
func repairMultiEditArray(work string, arrayOpen int, trailingText string, shapes map[string]toolShape) (string, int, string, bool) {
	patched, escaped, _, subReason, ok := repairMultiEditArrayWithOptions(work, arrayOpen, trailingText, shapes, false)
	return patched, escaped, subReason, ok
}

func repairMultiEditArrayWithOptions(work string, arrayOpen int, trailingText string, shapes map[string]toolShape, allowMissingOuterBrace bool) (string, int, string, string, bool) {
	patched, escaped, _, _, tailFixed, _, subReason, ok := repairMultiCallArray(work, arrayOpen, trailingText, shapes, nil, true, allowMissingOuterBrace)
	return patched, escaped, tailFixed, subReason, ok
}

func repairMultiCallArray(work string, arrayOpen int, trailingText string, shapes map[string]toolShape, allowedNames map[string]struct{}, editOnly, allowMissingOuterBrace bool) (string, int, int, bool, string, []int, string, bool) {
	if arrayOpen < 0 {
		return "", 0, 0, false, "", nil, "no edit schema", false
	}
	if editOnly {
		if _, hasEdit := shapes["Edit"]; !hasEdit {
			return "", 0, 0, false, "", nil, "no edit schema", false
		}
	}
	var arrayBody, arrayClose string
	tailRepaired := false
	tailFixed := ""
	if trailingText == "" {
		if closeMatch := schemaMultiArrayCloseTail.FindStringSubmatchIndex(work[arrayOpen+1:]); closeMatch != nil {
			arrayBody = work[arrayOpen+1 : arrayOpen+1+closeMatch[0]]
			arrayClose = work[arrayOpen+1+closeMatch[2] : arrayOpen+1+closeMatch[3]]
			if closeMatch[4] >= 0 && closeMatch[5] > closeMatch[4] {
				tailRepaired = true
				tailFixed = "extra_closing"
			}
		} else if allowMissingOuterBrace {
			if mo := schemaMultiArrayMissingOuterBraceTail.FindStringSubmatchIndex(work[arrayOpen+1:]); mo != nil {
				arrayBody = work[arrayOpen+1 : arrayOpen+1+mo[0]]
				arrayClose = "]}"
				tailRepaired = true
				tailFixed = "missing_outer_brace"
			} else if editOnly {
				if mb := schemaMultiEditMissingBracketTail.FindStringSubmatchIndex(work[arrayOpen+1:]); mb != nil {
					arrayBody = work[arrayOpen+1 : arrayOpen+1+mb[2]]
					arrayClose = "]}"
					tailRepaired = true
					tailFixed = "missing_bracket"
				} else {
					return "", 0, 0, false, "", nil, "tail mismatch", false
				}
			} else {
				return "", 0, 0, false, "", nil, "tail mismatch", false
			}
		} else if editOnly {
			if mb := schemaMultiEditMissingBracketTail.FindStringSubmatchIndex(work[arrayOpen+1:]); mb != nil {
				arrayBody = work[arrayOpen+1 : arrayOpen+1+mb[2]]
				arrayClose = "]}"
				tailRepaired = true
				tailFixed = "missing_bracket"
			} else {
				return "", 0, 0, false, "", nil, "tail mismatch", false
			}
		} else {
			return "", 0, 0, false, "", nil, "tail mismatch", false
		}
	} else {
		closeMatch := schemaArrayCloseTail.FindStringSubmatchIndex(work[arrayOpen+1:])
		if closeMatch == nil {
			return "", 0, 0, false, "", nil, "tail mismatch", false
		}
		arrayBody = work[arrayOpen+1 : arrayOpen+1+closeMatch[0]]
		arrayClose = work[arrayOpen+1+closeMatch[2] : arrayOpen+1+closeMatch[3]]
	}
	// Split on every unescaped call boundary first (without filtering by known schemas) so an unknown tool in the middle is never swallowed into an earlier call.
	var splitCommas []int
	for _, m := range schemaNextCall.FindAllStringIndex(arrayBody, -1) {
		relQuote := strings.IndexByte(arrayBody[m[0]:m[1]], '"')
		if relQuote < 0 || !isUnescapedQuote(arrayBody, m[0]+relQuote) {
			continue
		}
		relComma := strings.IndexByte(arrayBody[m[0]:m[1]], ',')
		if relComma >= 0 {
			splitCommas = append(splitCommas, m[0]+relComma)
		}
	}
	if len(splitCommas) == 0 {
		return "", 0, 0, false, "", nil, "no call separator", false
	}
	var out strings.Builder
	out.WriteString(work[:arrayOpen+1])
	var specs []repairedCallSpec
	totalEscaped := 0
	segStart := 0
	for idx := 0; idx <= len(splitCommas); idx++ {
		segEnd := len(arrayBody)
		if idx < len(splitCommas) {
			segEnd = splitCommas[idx]
		}
		segment := arrayBody[segStart:segEnd]
		leadingWS := len(segment) - len(strings.TrimLeftFunc(segment, unicode.IsSpace))
		trimmed := strings.TrimSpace(segment)
		trailingWS := segment[leadingWS+len(trimmed):]
		var name, head, elemBody, tail string
		if callHead := schemaCallHead.FindStringSubmatchIndex(trimmed); callHead != nil {
			name = trimmed[callHead[2]:callHead[3]]
			head = trimmed[:callHead[1]]
			tailIdx := schemaElemNameFirstTail.FindStringSubmatchIndex(trimmed[callHead[1]:])
			if tailIdx == nil {
				return "", 0, 0, false, "", nil, "element tail mismatch", false
			}
			elemBody = trimmed[callHead[1] : callHead[1]+tailIdx[0]]
			tail = trimmed[callHead[1]+tailIdx[2] : callHead[1]+tailIdx[3]]
		} else if inputHead := schemaInputFirstHead.FindStringIndex(trimmed); inputHead != nil {
			head = trimmed[:inputHead[1]]
			if tailIdx := schemaElemInputFirstTail.FindStringSubmatchIndex(trimmed[inputHead[1]:]); tailIdx != nil {
				name = trimmed[inputHead[1]+tailIdx[4] : inputHead[1]+tailIdx[5]]
				elemBody = trimmed[inputHead[1] : inputHead[1]+tailIdx[0]]
				tail = trimmed[inputHead[1]+tailIdx[2] : inputHead[1]+tailIdx[3]]
			} else if editOnly && idx == len(splitCommas) && tailFixed != "missing_outer_brace" {
				mb := schemaElemInputFirstMissingBraceTail.FindStringSubmatchIndex(trimmed[inputHead[1]:])
				if mb == nil {
					return "", 0, 0, false, "", nil, "element tail mismatch", false
				}
				name = "Edit"
				elemBody = trimmed[inputHead[1] : inputHead[1]+mb[0]]
				tail = trimmed[inputHead[1]+mb[2]:inputHead[1]+mb[3]] + "}"
				tailRepaired = true
				if tailFixed == "" {
					tailFixed = "missing_brace"
				}
			} else {
				return "", 0, 0, false, "", nil, "element tail mismatch", false
			}
		} else {
			return "", 0, 0, false, "", nil, "element head mismatch", false
		}
		if editOnly && name != "Edit" {
			return "", 0, 0, false, "", nil, "non-edit tool", false
		}
		if !editOnly && len(allowedNames) > 0 {
			if _, ok := allowedNames[name]; !ok {
				return "", 0, 0, false, "", nil, "tool not offered", false
			}
		}
		if hasUnescapedMatch(elemBody, schemaNextCall) || hasUnescapedMatch(elemBody, schemaNextEnvelope) {
			return "", 0, 0, false, "", nil, "nested call boundary", false
		}
		shape, hasShape := shapes[name]
		var (
			repairedBody string
			seen         []string
			n            int
			reason       string
		)
		if hasShape {
			repairedBody, seen, n, reason = repairInputBody(elemBody, shape)
			if reason != "" {
				return "", 0, 0, false, "", nil, reason, false
			}
		} else if !editOnly && strings.TrimSpace(elemBody) == "" {
			repairedBody = elemBody
		} else {
			return "", 0, 0, false, "", nil, "tool has no parameter schema", false
		}
		totalEscaped += n
		specs = append(specs, repairedCallSpec{name: name, shape: shape, seen: seen, escaped: n})
		out.WriteString(segment[:leadingWS])
		out.WriteString(head)
		out.WriteString(repairedBody)
		out.WriteString(tail)
		out.WriteString(trailingWS)
		if idx < len(splitCommas) {
			out.WriteByte(',')
			segStart = segEnd + 1
		}
	}
	if (totalEscaped == 0 && !tailRepaired) || len(specs) < 2 {
		if len(specs) < 2 {
			return "", 0, 0, false, "", nil, "fewer than two calls", false
		}
		return "", 0, 0, false, "", nil, "no stray quote found", false
	}
	if trailingText != "" {
		out.WriteString(arrayClose[:len(arrayClose)-1])
		out.WriteString(trailingText)
		out.WriteByte('}')
	} else {
		out.WriteString(arrayClose)
	}
	patched := out.String()
	if reason := checkRepairedCalls(patched, specs); reason != "" {
		return "", 0, 0, false, "", nil, reason, false
	}
	splitOffsets := make([]int, len(splitCommas))
	for i, c := range splitCommas {
		splitOffsets[i] = arrayOpen + 1 + c
	}
	return patched, totalEscaped, len(specs), tailRepaired, tailFixed, splitOffsets, "", true
}

// repairInputBody escapes stray quotes in the JSON object body of one tool call's input according to shape.
func repairInputBody(body string, shape toolShape) (repaired string, seen []string, escaped int, reason string) {
	var out strings.Builder
	pos := 0
	skipSpace := func() {
		for pos < len(body) && unicode.IsSpace(rune(body[pos])) {
			out.WriteByte(body[pos])
			pos++
		}
	}
	for {
		skipSpace()
		if pos == len(body) {
			break
		}
		if len(seen) > 0 {
			if body[pos] != ',' {
				return "", nil, 0, "unexpected text between parameters"
			}
			out.WriteByte(',')
			pos++
			skipSpace()
		}
		key := schemaKey.FindStringSubmatchIndex(body[pos:])
		if key == nil {
			return "", nil, 0, "parameter name expected"
		}
		param := body[pos+key[2] : pos+key[3]]
		if _, declared := shape.types[param]; !declared || slices.Contains(seen, param) {
			return "", nil, 0, "parameter not in the schema or repeated"
		}
		seen = append(seen, param)
		out.WriteString(body[pos : pos+key[1]])
		pos += key[1]
		if pos == len(body) {
			return "", nil, 0, "parameter without a value"
		}
		if body[pos] != '"' {
			// Not a string: it must already be valid JSON.
			decoder := json.NewDecoder(strings.NewReader(body[pos:]))
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return "", nil, 0, "non-string value is not valid JSON"
			}
			n := int(decoder.InputOffset())
			out.WriteString(body[pos : pos+n])
			pos += n
			continue
		}
		start := pos + 1
		end, endReason := stringValueEnd(body, start, shape, seen)
		if end < 0 {
			return "", nil, 0, endReason
		}
		value, n := escapeUnescapedQuotes(body[start:end])
		escaped += n
		out.WriteByte('"')
		out.WriteString(value)
		out.WriteByte('"')
		pos = end + 1
	}
	return out.String(), seen, escaped, ""
}

// stringValueEnd returns the index in body of the quote that ends the string value starting at start: the first one followed by a parameter of the tool not seen yet (`", "replace_all":`), or, when none follows, the last quote of body. It returns -1 and the reason when the end is not certain: when such a parameter follows twice (one of the two is text), or when the value could end either way. A command ending the call that holds the text `","description":"` reads as a shorter command plus a description just as well, and running the wrong command is worse than any repair failing.
func stringValueEnd(body string, start int, shape toolShape, seen []string) (int, string) {
	rest := body[start:]
	end := -1
	for param := range shape.types {
		if slices.Contains(seen, param) {
			continue
		}
		next := regexp.MustCompile(`"\s*,\s*"` + regexp.QuoteMeta(param) + `"\s*:`)
		var at []int
		for _, match := range next.FindAllStringIndex(rest, -1) {
			if isUnescapedQuote(rest, match[0]) {
				at = append(at, match[0])
			}
		}
		if len(at) > 1 {
			return -1, "a parameter follows twice"
		}
		if len(at) == 1 && (end < 0 || at[0] < end) {
			end = at[0]
		}
	}
	trimmed := strings.TrimRightFunc(rest, unicode.IsSpace)
	endsBody := trimmed != "" && trimmed[len(trimmed)-1] == '"' && isUnescapedQuote(trimmed, len(trimmed)-1)
	switch {
	case end >= 0:
		if endsBody && hasAll(seen, shape.required) {
			return -1, "the value could also be the last one"
		}
		return start + end, ""
	case !endsBody:
		return -1, "the last value does not end with a quote"
	}
	return start + len(trimmed) - 1, ""
}

func hasAll(seen, required []string) bool {
	for _, param := range required {
		if !slices.Contains(seen, param) {
			return false
		}
	}
	return true
}

// escapeUnescapedQuotes puts a backslash before every double quote in s that has none.
func escapeUnescapedQuotes(s string) (string, int) {
	var out strings.Builder
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '"' && isUnescapedQuote(s, i) {
			out.WriteByte('\\')
			n++
		}
		out.WriteByte(s[i])
	}
	return out.String(), n
}

type repairedCallSpec struct {
	name    string
	shape   toolShape
	seen    []string
	escaped int
}

// checkRepairedCalls returns why patched is not a valid envelope carrying exactly the expected calls with their seen parameters, or "".
func checkRepairedCalls(patched string, specs []repairedCallSpec) string {
	parts, detail, err := parseAnswerDetail(patched)
	if err != nil || !detail.exact || detail.extraBraces > 0 || detail.extraClosing != "" || detail.repairedTail != "" {
		return "still not valid JSON"
	}
	var calls []*genai.FunctionCall
	for _, part := range parts {
		if part.FunctionCall != nil {
			calls = append(calls, part.FunctionCall)
		}
	}
	if len(calls) != len(specs) {
		return "the call changed shape"
	}
	for i, spec := range specs {
		call := calls[i]
		if call == nil || call.Name != spec.name || len(call.Args) != len(spec.seen) {
			return "the call changed shape"
		}
		for _, param := range spec.shape.required {
			if _, ok := call.Args[param]; !ok {
				return "a required parameter is missing"
			}
		}
		for param, value := range call.Args {
			if !jsonTypeMatches(spec.shape.types[param], value) {
				return "a value has the wrong type"
			}
		}
		// Defense-in-depth: never accept a split/repaired call whose path parameter absorbed newlines.
		if spec.escaped > 0 {
			if fp, ok := call.Args["file_path"].(string); ok && strings.ContainsAny(fp, "\r\n") {
				return "multiline file path"
			}
		}
	}
	return ""
}

func jsonTypeMatches(kind string, value any) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number", "integer":
		_, ok := value.(float64)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	}
	return true
}
