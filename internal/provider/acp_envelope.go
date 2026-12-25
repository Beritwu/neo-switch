package provider

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// ---- prompt ----

// acpPromptBudget is the most text NeoSwitch puts in one ACP prompt. agy keeps only the first 192,000 bytes of a prompt's text and replaces the rest with a "<truncated N bytes>" marker telling the model to read the full transcript with its own tools, which NeoSwitch refuses: the newest messages, which come last, would be lost without any error. The margin leaves room for the instructions that open every prompt.
const acpPromptBudget = 150_000

// acpAnswerInstructions open the prompt the model answers, or are the session system prompt when agy advertises _meta.antigravity.systemPrompt.append. agy keeps the start of a prompt, so they come first.
//
// They are the only text NeoSwitch puts in the session system prompt. Claude Code's own system instructions and tool definitions always travel in the prompt: Antigravity refuses any turn whose system prompt carries a line Claude Code identifies itself with (its billing header, "You are Claude Code, Anthropic's official CLI for Claude.", the Agent SDK identity line), answering a 429 "Resource has been exhausted (e.g. check quota)" however much quota is left, while the same text in the prompt passes (agy 1.5.18, 2026-11-27). NeoSwitch neither removes nor rewrites those lines.
const acpAnswerInstructions = "Act as the language model for Claude Code. " + ModelIdentity + " Return exactly one JSON object and no markdown. For a normal answer use {\"text\":\"...\"}. To invoke one or more of the supplied Claude Code tools use {\"tool_uses\":[{\"name\":\"tool name\",\"input\":{...}},...]} (include multiple entries to run independent tools in parallel, optionally with \"text\"). Inside JSON strings, escape every double quote as \\\" and every literal backslash as \\\\. Do not use ACP tools, edit files, or run commands yourself.\n\n"

// acpImageMarker ties an attached image payload to the byte range of the text
// marker that says where it belongs. Splitting a long message uses this range
// so each image travels with its own marker in its own fragment.
type acpImageMarker struct {
	start, end int
	imageIndex int
	attachRef  string
}

// acpPiece is prompt text with the images that belong to it and the stable
// input/attachment/tool references it carries for trace mapping.
type acpPiece struct {
	text           string
	images         []acp.ContentBlock
	imageMarkers   []acpImageMarker
	refs           []string
	attachmentRefs []string
	toolRefs       []string
}

// promptRenderer renders a request into prompt text. Images are numbered across the whole request.
type promptRenderer struct {
	acceptImages bool
	images       int
	plan         *acpInputPlan
}

// rawContext renders the un-neutralized system instructions and tool definitions, each "" when the request has none. Hashing the raw text keeps session change detection independent of agyCommands growing after session/new.
func rawContext(req translate.Request) (system, tools string) {
	if req.Config == nil {
		return "", ""
	}
	if req.Config.SystemInstruction != nil {
		var out strings.Builder
		for _, part := range req.Config.SystemInstruction.Parts {
			if part != nil && part.Text != "" {
				out.WriteString(part.Text)
				out.WriteString("\n")
			}
		}
		system = out.String()
	}
	if len(req.Config.Tools) > 0 {
		declarations, _ := json.Marshal(req.Config.Tools)
		tools = string(declarations) + "\n"
	}
	return system, tools
}

// neutralizeContext escapes agy slash commands in system instructions and tool definitions.
func neutralizeContext(rawSystem, rawTools string) (system, tools string) {
	if rawSystem != "" {
		system = agyCommands.text(rawSystem)
	}
	if rawTools != "" {
		tools = agyCommands.json(rawTools)
	}
	return system, tools
}

// context renders the neutralized system instructions and tool definitions, each "" when the request has none.
func (r *promptRenderer) context(req translate.Request) (system, tools string) {
	rawSystem, rawTools := rawContext(req)
	return neutralizeContext(rawSystem, rawTools)
}

// contextPieces labels the system instructions and tool definitions for the prompt; updated marks them as replacing those a session read before.
func contextPieces(system, tools string, updated bool) []acpPiece {
	systemLabel, toolsLabel := "System instructions:\n", "Claude Code tool definitions for context only:\n"
	if updated {
		systemLabel, toolsLabel = "Updated system instructions, replacing the earlier ones:\n", "Updated Claude Code tool definitions, replacing the earlier ones:\n"
	}
	var pieces []acpPiece
	if system != "" {
		pieces = append(pieces, acpPiece{text: systemLabel + system + "\n"})
	}
	if tools != "" {
		pieces = append(pieces, acpPiece{text: toolsLabel + tools + "\n"})
	}
	return pieces
}

// toolDeclarationSnapshot returns an immutable name->SHA256 snapshot and ordered declarations for cfg.Tools when cfg.Tools consists solely of unique FunctionDeclarations matching rawTools. ok is false when delta tracking cannot safely represent cfg.Tools (duplicate names or non-function tool fields).
func toolDeclarationSnapshot(cfg *genai.GenerateContentConfig, rawTools string) (map[string][32]byte, []*genai.FunctionDeclaration, bool) {
	if cfg == nil || len(cfg.Tools) == 0 {
		return nil, nil, true
	}
	var decls []*genai.FunctionDeclaration
	for _, tool := range cfg.Tools {
		if tool == nil || len(tool.FunctionDeclarations) == 0 {
			return nil, nil, false
		}
		decls = append(decls, tool.FunctionDeclarations...)
	}
	if len(decls) == 0 {
		return nil, nil, false
	}
	single, err := json.Marshal([]*genai.Tool{{FunctionDeclarations: decls}})
	if err != nil || string(single)+"\n" != rawTools {
		return nil, nil, false
	}
	hashes := make(map[string][32]byte, len(decls))
	for _, decl := range decls {
		if decl == nil || decl.Name == "" {
			return nil, nil, false
		}
		if _, dup := hashes[decl.Name]; dup {
			return nil, nil, false
		}
		b, err := json.Marshal(decl)
		if err != nil {
			return nil, nil, false
		}
		hashes[decl.Name] = sha256.Sum256(b)
	}
	return hashes, decls, true
}

// diffTools compares a session's previous tool hashes against the current request's declarations.
func diffTools(prev, curHashes map[string][32]byte, curDecls []*genai.FunctionDeclaration) (addedOrUpdated []*genai.FunctionDeclaration, removed []string, unchanged int) {
	for _, decl := range curDecls {
		if prevHash, ok := prev[decl.Name]; ok && prevHash == curHashes[decl.Name] {
			unchanged++
			continue
		}
		addedOrUpdated = append(addedOrUpdated, decl)
	}
	for name := range prev {
		if _, ok := curHashes[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	return addedOrUpdated, removed, unchanged
}

// toolPiecesForContinuation returns the neutralized tool definition pieces to send on a continued or forked session: nothing when unchanged or purely reordered, a tools-unavailable note when cleared, incremental added/updated and removed deltas when smaller than a full replacement, or the full replacement otherwise.
func toolPiecesForContinuation(prevHashes map[string][32]byte, prevToolsKey, curToolsKey, rawTools string, curHashes map[string][32]byte, curDecls []*genai.FunctionDeclaration, canDelta bool) []acpPiece {
	if curToolsKey == prevToolsKey {
		return nil
	}
	if rawTools == "" {
		return []acpPiece{{text: "Claude Code tools are not available for this request; answer with text only ({\"text\":\"...\"}).\n\n"}}
	}
	fullPiece := acpPiece{text: "Updated Claude Code tool definitions, replacing the earlier ones:\n" + agyCommands.json(rawTools) + "\n"}
	if !canDelta || len(prevHashes) == 0 {
		return []acpPiece{fullPiece}
	}
	addedOrUpdated, removed, unchanged := diffTools(prevHashes, curHashes, curDecls)
	if len(addedOrUpdated) == 0 && len(removed) == 0 {
		return nil
	}
	if unchanged == 0 {
		return []acpPiece{fullPiece}
	}
	var delta []acpPiece
	deltaBytes := 0
	if len(addedOrUpdated) > 0 {
		rawAdded, err := json.Marshal([]*genai.Tool{{FunctionDeclarations: addedOrUpdated}})
		if err != nil {
			return []acpPiece{fullPiece}
		}
		text := "Updated Claude Code tool definitions (added/updated; earlier unchanged tools remain available):\n" + agyCommands.json(string(rawAdded)) + "\n\n"
		delta = append(delta, acpPiece{text: text})
		deltaBytes += len(text)
	}
	if len(removed) > 0 {
		rawRemoved, err := json.Marshal(removed)
		if err != nil {
			return []acpPiece{fullPiece}
		}
		text := "Removed Claude Code tools (no longer available; do not call them):\n" + agyCommands.json(string(rawRemoved)) + "\n\n"
		delta = append(delta, acpPiece{text: text})
		deltaBytes += len(text)
	}
	if deltaBytes >= len(fullPiece.text) {
		return []acpPiece{fullPiece}
	}
	return delta
}

// contextPiecesForContinuation labels changed system instructions and attaches pre-built tool update pieces for a continued session. When systemAppended is true, system holds only the suffix appended since the previous prompt rather than a full replacement.
func contextPiecesForContinuation(system string, systemAppended bool, toolPieces []acpPiece) []acpPiece {
	var pieces []acpPiece
	if system != "" {
		label := "Updated system instructions, replacing the earlier ones:\n"
		if systemAppended {
			label = "Additional system instructions appended to the earlier ones:\n"
		}
		pieces = append(pieces, acpPiece{text: label + system + "\n"})
	}
	pieces = append(pieces, toolPieces...)
	return pieces
}

// entry renders one message of the conversation.
func (r *promptRenderer) entry(content *genai.Content) acpPiece {
	return r.entryAt(-1, content)
}

// entryAt renders one message at its stable content index, attaching plan
// metadata when a plan is present.
func (r *promptRenderer) entryAt(contentIndex int, content *genai.Content) acpPiece {
	p := r.builder()
	p.contentIndex = contentIndex
	p.out.WriteString(strings.ToUpper(string(content.Role)))
	p.out.WriteString(":\n")
	p.writeParts(content.Parts)
	p.out.WriteString("\n\n")
	piece := acpPiece{text: p.out.String(), images: p.images, imageMarkers: p.imageMarkers, attachmentRefs: p.attachRefs, toolRefs: p.toolRefs}
	if r.plan != nil {
		if ref, ok := r.plan.msgRefs[contentIndex]; ok {
			piece.refs = []string{ref}
		}
	}
	return piece
}

func (r *promptRenderer) builder() *promptBuilder {
	return &promptBuilder{renderer: r, plan: r.plan}
}

// acpPrompt renders the whole request as one prompt text, used by tests. Images become ACP image blocks sent after the text when the agent accepts them (acceptImages); the text marks where each one belongs. Attachments ACP cannot carry are marked as omitted so the model knows they existed.
func acpPrompt(req translate.Request, acceptImages bool) (string, []acp.ContentBlock) {
	var out strings.Builder
	var images []acp.ContentBlock
	out.WriteString(acpAnswerInstructions)
	for _, piece := range conversationPieces(req, acceptImages) {
		out.WriteString(piece.text)
		images = append(images, piece.images...)
	}
	return out.String(), images
}

const (
	systemLabelRunes   = len("System instructions:\n")
	toolsLabelRunes    = len("Claude Code tool definitions for context only:\n")
	omittedAttachRunes = len("[ attachment omitted: the Antigravity ACP route cannot send it]\n")
	toolCallHeadRunes  = len("[tool call ") + shortToolRefRunes + 1
	toolResHeadRunes   = len("[tool result ") + shortToolRefRunes + 1
)

// runeCountWriter counts UTF-8 runes written to it; used only with json.NewEncoder over req.Config.Tools, which writes complete valid UTF-8 in a single Write call.
type runeCountWriter struct {
	runes int
}

func (w *runeCountWriter) Write(p []byte) (int, error) {
	w.runes += utf8.RuneCount(p)
	return len(p), nil
}

// promptTextRunes counts the UTF-8 runes of the prompt acpPrompt(req, false) would render without building the full prompt string, scanning agyCommands regexes, or marshaling tool call/result JSON maps.
func promptTextRunes(req translate.Request) int {
	runes := utf8.RuneCountInString(acpAnswerInstructions)
	if req.Config != nil {
		if req.Config.SystemInstruction != nil {
			sysRunes := 0
			for _, part := range req.Config.SystemInstruction.Parts {
				if part != nil && part.Text != "" {
					sysRunes += utf8.RuneCountInString(part.Text) + 1
				}
			}
			if sysRunes > 0 {
				runes += systemLabelRunes + sysRunes + 1
			}
		}
		if len(req.Config.Tools) > 0 {
			var w runeCountWriter
			// Encode appends one trailing '\n', matching rawContext's string(declarations)+"\n".
			if json.NewEncoder(&w).Encode(req.Config.Tools) == nil {
				runes += toolsLabelRunes + w.runes + 1
			}
		}
	}
	for _, content := range req.Contents {
		if content == nil {
			continue
		}
		runes += utf8.RuneCountInString(string(content.Role)) + 2 // ":\n"
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			if part.Text != "" {
				runes += utf8.RuneCountInString(part.Text) + 1
			}
			if part.InlineData != nil {
				runes += omittedAttachRunes + utf8.RuneCountInString(part.InlineData.MIMEType)
			}
			if part.FunctionCall != nil {
				runes += toolCallHeadRunes + utf8.RuneCountInString(part.FunctionCall.Name) + 1 + jsonMapRunes(part.FunctionCall.Args) + 2
			}
			if part.FunctionResponse != nil {
				runes += toolResHeadRunes + utf8.RuneCountInString(part.FunctionResponse.Name) + 1 + jsonMapRunes(part.FunctionResponse.Response) + 2
				for _, media := range part.FunctionResponse.Parts {
					if media != nil && media.InlineData != nil {
						runes += omittedAttachRunes + utf8.RuneCountInString(media.InlineData.MIMEType)
					}
				}
			}
		}
		runes += 2 // "\n\n"
	}
	return runes
}

func jsonMapRunes(m map[string]any) int {
	if m == nil {
		return 4 // null
	}
	n := 2 // {}
	first := true
	for k, v := range m {
		if !first {
			n++
		}
		first = false
		n += jsonStringRunes(k) + 1 + jsonValueRunes(v)
	}
	return n
}

func jsonValueRunes(v any) int {
	switch val := v.(type) {
	case nil:
		return 4
	case bool:
		if val {
			return 4
		}
		return 5
	case string:
		return jsonStringRunes(val)
	case float64:
		return jsonFloatRunes(val)
	case float32:
		return jsonFloatRunes(float64(val))
	case int:
		var buf [24]byte
		return len(strconv.AppendInt(buf[:0], int64(val), 10))
	case int64:
		var buf [24]byte
		return len(strconv.AppendInt(buf[:0], val, 10))
	case int32:
		var buf [24]byte
		return len(strconv.AppendInt(buf[:0], int64(val), 10))
	case uint:
		var buf [24]byte
		return len(strconv.AppendUint(buf[:0], uint64(val), 10))
	case uint64:
		var buf [24]byte
		return len(strconv.AppendUint(buf[:0], val, 10))
	case json.Number:
		if val == "" {
			return 1
		}
		return utf8.RuneCountInString(string(val))
	case []any:
		if val == nil {
			return 4
		}
		n := 2 // []
		for i, item := range val {
			if i > 0 {
				n++
			}
			n += jsonValueRunes(item)
		}
		return n
	case map[string]any:
		return jsonMapRunes(val)
	default:
		if b, err := json.Marshal(v); err == nil {
			return utf8.RuneCount(b)
		}
		return 0
	}
}

// jsonStringRunes counts the UTF-8 runes encoding/json.Marshal produces for s (with default HTML escaping).
func jsonStringRunes(s string) int {
	n := 2 // surrounding quotes
	for _, r := range s {
		switch r {
		case '"', '\\', '\n', '\r', '\t':
			n += 2
		case '<', '>', '&', ' ', ' ':
			n += 6
		default:
			if r < 0x20 {
				n += 6
			} else {
				n++
			}
		}
	}
	return n
}

func jsonFloatRunes(f float64) int {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	var buf [32]byte
	b := strconv.AppendFloat(buf[:0], f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && (b[n-3] == '+' || b[n-3] == '-') && b[n-2] == '0' {
			return n - 1
		}
	}
	return len(b)
}

// conversationPieces renders the request for a session that holds nothing yet: system instructions, tool definitions, then every message. The tool definitions come before the messages so that the newest message ends the prompt.
func conversationPieces(req translate.Request, acceptImages bool) []acpPiece {
	return conversationPiecesPlanned(req, acceptImages, nil)
}

func conversationPiecesPlanned(req translate.Request, acceptImages bool, plan *acpInputPlan) []acpPiece {
	r := &promptRenderer{acceptImages: acceptImages, plan: plan}
	system, tools := r.context(req)
	pieces := contextPieces(system, tools, false)
	for i, content := range req.Contents {
		if content == nil {
			continue
		}
		pieces = append(pieces, r.entryAt(i, content))
	}
	return pieces
}

// acpPrompts packs pieces into the prompts that deliver them, none longer than acpPromptBudget. Each prompt but the last asks only for {"text":"ok"}; the last starts with instructions (empty when the session system prompt already holds them) and continued, which tells a session that already holds the conversation what the new text is. A piece too long for one prompt is split, at a line break where there is one.
func acpPrompts(pieces []acpPiece, instructions, continued string) []acpPiece {
	return acpPromptsPlanned(pieces, instructions, continued)
}

// acpPromptsPlanned packs pieces and preserves the segment metadata: which
// stable input, attachment and tool references each prompt carries.
func acpPromptsPlanned(pieces []acpPiece, instructions, continued string) []acpPiece {
	const headroom = 1024
	capacity := acpPromptBudget - len(instructions) - len(continued) - headroom
	var bins []acpPiece
	var current acpPiece
	flush := func() {
		if current.text != "" || len(current.images) > 0 {
			bins = append(bins, current)
		}
		current = acpPiece{}
	}
	for _, piece := range pieces {
		for _, fragment := range splitPiece(piece, capacity) {
			if len(current.text)+len(fragment.text) > capacity {
				flush()
			}
			current.text += fragment.text
			current.images = append(current.images, fragment.images...)
			for _, ref := range fragment.refs {
				current.refs = appendUniqueString(current.refs, ref)
			}
			for _, ref := range fragment.attachmentRefs {
				current.attachmentRefs = appendUniqueString(current.attachmentRefs, ref)
			}
			for _, ref := range fragment.toolRefs {
				current.toolRefs = appendUniqueString(current.toolRefs, ref)
			}
		}
	}
	flush()
	if len(bins) == 0 {
		bins = []acpPiece{{}}
	}
	prompts := make([]acpPiece, len(bins))
	for i, bin := range bins {
		head := fmt.Sprintf("This is part %d of %d of a Claude Code conversation. Do not answer it yet: reply with exactly {\"text\":\"ok\"}. The conversation continues in the next message.\n\n", i+1, len(bins))
		if i == len(bins)-1 {
			head = instructions + continued
			if len(bins) > 1 {
				head += fmt.Sprintf("This is the last part (%d of %d) of the conversation; the earlier parts are in the previous messages of this session.\n\n", len(bins), len(bins))
			}
		}
		prompts[i] = acpPiece{
			text: head + bin.text, images: bin.images,
			refs: bin.refs, attachmentRefs: bin.attachmentRefs, toolRefs: bin.toolRefs,
		}
	}
	return prompts
}

// splitPiece cuts a piece into fragments of at most capacity bytes, at the last line break of each fragment when it is in the fragment's second half, otherwise at a character boundary. Each attached image stays in the fragment that holds its marker (and never cuts through a marker); a piece without marker positions keeps its images with the last fragment. Stable input, attachment and tool references stay on every fragment so a message split across segments keeps the same reference.
func splitPiece(piece acpPiece, capacity int) []acpPiece {
	if len(piece.text) <= capacity {
		return []acpPiece{piece}
	}
	useMarkers := len(piece.imageMarkers) == len(piece.images) && len(piece.imageMarkers) > 0
	text := piece.text
	type span struct{ start, end int }
	var spans []span
	offset := 0
	for len(text) > capacity {
		cut := capacity
		if newline := strings.LastIndexByte(text[:cut], '\n'); newline >= capacity/2 {
			cut = newline + 1
		}
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if useMarkers {
			abs := offset + cut
			for _, m := range piece.imageMarkers {
				if abs > m.start && abs < m.end && m.start > offset {
					abs = m.start
				}
			}
			cut = abs - offset
		}
		spans = append(spans, span{offset, offset + cut})
		offset += cut
		text = text[cut:]
	}
	spans = append(spans, span{offset, len(piece.text)})
	fragments := make([]acpPiece, len(spans))
	for i, sp := range spans {
		fragments[i] = acpPiece{
			text: piece.text[sp.start:sp.end],
			refs: slices.Clone(piece.refs), toolRefs: slices.Clone(piece.toolRefs),
		}
	}
	if !useMarkers {
		last := len(fragments) - 1
		fragments[last].images = piece.images
		fragments[last].attachmentRefs = piece.attachmentRefs
		return fragments
	}
	fragmentFor := func(pos int) int {
		for i, sp := range spans {
			if pos >= sp.start && pos < sp.end {
				return i
			}
		}
		return len(spans) - 1
	}
	placedImages := make([]bool, len(piece.images))
	placedRefs := map[string]bool{}
	for _, m := range piece.imageMarkers {
		f := fragmentFor(m.start)
		if m.imageIndex >= 0 && m.imageIndex < len(piece.images) && !placedImages[m.imageIndex] {
			fragments[f].images = append(fragments[f].images, piece.images[m.imageIndex])
			placedImages[m.imageIndex] = true
		}
		if m.attachRef != "" && !placedRefs[m.attachRef] {
			fragments[f].attachmentRefs = append(fragments[f].attachmentRefs, m.attachRef)
			placedRefs[m.attachRef] = true
		}
	}
	last := len(fragments) - 1
	for i, img := range piece.images {
		if !placedImages[i] {
			fragments[last].images = append(fragments[last].images, img)
		}
	}
	for _, ref := range piece.attachmentRefs {
		if !placedRefs[ref] {
			fragments[last].attachmentRefs = append(fragments[last].attachmentRefs, ref)
			placedRefs[ref] = true
		}
	}
	return fragments
}

type promptBuilder struct {
	out          strings.Builder
	renderer     *promptRenderer
	plan         *acpInputPlan
	contentIndex int
	attCursor    int
	images       []acp.ContentBlock
	imageMarkers []acpImageMarker
	attachRefs   []string
	toolRefs     []string
}

func (p *promptBuilder) writeParts(parts []*genai.Part) {
	for _, part := range parts {
		if part == nil {
			continue
		}
		if part.Text != "" {
			p.out.WriteString(agyCommands.text(part.Text))
			p.out.WriteString("\n")
		}
		if part.InlineData != nil {
			p.attach(part.InlineData.MIMEType, part.InlineData.Data)
		}
		if part.FunctionCall != nil {
			args, _ := json.Marshal(part.FunctionCall.Args)
			ref := shortToolRef(part.FunctionCall.ID, part.FunctionCall.Name)
			p.toolRefs = appendUniqueString(p.toolRefs, ref)
			fmt.Fprintf(&p.out, "[tool call %s %s %s]\n", ref, part.FunctionCall.Name, agyCommands.json(string(args)))
		}
		if part.FunctionResponse != nil {
			response, _ := json.Marshal(part.FunctionResponse.Response)
			ref := shortToolRef(part.FunctionResponse.ID, part.FunctionResponse.Name)
			p.toolRefs = appendUniqueString(p.toolRefs, ref)
			fmt.Fprintf(&p.out, "[tool result %s %s %s]\n", ref, part.FunctionResponse.Name, agyCommands.json(string(response)))
			for _, media := range part.FunctionResponse.Parts {
				if media != nil && media.InlineData != nil {
					p.attach(media.InlineData.MIMEType, media.InlineData.Data)
				}
			}
		}
	}
}

func (p *promptBuilder) attach(mimeType string, data []byte) {
	attachRef := ""
	if p.plan != nil {
		var rec *protocol.AttachmentRecord
		if indices := p.plan.attByContent[p.contentIndex]; p.attCursor < len(indices) {
			rec = &p.plan.attachments[indices[p.attCursor]]
		}
		p.attCursor++
		if rec != nil {
			if rec.Disposition == "omitted" {
				fmt.Fprintf(&p.out, "[%s attachment omitted: %s]\n", mimeType, rec.Reason)
				return
			}
			p.attachRefs = appendUniqueString(p.attachRefs, rec.Ref)
			attachRef = rec.Ref
		}
	}
	if !p.renderer.acceptImages || !strings.HasPrefix(mimeType, "image/") {
		fmt.Fprintf(&p.out, "[%s attachment omitted: the Antigravity ACP route cannot send it]\n", mimeType)
		return
	}
	p.renderer.images++
	imageIndex := len(p.images)
	p.images = append(p.images, acp.ImageBlock(base64.StdEncoding.EncodeToString(data), mimeType))
	start := p.out.Len()
	fmt.Fprintf(&p.out, "[image %d (%s) attached]\n", p.renderer.images, mimeType)
	p.imageMarkers = append(p.imageMarkers, acpImageMarker{
		start: start, end: p.out.Len(), imageIndex: imageIndex, attachRef: attachRef,
	})
}

// ---- answer ----

var errEmptyACPAnswer = errors.New("Antigravity ACP returned an empty response")

// malformedToolUseError marks a tool response that needs to be rewritten rather than displayed as text: an envelope that is not valid JSON, or (afterProse) a valid one the model wrote after plain text instead of around it. Passing it on as text would end Claude Code's turn with the raw JSON on screen and no tool run, so the session is asked once to write it again (acpToolUseRepair, acpProseToolUseRepair).
type malformedToolUseError struct {
	cause      error
	afterProse bool
	// snippet is a short slice around a JSON syntax error offset sent only to the same session's repair prompt; never included in Error() or logs.
	snippet string
}

func (e *malformedToolUseError) Error() string {
	return "Antigravity answered with a malformed tool envelope: " + e.cause.Error()
}

// toolUseStart matches the start of an envelope with one or more tool calls once the code fence is stripped: "tool_use" / "tool_uses" first, or after the "text" the prompt allows with it.
var toolUseStart = regexp.MustCompile(`^\s*\{\s*(?:"text"\s*:\s*"(?:[^"\\]|\\.)*"\s*,\s*)?"tool_uses?"\s*:`)

// acpToolCall is one tool invocation inside an envelope.
type acpToolCall struct {
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// answerParseOptions narrows how a finished answer is interpreted. The zero
// value keeps the historical compatibility behavior; strict enables whole-batch
// validation, tool choice/declaration checks and precision-preserving input.
type answerParseOptions struct {
	strict           bool
	names            map[string]struct{}
	schemas          map[string]any
	hasTools         bool
	toolChoiceMode   string // auto | any | none | tool | validated | ""
	toolChoiceTarget string
}

func answerParseOptionsFor(req translate.Request, names map[string]struct{}) answerParseOptions {
	opts := answerParseOptions{names: names}
	if req.Config != nil && len(req.Config.Tools) > 0 {
		opts.hasTools = true
	}
	opts.toolChoiceMode = "auto"
	if req.Config != nil && req.Config.ToolConfig != nil && req.Config.ToolConfig.FunctionCallingConfig != nil {
		fc := req.Config.ToolConfig.FunctionCallingConfig
		switch fc.Mode {
		case genai.FunctionCallingConfigModeNone:
			opts.toolChoiceMode = "none"
		case genai.FunctionCallingConfigModeAny:
			if len(fc.AllowedFunctionNames) > 0 {
				opts.toolChoiceMode = "tool"
				opts.toolChoiceTarget = fc.AllowedFunctionNames[0]
			} else {
				opts.toolChoiceMode = "any"
			}
		case genai.FunctionCallingConfigModeAuto:
			opts.toolChoiceMode = "auto"
		case "":
			opts.toolChoiceMode = "auto"
		default:
			opts.toolChoiceMode = strings.ToLower(string(fc.Mode))
		}
	}
	opts.strict = acpStrict(req)
	if opts.strict {
		opts.schemas = translate.ToolInputSchemas(req.Config)
	}
	return opts
}

func strictToolError(code, stage, message string) error {
	return protocol.Errorf(code, stage, false, 502, "api_error", message)
}

// acpEnvelope is the JSON object the prompt asks for.
type acpEnvelope struct {
	Text     string          `json:"text"`
	ToolUse  json.RawMessage `json:"tool_use"`
	ToolUses json.RawMessage `json:"tool_uses"`
}

// decodeEnvelopeToolCalls extracts all tool calls declared on a single envelope, accepting both "tool_use" (single object or array) and "tool_uses" (array or single object). Empty or null fields yield no calls.
func decodeEnvelopeToolCalls(envelope acpEnvelope) ([]acpToolCall, error) {
	var out []acpToolCall
	for _, raw := range []json.RawMessage{envelope.ToolUse, envelope.ToolUses} {
		calls, err := decodeRawToolCalls(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, calls...)
	}
	return out, nil
}

func decodeRawToolCalls(raw json.RawMessage) ([]acpToolCall, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	switch trimmed[0] {
	case '{':
		var call acpToolCall
		if err := json.Unmarshal([]byte(trimmed), &call); err != nil {
			return nil, err
		}
		return []acpToolCall{call}, nil
	case '[':
		var items []*acpToolCall
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, err
		}
		calls := make([]acpToolCall, 0, len(items))
		for _, item := range items {
			if item == nil {
				return nil, errors.New("null element in tool_uses")
			}
			calls = append(calls, *item)
		}
		return calls, nil
	default:
		return nil, fmt.Errorf("expected tool call object or array, got %q", trimmed)
	}
}

// parseAnswer parses the JSON envelope the prompt asks for, and reports whether the answer was exactly one clean envelope. An answer that is not JSON at all is passed through as text, since a readable answer beats an error. Models sometimes write more than one top-level object, typically repeating a tool call; the objects are read in order, their texts joined, and only tool calls from the first object carrying calls are kept, because a second top-level object with a different call comes from a model that lost track. Exact duplicate calls within a single tool_uses array are also deduplicated and mark exact = false so the session is not reused with mismatched call counts. Multi-object, trailing-text, or non-JSON answers are likewise not exact; 1-2 stray closing braces after one complete envelope, a stray ] / ]} after one complete tool envelope, or a single missing/extra closing bracket or outer brace on a complete end_turn tool envelope drop nothing and keep exact = true.
func parseAnswer(raw string) ([]*genai.Part, bool, error) {
	parts, detail, err := parseAnswerDetail(raw)
	return parts, detail.exact, err
}

// answerParseDetail reports why parseAnswer marked a response inexact or accepted stray closing punctuation / repaired array tails, for once-per-turn session-reuse diagnostics.
type answerParseDetail struct {
	exact          bool
	inexactReason  string
	plainProse     bool
	noEnvelopeKind string
	extraBraces    int
	extraClosing   string
	repairedTail   string
	tailBefore     string
	tailAfter      string
	jsonBefore     string
	jsonAfter      string
	trailingBytes  int
	trailingKind   string
	envelopeKind   string
	inputCalls     int
	keptCalls      int
	droppedCalls   int
	mergedObjects  int
}

// classifyNoEnvelope reports whether raw is genuine plain-prose text without a JSON envelope and returns a static, content-free classification explaining why it was accepted or rejected, excluding fenced blocks, multi-backtick/unclosed/JSON-like backticks, bare JSON objects/arrays/strings, or any embedded {"tool_use": / {"tool_uses": / {"text": fragment. Plain prose opening with a closed single-backtick inline code span (such as “ `acp_session.go` was updated. “) is accepted.
func classifyNoEnvelope(raw string) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, "empty"
	}
	if strings.HasPrefix(trimmed, "```") {
		return false, "starts_with_fence"
	}
	if strings.HasPrefix(trimmed, "``") {
		return false, "starts_with_backtick"
	}
	switch trimmed[0] {
	case '{':
		return false, "starts_with_brace"
	case '`':
		if !isLeadingInlineCodeProse(trimmed) {
			return false, "starts_with_backtick"
		}
	case '[':
		return false, "starts_with_bracket"
	case '"':
		return false, "starts_with_quote"
	}
	for i := strings.IndexByte(trimmed, '{'); i >= 0; i = nextByte(trimmed, i, '{') {
		if toolEnvelopeStart.MatchString(trimmed[i:]) {
			return false, "embedded_envelope"
		}
	}
	return true, "plain_prose"
}

// isLeadingInlineCodeProse reports whether trimmed (starting with a single '`') opens with a closed inline code span on the first line whose content does not start with JSON delimiters '{' or '['.
func isLeadingInlineCodeProse(trimmed string) bool {
	if len(trimmed) < 3 || trimmed[0] != '`' || trimmed[1] == '`' || trimmed[1] == '{' || trimmed[1] == '[' {
		return false
	}
	firstLine := trimmed[1:]
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	closeIdx := strings.IndexByte(firstLine, '`')
	return closeIdx > 0
}

// isPlainProseNoEnvelope reports whether raw is genuine plain-prose text without a JSON envelope.
func isPlainProseNoEnvelope(raw string) bool {
	ok, _ := classifyNoEnvelope(raw)
	return ok
}

var (
	// toolUsesArrayStart matches the start of an envelope whose tool_uses field is a JSON array.
	toolUsesArrayStart = regexp.MustCompile(`^\{\s*(?:"text"\s*:\s*"(?:[^"\\]|\\.)*"\s*,\s*)?"tool_uses"\s*:\s*\[`)
	// toolUsesObjectStart matches the start of an envelope whose tool_use or tool_uses field is a JSON object.
	toolUsesObjectStart = regexp.MustCompile(`^\{\s*(?:"text"\s*:\s*"(?:[^"\\]|\\.)*"\s*,\s*)?"tool_uses?"\s*:\s*\{`)
	// toolUsesMissingBraceTail matches a tool_uses array ending in `]}` where one closing brace may be missing before `]`.
	toolUsesMissingBraceTail = regexp.MustCompile(`(\]\s*\})\s*$`)
	// toolUsesExtraBraceTail matches a tool_uses array ending in `}]}` where one stray closing brace may precede `]}`.
	toolUsesExtraBraceTail = regexp.MustCompile(`(\})\s*\]\s*\}\s*$`)
	// toolUsesMissingBracketTail matches a tool_uses array ending in `}}` (covering both name-first `}}}` and input-first `,"name":"..."}}`) where the closing `]` may be missing before the final `}`.
	toolUsesMissingBracketTail = regexp.MustCompile(`\}\s*(\})\s*$`)
	// toolUsesExtraBracketTail matches a tool_use(s) object ending in `}]}` where an unmatched `]` was written before the final `}`.
	toolUsesExtraBracketTail = regexp.MustCompile(`\}\s*(\])\s*\}\s*$`)
)

type tailRepairCandidate struct {
	fixed string
	kind  string
}

// toolUsesArrayTailCandidates returns candidate single-punctuation tail fixes at the end of a tool envelope: a missing `}` before `]}` (`missing_brace`), a stray `}` before `]}` (`extra_brace`), or a missing `]` before the final `}` (`missing_bracket`) on a `tool_uses:[...]` array, or an unmatched `]` before the final `}` (`extra_bracket`) on a `tool_use(s):{...}` object. Callers must verify a candidate decodes cleanly with validToolCallsEnvelope and strictToolCallsEnvelope.
func toolUsesArrayTailCandidates(s string) []tailRepairCandidate {
	trimmed := strings.TrimSpace(s)
	if toolUsesArrayStart.MatchString(trimmed) {
		var out []tailRepairCandidate
		if loc := toolUsesMissingBraceTail.FindStringSubmatchIndex(trimmed); loc != nil {
			out = append(out, tailRepairCandidate{fixed: trimmed[:loc[2]] + "}" + trimmed[loc[2]:], kind: "missing_brace"})
		}
		if loc := toolUsesExtraBraceTail.FindStringSubmatchIndex(trimmed); loc != nil {
			out = append(out, tailRepairCandidate{fixed: trimmed[:loc[2]] + trimmed[loc[3]:], kind: "extra_brace"})
		}
		if loc := toolUsesMissingBracketTail.FindStringSubmatchIndex(trimmed); loc != nil {
			out = append(out, tailRepairCandidate{fixed: trimmed[:loc[2]] + "]" + trimmed[loc[2]:], kind: "missing_bracket"})
		}
		return out
	}
	if toolUsesObjectStart.MatchString(trimmed) {
		if loc := toolUsesExtraBracketTail.FindStringSubmatchIndex(trimmed); loc != nil {
			return []tailRepairCandidate{{fixed: trimmed[:loc[2]] + trimmed[loc[3]:], kind: "extra_bracket"}}
		}
	}
	return nil
}

// strictToolCallsEnvelope verifies that raw is a single JSON object whose top-level keys are unique and limited to {"text", "tool_use", "tool_uses"} and whose tool call objects each have unique keys limited to {"name", "input"}. This prevents locally tail-repaired envelopes (especially extra_brace) from silently discarding unknown or duplicate keys smuggled by an unescaped quote inside a tool input.
func strictToolCallsEnvelope(raw string) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seenTop := make(map[string]struct{}, 3)
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := kTok.(string)
		if !ok {
			return false
		}
		if _, dup := seenTop[key]; dup {
			return false
		}
		seenTop[key] = struct{}{}
		switch key {
		case "text":
			var s string
			if err := dec.Decode(&s); err != nil {
				return false
			}
		case "tool_use", "tool_uses":
			var rawCalls json.RawMessage
			if err := dec.Decode(&rawCalls); err != nil {
				return false
			}
			if !strictRawToolCalls(rawCalls) {
				return false
			}
		default:
			return false
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}

// validateStrictEnvelopeShapes rejects answer objects with unknown or duplicate
// keys in strict mode, so a reply cannot hide extra actions or fields that the
// historical decoder would silently ignore or overwrite.
func validateStrictEnvelopeShapes(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	for {
		var msg json.RawMessage
		err := dec.Decode(&msg)
		if err != nil {
			// Invalid trailing content is classified separately by the parser.
			return nil
		}
		if !strictToolCallsEnvelope(strings.TrimSpace(string(msg))) {
			return strictToolError(protocol.ReasonToolBatchRejected, protocol.StageTool,
				"strict mode rejected the tool batch: an answer object had unknown or duplicate fields; zero tool calls were delivered")
		}
	}
}

func strictRawToolCalls(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return true
	}
	switch trimmed[0] {
	case '{':
		return strictToolCallObject(trimmed)
	case '[':
		dec := json.NewDecoder(strings.NewReader(trimmed))
		tok, err := dec.Token()
		if err != nil || tok != json.Delim('[') {
			return false
		}
		for dec.More() {
			var elem json.RawMessage
			if err := dec.Decode(&elem); err != nil {
				return false
			}
			if !strictToolCallObject(string(elem)) {
				return false
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return false
		}
		_, err = dec.Token()
		return errors.Is(err, io.EOF)
	default:
		return false
	}
}

func strictToolCallObject(raw string) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]struct{}, 2)
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := kTok.(string)
		if !ok {
			return false
		}
		if _, dup := seen[key]; dup {
			return false
		}
		seen[key] = struct{}{}
		switch key {
		case "name":
			var name string
			if err := dec.Decode(&name); err != nil || strings.TrimSpace(name) == "" {
				return false
			}
		case "id":
			var id string
			if err := dec.Decode(&id); err != nil {
				return false
			}
		case "input":
			var rawInput json.RawMessage
			if err := dec.Decode(&rawInput); err != nil {
				return false
			}
			trimmed := strings.TrimSpace(string(rawInput))
			if trimmed != "" && trimmed != "null" {
				if _, err := decodeJSONMapUseNumber([]byte(trimmed)); err != nil {
					return false
				}
			}
		default:
			return false
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}

// repairToolEnvelopeMissingOuterBrace recovers a single missing final `}` at EOF on a complete tool envelope whose inner `tool_uses:[...]` array already closed with `]` or whose inner `tool_use(s):{...}` object already closed with `}`. Callers must run this only on end_turn without an unclosed code fence and verify the result decodes cleanly as one complete envelope with valid tool calls.
func repairToolEnvelopeMissingOuterBrace(s string) (fixed, kind string, ok bool) {
	trimmed := strings.TrimSpace(s)
	if toolUsesArrayStart.MatchString(trimmed) && strings.HasSuffix(trimmed, "]") {
		return trimmed + "}", "missing_outer_brace", true
	}
	if toolUsesObjectStart.MatchString(trimmed) && strings.HasSuffix(trimmed, "}") {
		return trimmed + "}", "missing_outer_brace", true
	}
	return "", "", false
}

// hasUnclosedCodeFence reports whether raw starts with a markdown code fence that has no matching closing fence, which indicates truncated output rather than a complete envelope missing one outer brace.
func hasUnclosedCodeFence(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return false
	}
	body := strings.TrimPrefix(trimmed, "```")
	newline := strings.IndexByte(body, '\n')
	if newline < 0 {
		return true
	}
	return !strings.HasSuffix(strings.TrimSpace(body[newline+1:]), "```")
}

// validToolCallsEnvelope reports whether envelope holds at least one tool call whose name is non-empty and whose input is a JSON object (or omitted/null).
func validToolCallsEnvelope(envelope acpEnvelope) bool {
	calls, err := decodeEnvelopeToolCalls(envelope)
	if err != nil || len(calls) == 0 {
		return false
	}
	for _, tc := range calls {
		if strings.TrimSpace(tc.Name) == "" {
			return false
		}
		trimmed := strings.TrimSpace(string(tc.Input))
		if trimmed != "" && trimmed != "null" {
			var input map[string]any
			if json.Unmarshal([]byte(trimmed), &input) != nil {
				return false
			}
		}
	}
	return true
}

func parseAnswerDetail(raw string) ([]*genai.Part, answerParseDetail, error) {
	return parseAnswerDetailWithStop(raw, acp.StopReasonEndTurn)
}

func parseAnswerDetailWithStop(raw string, stopReason acp.StopReason) ([]*genai.Part, answerParseDetail, error) {
	return parseAnswerDetailWithOptions(raw, stopReason, answerParseOptions{})
}

func strictToolChoiceEmptyError(opts answerParseOptions) error {
	if opts.strict && (opts.toolChoiceMode == "any" || opts.toolChoiceMode == "tool") {
		return strictToolError(protocol.ReasonToolChoiceViolation, protocol.StageTool,
			fmt.Sprintf("strict mode requires at least one tool call because tool_choice is %q, but the answer contained none", opts.toolChoiceMode))
	}
	return nil
}

func parseAnswerDetailWithOptions(raw string, stopReason acp.StopReason, opts answerParseOptions) ([]*genai.Part, answerParseDetail, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, answerParseDetail{}, errEmptyACPAnswer
	}
	clean := stripCodeFence(raw)
	envelopes, complete, trailing, _ := decodeEnvelopes(clean)
	parsedSource := clean
	repairedTail := ""
	jsonRepairBefore, jsonRepairAfter := "", ""
	if len(envelopes) == 0 {
		// Models write literal newlines or tabs inside JSON strings, and backslashes that are no JSON escape (a regular expression's \. or \|, a Windows path); accept those before giving up on the envelope.
		repaired := repairJSONStrings(clean)
		var err error
		envelopes, complete, trailing, err = decodeEnvelopes(repaired)
		if len(envelopes) > 0 && repaired != clean {
			jsonRepairBefore, jsonRepairAfter = clean, repaired
			parsedSource = repaired
		}
		if len(envelopes) == 0 {
			var candidates []tailRepairCandidate
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				candidates = toolUsesArrayTailCandidates(repaired)
			} else if stopReason == acp.StopReasonEndTurn && !hasUnclosedCodeFence(raw) {
				if fixed, kind, ok := repairToolEnvelopeMissingOuterBrace(repaired); ok {
					candidates = []tailRepairCandidate{{fixed: fixed, kind: kind}}
				}
			}
			for _, cand := range candidates {
				if fixedEnvelopes, fixedComplete, fixedTrailing, fixedErr := decodeEnvelopes(cand.fixed); fixedErr == nil && fixedComplete && len(fixedEnvelopes) == 1 && validToolCallsEnvelope(fixedEnvelopes[0]) && strictToolCallsEnvelope(cand.fixed) {
					envelopes, complete, trailing, err = fixedEnvelopes, true, fixedTrailing, nil
					repairedTail = cand.kind
					jsonRepairBefore, jsonRepairAfter = repaired, cand.fixed
					parsedSource = cand.fixed
					break
				}
			}
		}
		if len(envelopes) == 0 && (toolUseStart.MatchString(clean) || toolUseStart.MatchString(repaired)) {
			return nil, answerParseDetail{}, &malformedToolUseError{cause: err, snippet: syntaxErrorSnippet(repaired, err)}
		}
	}
	if len(envelopes) == 0 && textEnvelopePrefix.MatchString(clean) {
		if toolKeyAfterText.MatchString(clean) {
			// The text before a tool call holds an unescaped quote; only the model can tell where its tool call starts.
			return nil, answerParseDetail{}, &malformedToolUseError{cause: errors.New("a quote inside the text is not escaped")}
		}
		if text, ok := textWithStrayQuotes(clean); ok {
			acpLogger.Warn("Antigravity left quotes unescaped in its text; reading them as part of the text")
			if err := strictToolChoiceEmptyError(opts); err != nil {
				return nil, answerParseDetail{}, err
			}
			return []*genai.Part{{Text: text}}, answerParseDetail{exact: true}, nil
		}
	}
	if len(envelopes) == 0 {
		plainProse, noEnvelopeKind := classifyNoEnvelope(raw)
		if err := strictToolChoiceEmptyError(opts); err != nil {
			return nil, answerParseDetail{}, err
		}
		return []*genai.Part{{Text: raw}}, answerParseDetail{inexactReason: "no_envelope", plainProse: plainProse, noEnvelopeKind: noEnvelopeKind}, nil
	}
	if opts.strict && len(envelopes) > 1 {
		return nil, answerParseDetail{}, strictToolError(protocol.ReasonMultipleEnvelopes, protocol.StageTool,
			fmt.Sprintf("strict mode rejected the tool batch: the answer had %d separate top-level JSON objects; zero tool calls were delivered", len(envelopes)))
	}
	if opts.strict {
		if err := validateStrictEnvelopeShapes(parsedSource); err != nil {
			return nil, answerParseDetail{}, err
		}
	}
	if len(envelopes) == 1 && !complete && len(envelopes[0].ToolUse) == 0 && len(envelopes[0].ToolUses) == 0 && textEnvelopePrefix.MatchString(clean) {
		if toolKeyAfterText.MatchString(clean) || toolUseStart.MatchString(trailing) {
			// An unescaped "}" inside the text closed the first object early before a tool call; only the model can tell where its tool call starts.
			return nil, answerParseDetail{}, &malformedToolUseError{cause: errors.New("a quote inside the text is not escaped")}
		}
		if textEnvelopeEnd.MatchString(trailing) && !hasEmbeddedToolUse(trailing) && hasUnmatchedFinalBrace(trailing) && !endsWithValidJSONObject(trailing) {
			if text, ok := textWithStrayQuotes(clean); ok {
				acpLogger.Warn("Antigravity left quotes unescaped in its text; reading them as part of the text")
				if err := strictToolChoiceEmptyError(opts); err != nil {
					return nil, answerParseDetail{}, err
				}
				return []*genai.Part{{Text: text}}, answerParseDetail{exact: true, envelopeKind: "text"}, nil
			}
		}
	}
	detail := answerParseDetail{exact: complete && len(envelopes) == 1, repairedTail: repairedTail}
	if repairedTail != "" {
		detail.tailBefore, detail.tailAfter = jsonRepairBefore, jsonRepairAfter
		// The tail repair already accounts for the pre-repair text; do not
		// report the JSON string normalization separately as a second repair.
		jsonRepairBefore, jsonRepairAfter = "", ""
	}
	if jsonRepairBefore != "" && jsonRepairAfter != "" && jsonRepairBefore != jsonRepairAfter {
		detail.jsonBefore, detail.jsonAfter = jsonRepairBefore, jsonRepairAfter
	}
	if len(envelopes) > 1 {
		detail.inexactReason = "multiple_envelopes"
		detail.mergedObjects = len(envelopes) - 1
	} else if !complete {
		if opts.strict {
			trimmedTrailing := strings.TrimSpace(trailing)
			if trimmedTrailing != "" {
				return nil, answerParseDetail{}, strictToolError(protocol.ReasonTrailingContent, protocol.StageTool,
					fmt.Sprintf("strict mode rejected the tool batch: %d bytes of unexplained trailing content followed the answer object (kind %s); zero tool calls were delivered", len(trimmedTrailing), classifyTrailing(trimmedTrailing)))
			}
			return nil, answerParseDetail{}, strictToolError(protocol.ReasonTrailingContent, protocol.StageTool,
				"strict mode rejected the tool batch: the answer object was followed by incomplete trailing content")
		}
		if trailing == "}" || trailing == "}}" {
			// 1-2 stray closing braces after one complete envelope drop no text or tool call; keep the session reusable.
			detail.exact = true
			detail.extraBraces = len(trailing)
		} else if (trailing == "]}" || trailing == "]") && validToolCallsEnvelope(envelopes[0]) {
			// A stray ] or ]} after one complete tool envelope (e.g. an input-first tool_uses object closed as if it were an array) drops nothing; keep the session reusable.
			detail.exact = true
			detail.extraClosing = trailing
		} else {
			detail.inexactReason = "trailing_after_envelope"
			detail.trailingBytes = len(trailing)
			detail.trailingKind = classifyTrailing(trailing)
		}
	}
	var texts []string
	var calls []*genai.Part
	explicitIDs := map[string]bool{}
	keyIDs := map[string][]string{}
	for _, envelope := range envelopes {
		if envelope.Text != "" && !slices.Contains(texts, envelope.Text) {
			texts = append(texts, envelope.Text)
		}
		rawCalls, err := decodeEnvelopeToolCalls(envelope)
		if err != nil {
			return nil, answerParseDetail{}, &malformedToolUseError{cause: err}
		}
		if len(rawCalls) == 0 {
			continue
		}
		detail.inputCalls += len(rawCalls)
		if len(calls) > 0 {
			for _, dropped := range rawCalls {
				var input map[string]any
				if len(dropped.Input) > 0 && string(dropped.Input) != "null" {
					input, _ = decodeJSONMapUseNumber(dropped.Input)
					restoreBackslashLetters(input)
				}
				if !hasMatchingCall(calls, dropped.Name, input) {
					acpLogger.Warn("Antigravity answered with tool calls in more than one JSON object; only the first object's calls are run", "first", calls[0].FunctionCall.Name, "dropped", dropped.Name)
				}
				detail.droppedCalls++
			}
			continue
		}
		for _, tc := range rawCalls {
			if strings.TrimSpace(tc.Name) == "" {
				if opts.strict {
					return nil, answerParseDetail{}, strictToolError(protocol.ReasonToolBatchRejected, protocol.StageTool, "strict mode rejected the tool batch: a tool call had no name; zero tool calls were delivered")
				}
				return nil, answerParseDetail{}, errors.New("Antigravity ACP returned a tool call without a name")
			}
			var input map[string]any
			if trimmed := strings.TrimSpace(string(tc.Input)); trimmed != "" && trimmed != "null" {
				decoded, err := decodeJSONMapUseNumber([]byte(trimmed))
				if err != nil {
					if opts.strict {
						return nil, answerParseDetail{}, strictToolError(protocol.ReasonToolBatchRejected, protocol.StageTool, "strict mode rejected the tool batch: a tool input was not a JSON object")
					}
					return nil, answerParseDetail{}, fmt.Errorf("decode Antigravity ACP tool call: %w", err)
				}
				input = decoded
				if !opts.strict {
					// Compatibility keeps the historical heuristic for
					// under-escaped \b/\f; strict preserves decoded string content.
					restoreBackslashLetters(input)
				}
			}
			if opts.strict {
				if tc.ID != "" {
					if explicitIDs[tc.ID] {
						return nil, answerParseDetail{}, strictToolError(protocol.ReasonDuplicateToolCall, protocol.StageTool,
							"strict mode rejected the tool batch: two tool calls used the same explicit call ID; zero tool calls were delivered")
					}
					explicitIDs[tc.ID] = true
				}
				argsKey := tc.Name + "\x00" + canonicalJSON(input)
				duplicate := false
				if prior := keyIDs[argsKey]; len(prior) > 0 {
					duplicate = true
					if tc.ID != "" {
						distinct := true
						for _, pid := range prior {
							if pid == "" || pid == tc.ID {
								distinct = false
								break
							}
						}
						if distinct {
							duplicate = false
						}
					}
				}
				if duplicate {
					return nil, answerParseDetail{}, strictToolError(protocol.ReasonDuplicateToolCall, protocol.StageTool,
						"strict mode rejected the tool batch: the answer repeated an identical tool call without distinct explicit call IDs; zero tool calls were delivered")
				}
				keyIDs[argsKey] = append(keyIDs[argsKey], tc.ID)
				callID := tc.ID
				if callID == "" {
					// Deterministic local ID: retries, non-stream and stream
					// deliveries of the same logical call derive the same
					// external tool ID.
					callID = fmt.Sprintf("acp_tool_%d_%s", len(calls), protocol.Digest(tc.Name + "\x00" + canonicalJSON(input))[:16])
				}
				calls = append(calls, &genai.Part{FunctionCall: &genai.FunctionCall{ID: callID, Name: tc.Name, Args: input}})
				continue
			}
			if hasMatchingCall(calls, tc.Name, input) {
				detail.exact = false
				if detail.inexactReason == "" {
					detail.inexactReason = "duplicate_tool_call"
				}
				detail.droppedCalls++
				acpLogger.Warn("Antigravity repeated an identical tool call in tool_uses; duplicate dropped", "tool", tc.Name)
				continue
			}
			calls = append(calls, &genai.Part{FunctionCall: &genai.FunctionCall{ID: "acp_tool_" + rand.Text(), Name: tc.Name, Args: input}})
		}
	}
	detail.keptCalls = len(calls)
	if len(envelopes) > 1 {
		acpLogger.Warn("Antigravity answered with more than one JSON object; they were merged", "objects", len(envelopes))
	}
	if opts.strict {
		if err := validateStrictParsedCalls(calls, opts); err != nil {
			return nil, answerParseDetail{}, err
		}
		if len(calls) == 0 {
			if err := strictToolChoiceEmptyError(opts); err != nil {
				return nil, answerParseDetail{}, err
			}
		}
	}
	var parts []*genai.Part
	if len(texts) > 0 {
		parts = append(parts, &genai.Part{Text: strings.Join(texts, "\n\n")})
	}
	parts = append(parts, calls...)
	if len(parts) == 0 {
		if opts.strict {
			return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonEmptyAnswer, protocol.StageTermination, false, 502, "api_error",
				"strict mode did not report normal completion for an answer with neither text nor a tool call")
		}
		return nil, answerParseDetail{}, errors.New("Antigravity ACP returned neither text nor a tool call")
	}
	if len(calls) > 0 {
		detail.envelopeKind = "tool"
	} else {
		detail.envelopeKind = "text"
	}
	return parts, detail, nil
}

// validateStrictParsedCalls enforces tool_choice and final tool declarations on
// the whole parsed batch before any tool block is returned.
func validateStrictParsedCalls(calls []*genai.Part, opts answerParseOptions) error {
	switch opts.toolChoiceMode {
	case "none":
		if len(calls) > 0 {
			return strictToolError(protocol.ReasonToolChoiceViolation, protocol.StageTool,
				fmt.Sprintf("strict mode rejected %d tool call(s): tool_choice is none, so no tool may be called", len(calls)))
		}
		return nil
	case "any", "tool":
		if len(calls) == 0 {
			return strictToolChoiceEmptyError(opts)
		}
	}
	for _, part := range calls {
		if part == nil || part.FunctionCall == nil {
			continue
		}
		name := part.FunctionCall.Name
		if !opts.hasTools {
			return strictToolError(protocol.ReasonToolNotOffered, protocol.StageTool,
				fmt.Sprintf("strict mode rejected tool call %q: no tools were declared for this request", name))
		}
		if opts.toolChoiceMode == "tool" && name != opts.toolChoiceTarget {
			return strictToolError(protocol.ReasonToolChoiceViolation, protocol.StageTool,
				fmt.Sprintf("strict mode rejected tool call %q: tool_choice requires only %q", name, opts.toolChoiceTarget))
		}
		if _, ok := opts.names[name]; !ok {
			return strictToolError(protocol.ReasonToolNotOffered, protocol.StageTool,
				fmt.Sprintf("strict mode rejected tool call %q: it is not among the final tool declarations for this request", name))
		}
		if schema, ok := opts.schemas[name]; ok && schema != nil {
			args := part.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			if err := translate.ValidateToolArgsSchema(name, args, schema); err != nil {
				return strictToolError(protocol.ReasonToolBatchRejected, protocol.StageTool,
					fmt.Sprintf("strict mode rejected the tool batch: %v; zero tool calls were delivered", err))
			}
		}
	}
	return nil
}

func hasMatchingCall(calls []*genai.Part, name string, input map[string]any) bool {
	for _, existing := range calls {
		if existing.FunctionCall != nil && existing.FunctionCall.Name == name && sameJSON(existing.FunctionCall.Args, input) {
			return true
		}
	}
	return false
}

var (
	// textEnvelopeEnd is the closing quote and brace that end a {"text": ...} answer.
	textEnvelopeEnd = regexp.MustCompile(`"\s*\}\s*$`)
	// toolKeyAfterText is a "tool_use" or "tool_uses" key following a string, as after the text of an envelope with tool calls.
	toolKeyAfterText = regexp.MustCompile(`"\s*,\s*"tool_uses?"\s*:`)
)

// textWithStrayQuotes reads a {"text": ...} answer that is not JSON because the model left quotes in its text unescaped. The text is only shown, so the quotes are resolved here instead of asking the model to write the whole answer again: the quote that ends the string is the last one, right before the closing brace at the end of the answer. ok is false when clean is not such an answer, for example when it was cut off.
func textWithStrayQuotes(clean string) (string, bool) {
	head := textEnvelopePrefix.FindStringIndex(clean)
	end := textEnvelopeEnd.FindStringIndex(clean)
	if head == nil || end == nil || end[0] < head[1] {
		return "", false
	}
	text, err := decodeJSONStringBody(clean[head[1]:end[0]])
	return text, err == nil
}

// hasEmbeddedToolUse reports whether s contains an unescaped {"tool_use": or {"tool_uses": envelope start.
func hasEmbeddedToolUse(s string) bool {
	for i := strings.IndexByte(s, '{'); i >= 0; i = nextByte(s, i, '{') {
		if toolUseStart.MatchString(s[i:]) {
			return true
		}
	}
	return false
}

// hasUnmatchedFinalBrace reports whether the last '}' in s is not matched by an earlier '{' in s (scanning right-to-left). In a {"text":"..."} answer split early by an unescaped "}", the final '}' closes the outer envelope so brace depth stays > 0 back to index 0; in trailing prose ending with a braced expression such as Foo{Bar: "baz"}, {"k":"v"}, or ${FOO:-"bar"}, depth reaches 0 at its opening '{'.
func hasUnmatchedFinalBrace(s string) bool {
	end := strings.LastIndexByte(s, '}')
	if end < 0 {
		return false
	}
	depth := 0
	for i := end; i >= 0; i-- {
		switch s[i] {
		case '}':
			depth++
		case '{':
			depth--
			if depth == 0 {
				return false
			}
		}
	}
	return depth > 0
}

// endsWithValidJSONObject reports whether any suffix of s starting at '{' is a valid standalone JSON object (also tolerating stray backslashes via repairJSONStrings). This guards against trailing prose ending with an inline JSON object whose string values themselves contain '}', e.g. {"k":"a}b"}.
func endsWithValidJSONObject(s string) bool {
	for i := strings.IndexByte(s, '{'); i >= 0; i = nextByte(s, i, '{') {
		sub := s[i:]
		if json.Valid([]byte(sub)) || json.Valid([]byte(repairJSONStrings(sub))) {
			return true
		}
	}
	return false
}

// decodeEnvelopes reads the JSON objects at the start of s, one after another. complete is false when something other than another object follows them; trailing is the trimmed remainder after the last decoded object, and err says what failed.
func decodeEnvelopes(s string) ([]acpEnvelope, bool, string, error) {
	decoder := json.NewDecoder(strings.NewReader(s))
	var envelopes []acpEnvelope
	var endOffset int64
	for {
		var envelope acpEnvelope
		err := decoder.Decode(&envelope)
		if errors.Is(err, io.EOF) {
			return envelopes, true, "", nil
		}
		if err != nil {
			trailing := ""
			if len(envelopes) > 0 && endOffset >= 0 && int(endOffset) <= len(s) {
				trailing = strings.TrimSpace(s[endOffset:])
			}
			return envelopes, false, trailing, err
		}
		envelopes = append(envelopes, envelope)
		endOffset = decoder.InputOffset()
	}
}

// classifyTrailing summarizes the structural shape of trailing text after an envelope without logging prompt content.
func classifyTrailing(rest string) string {
	if rest == "" {
		return ""
	}
	allClosing := true
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '}', ']', ' ', '\t', '\r', '\n':
		default:
			allClosing = false
		}
	}
	if allClosing {
		return "closing_punct"
	}
	if strings.HasPrefix(rest, "```") {
		return "fence"
	}
	if rest[0] == '{' || rest[0] == '[' {
		return "brace_open"
	}
	return "text"
}

// restoreBackslashLetters turns control characters in a tool call's input that a model writes only by escaping too little back into the \b and \f it wrote. JSON reads \b as a backspace, which no tool input means, but a model writes it for a regular expression's word boundary. A form feed is restored only in a command, where Claude Code refuses it as hiding text from the approval dialog: a file can hold real form feeds, which an edit or a write must keep.
func restoreBackslashLetters(input map[string]any) {
	for key, value := range input {
		input[key] = restoreBackspaces(value)
	}
	if command, ok := input["command"].(string); ok {
		input["command"] = strings.ReplaceAll(command, "\f", `\f`)
	}
}

func restoreBackspaces(value any) any {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, "\b", `\b`)
	case map[string]any:
		for key, item := range v {
			v[key] = restoreBackspaces(item)
		}
	case []any:
		for i, item := range v {
			v[i] = restoreBackspaces(item)
		}
	}
	return value
}

// sameJSON reports whether two decoded values encode to the same JSON; map keys are encoded in sorted order.
func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

// answerToolNames are the tools the model may call in this request: those Claude Code offered, narrowed to the allowed ones, or none when function calling is off.
func answerToolNames(req translate.Request) map[string]struct{} {
	if req.Config == nil || len(req.Config.Tools) == 0 {
		return nil
	}
	var allowed []string
	if tc := req.Config.ToolConfig; tc != nil && tc.FunctionCallingConfig != nil {
		if tc.FunctionCallingConfig.Mode == genai.FunctionCallingConfigModeNone {
			return nil
		}
		allowed = tc.FunctionCallingConfig.AllowedFunctionNames
	}
	names := make(map[string]struct{})
	for _, tool := range req.Config.Tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl != nil && decl.Name != "" && (len(allowed) == 0 || slices.Contains(allowed, decl.Name)) {
				names[decl.Name] = struct{}{}
			}
		}
	}
	return names
}

// toolEnvelopeStart matches the start of a {"tool_use": ...}, {"tool_uses": ...}, or {"text": ..., "tool_use(s)": ...} envelope anywhere in an answer.
var toolEnvelopeStart = regexp.MustCompile(`^\{\s*"(?:tool_uses?|text)"\s*:`)

// isPartialEnvelopeStart reports whether s may still become toolEnvelopeStart when more chunks arrive.
func isPartialEnvelopeStart(s string) bool {
	if !strings.HasPrefix(s, "{") {
		return false
	}
	rest := strings.TrimLeftFunc(s[1:], unicode.IsSpace)
	if rest == "" {
		return true
	}
	for _, key := range []string{`"tool_use"`, `"tool_uses"`, `"text"`} {
		if strings.HasPrefix(key, rest) {
			return true
		}
		if after, ok := strings.CutPrefix(rest, key); ok && strings.TrimSpace(after) == "" {
			return true
		}
	}
	return false
}

// toolUseAfterProse recognizes an answer of plain text followed by a complete tool envelope that runs to the end of the answer and calls only offered tools, with whatever separates the two. A fenced or inline example does not qualify, since the closing fence or backtick follows the envelope. It only leads to a rewrite: a call taken out of prose is never run, because the model may have meant an example.
func toolUseAfterProse(raw string, names map[string]struct{}) bool {
	if len(names) == 0 {
		return false
	}
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune("{`", rune(s[0])) {
		return false
	}
	for i := strings.IndexByte(s, '{'); i >= 0; i = nextByte(s, i, '{') {
		if toolEnvelopeStart.MatchString(s[i:]) && offeredToolEnvelope(s[i:], names) {
			return true
		}
	}
	return false
}

// nextByte returns the index of the next c after index i in s, or -1.
func nextByte(s string, i int, c byte) int {
	if j := strings.IndexByte(s[i+1:], c); j >= 0 {
		return i + 1 + j
	}
	return -1
}

// offeredToolEnvelope reports whether s is exactly one JSON object with tool_use or tool_uses (and optionally a string text field) whose calls all name offered tools and carry an object input.
func offeredToolEnvelope(s string, names map[string]struct{}) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &fields) != nil {
		if json.Unmarshal([]byte(repairJSONStrings(s)), &fields) != nil {
			return false
		}
	}
	if len(fields) == 0 {
		return false
	}
	for k, v := range fields {
		switch k {
		case "text":
			var text string
			if json.Unmarshal(v, &text) != nil {
				return false
			}
		case "tool_use", "tool_uses":
		default:
			return false
		}
	}
	var calls []acpToolCall
	for _, key := range []string{"tool_use", "tool_uses"} {
		rawCalls, ok := fields[key]
		if !ok {
			continue
		}
		decoded, err := decodeRawToolCalls(rawCalls)
		if err != nil {
			return false
		}
		calls = append(calls, decoded...)
	}
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		if _, offered := names[call.Name]; !offered || !strings.HasPrefix(strings.TrimSpace(string(call.Input)), "{") {
			return false
		}
	}
	return true
}

// plainSafeEnd returns how much of plain answer text t can be shown now when tools are offered: everything before a "{" that starts, or may still start, a tool envelope. What follows waits for the final parse, so a tool call after prose never reaches the screen.
func plainSafeEnd(t string) int {
	for i := strings.IndexByte(t, '{'); i >= 0; i = nextByte(t, i, '{') {
		if isPartialEnvelopeStart(t[i:]) {
			return i
		}
		if !toolEnvelopeStart.MatchString(t[i:]) {
			continue
		}
		if closedNonToolTextObject(t[i:]) {
			continue
		}
		return i
	}
	return len(t)
}

// closedNonToolTextObject reports whether s starts with a complete JSON object that has no tool_use or tool_uses field, so streaming does not hold plain prose past an inline {"text":"..."} example. Like offeredToolEnvelope it falls back to repairJSONStrings, so an example with a stray backslash (a Windows path) is released as soon as it closes rather than at the end of the turn.
func closedNonToolTextObject(s string) bool {
	var fields map[string]json.RawMessage
	if json.NewDecoder(strings.NewReader(s)).Decode(&fields) != nil {
		fields = nil
		if json.NewDecoder(strings.NewReader(repairJSONStrings(s))).Decode(&fields) != nil {
			return false
		}
	}
	_, hasTool := fields["tool_use"]
	_, hasTools := fields["tool_uses"]
	return !hasTool && !hasTools
}

// acpAnswerParts is parseAnswer for a finished prompt: a refusal may legitimately come with no text, and a tool call cut off by the output limit is passed on as text with that stop reason, since writing it again would run into the same limit.
func acpAnswerParts(raw string, result acp.PromptResponse, names map[string]struct{}) ([]*genai.Part, bool, error) {
	parts, detail, err := acpAnswerPartsDetail(raw, result, names)
	return parts, detail.exact, err
}

func acpAnswerPartsDetail(raw string, result acp.PromptResponse, names map[string]struct{}) ([]*genai.Part, answerParseDetail, error) {
	return acpAnswerPartsDetailWithOptions(raw, result, names, answerParseOptions{names: names})
}

func acpAnswerPartsDetailWithOptions(raw string, result acp.PromptResponse, names map[string]struct{}, opts answerParseOptions) ([]*genai.Part, answerParseDetail, error) {
	if opts.names == nil {
		opts.names = names
	}
	switch result.StopReason {
	case "":
		return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error",
			"upstream gave no terminal stop reason; the answer is not reported as normally completed")
	case acp.StopReasonCancelled:
		return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonUpstreamCancelled, protocol.StageTermination, false, 502, "api_error",
			"upstream cancelled the prompt; the answer is not reported as normally completed")
	case acp.StopReasonEndTurn:
	case acp.StopReasonMaxTokens:
		if opts.strict {
			return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonUpstreamTruncated, protocol.StageTermination, false, 502, "api_error",
				"strict mode rejected a truncated upstream answer (stop reason max_tokens); no tool batch was delivered and the answer is not complete")
		}
	case acp.StopReasonRefusal:
		if opts.strict {
			return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonUpstreamRefused, protocol.StageTermination, false, 502, "api_error",
				"strict mode reports an upstream refusal as a failure distinct from normal completion")
		}
	default:
		return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonMissingTerminal, protocol.StageTermination, false, 502, "api_error",
			fmt.Sprintf("upstream gave unrecognized terminal stop reason %q; the answer is not reported as normally completed", result.StopReason))
	}
	if result.StopReason == acp.StopReasonEndTurn && toolUseAfterProse(raw, names) {
		if opts.strict {
			return nil, answerParseDetail{}, strictToolError(protocol.ReasonToolBatchRejected, protocol.StageTool,
				"strict mode rejected the tool batch: a tool call was written after plain text instead of inside the envelope; zero tool calls were delivered")
		}
		return nil, answerParseDetail{}, &malformedToolUseError{cause: errors.New("tool call written after plain text"), afterProse: true}
	}
	parts, detail, err := parseAnswerDetailWithOptions(raw, result.StopReason, opts)
	if errors.Is(err, errEmptyACPAnswer) && result.StopReason == acp.StopReasonRefusal {
		if opts.strict {
			return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonUpstreamRefused, protocol.StageTermination, false, 502, "api_error",
				"strict mode reports an upstream refusal as a failure distinct from normal completion")
		}
		return nil, answerParseDetail{}, nil
	}
	if errors.Is(err, errEmptyACPAnswer) && opts.strict {
		return nil, answerParseDetail{}, protocol.Errorf(protocol.ReasonEmptyAnswer, protocol.StageTermination, false, 502, "api_error",
			"strict mode rejected an empty upstream answer; it is not reported as a normal completion")
	}
	if malformed := (*malformedToolUseError)(nil); errors.As(err, &malformed) && result.StopReason == acp.StopReasonMaxTokens {
		acpLogger.Warn("Antigravity reached its output limit inside a tool call; passing it on as text")
		return []*genai.Part{{Text: raw}}, answerParseDetail{inexactReason: "max_tokens"}, nil
	}
	return parts, detail, err
}

func stripCodeFence(raw string) string {
	clean := strings.TrimSpace(raw)
	if strings.HasPrefix(clean, "```") {
		clean = strings.TrimPrefix(clean, "```")
		if newline := strings.IndexByte(clean, '\n'); newline >= 0 {
			clean = clean[newline+1:]
		}
		clean = strings.TrimSuffix(strings.TrimSpace(clean), "```")
	}
	return clean
}

// repairJSONStrings makes the string literals of almost-JSON valid: it escapes raw control characters, and doubles every backslash that does not start a JSON escape, so that it reads as the backslash the model meant (a regular expression's \. or \|, a Windows path's C:\users). Valid escapes, and everything outside string literals, are left alone.
func repairJSONStrings(s string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString && c == '\\':
			if n := jsonEscapeLength(s[i:]); n > 0 {
				out.WriteString(s[i : i+n])
				i += n - 1
				continue
			}
			out.WriteString(`\\`)
			continue
		case c == '"':
			inString = !inString
		case inString && c < 0x20:
			out.WriteString(controlEscape(c))
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

// jsonEscapeLength returns the length of the JSON escape sequence at the start of s, or 0 when s does not start with one.
func jsonEscapeLength(s string) int {
	if len(s) < 2 {
		return 0
	}
	switch s[1] {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return 2
	case 'u':
		if len(s) >= 6 && isHex(s[2:6]) {
			return 6
		}
	}
	return 0
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune("0123456789abcdefABCDEF", rune(s[i])) {
			return false
		}
	}
	return true
}

func controlEscape(c byte) string {
	switch c {
	case '\n':
		return `\n`
	case '\r':
		return `\r`
	case '\t':
		return `\t`
	}
	return fmt.Sprintf(`\u%04x`, c)
}

// acpTextChunk is one streamed piece of answer text.
func acpTextChunk(text string, usage *genai.GenerateContentResponseUsageMetadata) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates:    []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}}}},
		UsageMetadata: usage,
	}
}

// acpThoughtChunk is one streamed piece of internal reasoning text.
func acpThoughtChunk(text string, usage *genai.GenerateContentResponseUsageMetadata) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates:    []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text, Thought: true}}}}},
		UsageMetadata: usage,
	}
}

// acpFinalResponse carries the remaining parts with agy's stop reason and token usage. ACP reports output tokens including reasoning (totalTokens = inputTokens + outputTokens), so they are passed as candidate tokens only.
func acpFinalResponse(parts []*genai.Part, result acp.PromptResponse) *genai.GenerateContentResponse {
	finish := genai.FinishReasonStop
	switch result.StopReason {
	case acp.StopReasonMaxTokens:
		finish = genai.FinishReasonMaxTokens
	case acp.StopReasonRefusal:
		finish = genai.FinishReasonSafety
	}
	resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content:      &genai.Content{Role: genai.RoleModel, Parts: parts},
		FinishReason: finish,
	}}}
	if u := result.Usage; u != nil {
		meta := &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     int32(promptTokens(u)),
			CandidatesTokenCount: int32(u.OutputTokens),
		}
		if u.CachedReadTokens != nil {
			meta.CachedContentTokenCount = int32(*u.CachedReadTokens)
		}
		resp.UsageMetadata = meta
	}
	return resp
}

// promptTokens is the whole prompt agy read. Its inputTokens leave out the tokens read from cache, which in a continued session are most of the conversation; Gemini's prompt token count, which Claude Code sizes its context from, includes them.
func promptTokens(u *acp.Usage) int64 {
	tokens := u.InputTokens
	if u.CachedReadTokens != nil {
		tokens += *u.CachedReadTokens
	}
	return tokens
}

// ---- streaming ----

// textEnvelopePrefix matches the start of a {"text": "..."} answer, optionally inside a code fence. partialTextEnvelope matches input that is still a prefix of such a start, so the decision waits for more chunks. Both are anchored RE2 expressions and run in linear time.
var (
	textEnvelopePrefix  = regexp.MustCompile("^\\s*(?:```(?:json)?\\s*)?\\{\\s*\"text\"\\s*:\\s*\"")
	partialTextEnvelope = regexp.MustCompile("^\\s*(?:`{1,3}(?:j(?:s(?:o(?:n)?)?)?)?\\s*)?(?:\\{\\s*(?:\"(?:t(?:e(?:x(?:t(?:\"\\s*(?::\\s*)?)?)?)?)?)?)?)?$")
)

type envelopeMode int

const (
	envelopeUndecided envelopeMode = iota
	// envelopeText streams the decoded string value of a {"text": ...} answer.
	envelopeText
	// envelopePlain streams an answer that ignored the JSON format verbatim, exactly as parseAnswer would return it.
	envelopePlain
	// envelopeBuffered holds the answer (a tool call, or a JSON shape that cannot be streamed safely) until the prompt ends.
	envelopeBuffered
	// envelopeDone means the text value has been streamed completely, or streaming stopped at malformed input.
	envelopeDone
)

// envelopeDecoder turns answer chunks into text deltas as early as the envelope allows. The complete answer is still parsed at the end, which stays authoritative for tool calls.
type envelopeDecoder struct {
	raw              strings.Builder
	mode             envelopeMode
	pos              int
	emitted          strings.Builder
	answer           []*genai.Part
	exact            bool
	inexactReason    string
	plainProse       bool
	noEnvelopeKind   string
	streamedMismatch bool
	extraBraces      int
	extraClosing     string
	repairedTail     string
	tailBefore       string
	tailAfter        string
	jsonBefore       string
	jsonAfter        string
	trailingBytes    int
	trailingKind     string
	envelopeKind     string
	inputCalls       int
	keptCalls        int
	droppedCalls     int
	mergedObjects    int
	parseOpts        answerParseOptions
	toolNames        map[string]struct{}
	strict           bool
}

// feed adds a chunk and returns the text that can be shown now.
func (d *envelopeDecoder) feed(chunk string) string {
	d.raw.WriteString(chunk)
	s := d.raw.String()
	if d.mode == envelopeUndecided {
		trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
		switch {
		case trimmed == "":
			return ""
		case strings.HasPrefix(agyErrorMark, trimmed) && trimmed != agyErrorMark:
			return ""
		case strings.HasPrefix(trimmed, agyErrorMark):
			// Possibly agy's error line, which prompt turns into an error once the turn ends; streaming it would show it as the model's answer first.
			d.mode = envelopeBuffered
		case trimmed[0] != '{' && trimmed[0] != '`':
			d.mode = envelopePlain
		case textEnvelopePrefix.MatchString(s):
			d.mode = envelopeText
			d.pos = textEnvelopePrefix.FindStringIndex(s)[1]
		case partialTextEnvelope.MatchString(s):
			return ""
		default:
			// A tool call, another key first, or a fence around something else.
			d.mode = envelopeBuffered
		}
	}
	var delta string
	switch d.mode {
	case envelopePlain:
		end := len(s)
		if len(d.toolNames) > 0 {
			end = d.pos + plainSafeEnd(s[d.pos:])
		}
		delta = s[d.pos:end]
		d.pos = end
	case envelopeText:
		delta = d.decodeText(s)
	}
	d.emitted.WriteString(delta)
	return delta
}

// decodeText decodes the string value from d.pos up to the last point where no escape sequence is cut off, and stops at its closing quote.
func (d *envelopeDecoder) decodeText(s string) string {
	end, closed := d.pos, false
scan:
	for end < len(s) {
		switch s[end] {
		case '"':
			// A quote ends the text only where a closing brace or the comma before a tool call can follow it; any other quote is one the model did not escape. Hold it until the next character decides.
			next := strings.TrimLeftFunc(s[end+1:], unicode.IsSpace)
			if next == "" {
				break scan
			}
			if next[0] != '}' && next[0] != ',' {
				end++
				continue
			}
			closed = true
			break scan
		case '\\':
			n := escapeLength(s[end:])
			if n == 0 {
				break scan
			}
			end += n
		default:
			end++
		}
	}
	text, err := decodeJSONStringBody(s[d.pos:end])
	if err != nil {
		d.mode = envelopeDone
		return ""
	}
	d.pos = end
	if closed {
		d.mode = envelopeDone
	}
	return text
}

// escapeLength returns the length of the escape sequence at the start of s, or 0 when it is not complete yet. A backslash that starts no JSON escape counts as itself and the character after it, which decodeJSONStringBody keeps as written. A UTF-16 high surrogate is kept with the low surrogate that follows it so the pair decodes to one character.
func escapeLength(s string) int {
	if len(s) < 2 {
		return 0
	}
	if s[1] != 'u' {
		return 2
	}
	if !isHex(s[2:min(len(s), 6)]) {
		return 2
	}
	if len(s) < 6 {
		return 0
	}
	code, err := strconv.ParseUint(s[2:6], 16, 16)
	if err != nil || code < 0xD800 || code > 0xDBFF {
		return 6
	}
	if len(s) < 8 {
		return 0
	}
	if s[6:8] != `\u` {
		return 6
	}
	if len(s) < 12 {
		return 0
	}
	return 12
}

// decodeJSONStringBody decodes the inside of a JSON string literal the way parseAnswer does, accepting raw control characters, stray backslashes and quotes the model did not escape; the caller has already found where the string ends.
func decodeJSONStringBody(body string) (string, error) {
	var quoted strings.Builder
	quoted.WriteByte('"')
	for i := 0; i < len(body); i++ {
		switch {
		case body[i] == '\\' && i+1 < len(body):
			quoted.WriteString(body[i : i+2])
			i++
		case body[i] == '\\':
			quoted.WriteString(`\\`)
		case body[i] == '"':
			quoted.WriteString(`\"`)
		default:
			quoted.WriteByte(body[i])
		}
	}
	quoted.WriteByte('"')
	var text string
	err := json.Unmarshal([]byte(repairJSONStrings(quoted.String())), &text)
	return text, err
}

// finish parses the complete answer and returns the parts not streamed yet: the rest of the text, if any, and any tool calls. The whole answer is kept in answer, and exact reports whether it was one clean envelope matching any text already streamed to Claude Code.
func (d *envelopeDecoder) finish(result acp.PromptResponse) ([]*genai.Part, error) {
	opts := d.parseOpts
	if opts.names == nil {
		opts.names = d.toolNames
	}
	parts, detail, err := acpAnswerPartsDetailWithOptions(d.raw.String(), result, d.toolNames, opts)
	d.answer, d.exact, d.inexactReason, d.plainProse, d.noEnvelopeKind = parts, detail.exact, detail.inexactReason, detail.plainProse, detail.noEnvelopeKind
	d.streamedMismatch = false
	d.extraBraces, d.extraClosing, d.repairedTail, d.trailingBytes, d.trailingKind, d.envelopeKind = detail.extraBraces, detail.extraClosing, detail.repairedTail, detail.trailingBytes, detail.trailingKind, detail.envelopeKind
	d.tailBefore, d.tailAfter, d.jsonBefore, d.jsonAfter = detail.tailBefore, detail.tailAfter, detail.jsonBefore, detail.jsonAfter
	d.inputCalls, d.keptCalls, d.droppedCalls, d.mergedObjects = detail.inputCalls, detail.keptCalls, detail.droppedCalls, detail.mergedObjects
	if err != nil || d.emitted.Len() == 0 {
		return parts, err
	}
	emitted := d.emitted.String()
	var rest []*genai.Part
	matched := false
	for _, part := range parts {
		if part.FunctionCall != nil {
			rest = append(rest, part)
			continue
		}
		if tail, ok := strings.CutPrefix(part.Text, emitted); ok {
			matched = true
			if tail != "" {
				rest = append(rest, &genai.Part{Text: tail})
			}
		}
	}
	if !matched {
		d.exact = false
		d.streamedMismatch = true
		if d.inexactReason == "" {
			d.inexactReason = "streamed_text_mismatch"
		}
		if opts.strict {
			return nil, protocol.Errorf(protocol.ReasonStreamedTextConflict, protocol.StageStream, false, 502, "api_error",
				"strict mode detected a conflict between already-streamed text and the final answer; no tool batch was delivered")
		}
	}
	return rest, nil
}

// syntaxErrorSnippet returns a short, UTF-8-safe excerpt around a *json.SyntaxError offset so the same session can locate a bad quote quickly during low-thinking repair. Returns "" for other errors.
func syntaxErrorSnippet(s string, err error) string {
	var syn *json.SyntaxError
	if !errors.As(err, &syn) || syn.Offset <= 0 || len(s) == 0 {
		return ""
	}
	off := int(syn.Offset)
	if off > len(s) {
		off = len(s)
	}
	const radius = 40
	start := max(0, off-radius)
	for start < off && !utf8.RuneStart(s[start]) {
		start++
	}
	end := min(len(s), off+radius)
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end++
	}
	excerpt := strings.NewReplacer("\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s[start:end])
	if start > 0 {
		excerpt = "..." + excerpt
	}
	if end < len(s) {
		excerpt += "..."
	}
	return excerpt
}
