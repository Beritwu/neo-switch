package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// Session reuse.
//
// agy reads at most acpPromptBudget bytes of one prompt, while a Claude Code conversation grows far past that; an ACP session, though, keeps everything it was sent, up to agy's context window of about a million tokens. So after an answer the session stays open, filed under the conversation it now holds, and the next request of that conversation (the same messages, the answer as Claude Code echoes it, and one new user message) sends only the new message. Everything else, such as a new subagent or the first request after the daemon or agy restarted, gets a new session that reads the whole conversation, in several prompts when it is long. Losing the idle sessions therefore costs time, never correctness.
//
// When agy advertises session/fork, auxiliary and compaction requests can clone an idle session holding a matching conversation prefix instead of replaying history. Claude Code's hint headers (translate.Origin) say who sent each request, and sessions belong to their sender:
//   - The main thread continues only its own session, so background requests never take it and the next message never reads the conversation again.
//   - A compaction continues or forks its owner's session (matching either the exact end or a bounded trailing prefix when Claude Code preserves the final messages verbatim outside the compaction range), so its summary reads the whole conversation at the cost of one instruction. The compaction session is closed afterwards, and once delivered any older idle sessions of the compacted conversation are reaped so they do not linger.
//   - Every other sender (a subagent, a workflow agent, one kind of background request) keeps a session of its own. A background session also remembers the point of the main history it branched from, so its next request, a turn later, sends only what the main thread did since, with a note to disregard the earlier background exchange.
//
// Without the headers (an older Claude Code), any request continues a session holding its conversation, and a background request may take the main thread's session, which then costs the next message a new session.

const (
	// acpIdleSessions is how many answered sessions one agy keeps for reuse. Sessions of a main thread are closed last.
	acpIdleSessions = 64
	// acpIdleTimeout is how long an ephemeral subagent or workflow session waits for the next request of its conversation.
	acpIdleTimeout = 30 * time.Minute
	// acpMainIdleTimeout is how long a main-thread or branched auxiliary session waits before expiring, covering long workflows (45-65m) and Claude Code's 1-hour cache window.
	acpMainIdleTimeout = 2 * time.Hour
	// maxCompactionSkip is the maximum number of trailing messages an idle session may hold past a compaction request's prefix (e.g. Claude Code's preservedSegment kept verbatim after compaction) and still be reused for that compaction.
	maxCompactionSkip = 8
)

// acpRole is how a request may use the sessions of others.
type acpRole int

const (
	// roleUnknown: Claude Code did not say who sent the request.
	roleUnknown acpRole = iota
	// roleMain: the main thread of a Claude Code session.
	roleMain
	// roleCompaction: a compaction of a thread (main or subagent), which ends that thread's pre-compaction session.
	roleCompaction
	// roleOther: a subagent, a workflow agent or a background request.
	roleOther
)

// originRole returns the role of a request and the owner of the sessions it uses: the main thread, one agent, one kind of agent-scoped auxiliary/side_reply request, or one kind of session-level background request, of one Claude Code session.
func originRole(o translate.Origin) (acpRole, string) {
	switch {
	case o.Class == "":
		return roleUnknown, ""
	case o.Class == "compaction":
		if o.Agent != "" {
			return roleCompaction, o.Session + "\x00agent\x00" + o.Agent
		}
		return roleCompaction, o.Session + "\x00main"
	case o.Agent != "":
		if o.Class == "auxiliary" || o.Class == "side_reply" {
			return roleOther, o.Session + "\x00agent\x00" + o.Agent + "\x00" + o.Class + "\x00" + o.Kind
		}
		return roleOther, o.Session + "\x00agent\x00" + o.Agent
	case o.Class == "main":
		return roleMain, o.Session + "\x00main"
	}
	return roleOther, o.Session + "\x00" + o.Class + "\x00" + o.Kind
}

// acpSession is one ACP session and what NeoSwitch has told it.
type acpSession struct {
	id      acp.SessionId
	options []acp.SessionConfigOption
	// systemPrompted reports whether this session was created with NeoSwitch's own instructions pinned via _meta.antigravity.systemPrompt.append, so its prompts need not repeat them.
	systemPrompted bool
	// system and tools are the hashes of the raw (pre-neutralization) system instructions and tool definitions the session read last.
	system, tools string
	// systemText is the raw (pre-neutralization) system instructions string the session read last, so append-only updates can send only the newly appended suffix.
	systemText string
	// toolHashes maps each tool name to the SHA-256 of its raw (pre-neutralization) FunctionDeclaration JSON as last sent to the session, treated as an immutable snapshot so incremental tool deltas can be computed safely without mutating pinned idle sessions. nil when delta tracking is unavailable (e.g. duplicate names or non-function tools).
	toolHashes map[string][32]byte
	// level is the thought level NeoSwitch selected, or "" for agy's default.
	level acp.SessionConfigValueId
	// defaultLevel is the session's initial thought_level advertised by agy, used to restore the default after low-thinking replay chunks, low-thinking tool-call repairs, or when a later turn clears ThinkingLevel.
	defaultLevel acp.SessionConfigValueId
	// consecutiveRepairs counts back-to-back turns that needed an in-session tool-call rewrite; reset to 0 on an originally clean envelope turn (left unchanged on local schema or ephemeral tagged-quote repairs that do not prompt the session), and combined with consecutiveNoEnvelope to close sessions stuck in formatting drift.
	consecutiveRepairs int
	// consecutiveNoEnvelope counts back-to-back plain-prose turns that omitted the JSON envelope; a single plain-prose slip under systemPrompted keeps the session with a next-turn reminder, while a second consecutive format-drift turn closes the session.
	consecutiveNoEnvelope int
	// tailFixKind records the kind of locally repaired closing-punctuation tail (e.g. extra_bracket, extra_brace, extra_closing, missing_outer_brace, missing_bracket, missing_brace) so the next continued turn appends a targeted one-line closing reminder to break in-session drift without closing the session or counting toward consecutiveRepairs.
	tailFixKind string
	// model is the model that answers the session; a request continues only a session of the model it asks for.
	model string
	// modelAck is the model value the upstream returned in the last
	// session/set_config_option acknowledgement, when it reported one.
	modelAck string
	// levelAck is the thought level the upstream acknowledged in its last
	// session/set_config_option response, when it reported one.
	levelAck acp.SessionConfigValueId
	// protocolKey identifies the mode/policy/constraint configuration under
	// which the session's stored history was written; strict reuse requires an
	// identical key.
	protocolKey string
	// explicitOwner is true when Claude Code identified who sent the request.
	explicitOwner bool
	// owner is the owner of the request the session answered last (originRole), "" when Claude Code did not say.
	owner string
	// ccSession is the Claude Code session ID (Origin.Session), used to refresh an idle main session while its subagents or workflows are active.
	ccSession string
	main      bool
	auxiliary bool
	// key is the conversation the session holds, its last answer included (historyKey).
	key string
	// msgCount is the number of messages hashed into key, tailKeys[d-1] holds the prefix key d messages earlier (1 <= d <= maxCompactionSkip, never including the empty prefix) for compaction reuse, and prefixHashes holds a compact 64-bit hash of every prefix key 0..msgCount for privacy-safe key_mismatch divergence diagnostics.
	msgCount     int
	tailKeys     []string
	prefixHashes []uint64
	// branch is, for a background session, the main history it continued last, which its next request extends; branchMsgs is the number of messages hashed into branch.
	branch     string
	branchMsgs int
	idleSince  time.Time
	// forking counts in-flight session/fork RPCs cloning this idle session; guarded by c.mu so the source is neither claimed, mutated, expired, nor evicted while being cloned.
	forking int

	// toolCalls holds the observed IDs. A false value means agy reported a terminal rejection before dispatch.
	toolMu    sync.Mutex
	toolCalls map[acp.ToolCallId]bool
}

func (s *acpSession) recordToolUpdate(update acp.SessionUpdate) {
	call, change := update.ToolCall, update.ToolCallUpdate
	if call == nil && change == nil {
		return
	}
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if s.toolCalls == nil {
		s.toolCalls = map[acp.ToolCallId]bool{}
	}
	if call != nil {
		_, seen := s.toolCalls[call.ToolCallId]
		s.toolCalls[call.ToolCallId] = seen || !agyRejectedUnknownTool(call)
	} else {
		// An update, even out of order, rules out a one-shot terminal rejection.
		s.toolCalls[change.ToolCallId] = true
	}
}

func (s *acpSession) toolCallCount() int {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	n := 0
	for _, needsGuard := range s.toolCalls {
		if needsGuard {
			n++
		}
	}
	return n
}

// historyKeyOptions selects strict history normalization. In strict mode tool
// call arguments are part of the key, except values provably equal to defaults
// declared by the current tool definitions.
type historyKeyOptions struct {
	strict bool
	decls  map[string]*genai.FunctionDeclaration
}

func historyKeyOptionsFor(req translate.Request) historyKeyOptions {
	if !acpStrict(req) {
		return historyKeyOptions{}
	}
	opts := historyKeyOptions{strict: true, decls: map[string]*genai.FunctionDeclaration{}}
	if req.Config != nil {
		for _, tool := range req.Config.Tools {
			if tool == nil {
				continue
			}
			for _, decl := range tool.FunctionDeclarations {
				if decl != nil && decl.Name != "" {
					opts.decls[decl.Name] = decl
				}
			}
		}
	}
	return opts
}

func declSchemaMap(decl *genai.FunctionDeclaration) map[string]any {
	if decl == nil {
		return nil
	}
	raw, err := json.Marshal(decl.ParametersJsonSchema)
	if decl.ParametersJsonSchema != nil && err == nil {
		var out map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&out) == nil && out != nil {
			return out
		}
	}
	raw, err = json.Marshal(decl.Parameters)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&out) != nil {
		return nil
	}
	return out
}

func jsonValuesEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	if bytes.Equal(ab, bb) {
		return true
	}
	var av, bv any
	da := json.NewDecoder(bytes.NewReader(ab))
	da.UseNumber()
	_ = da.Decode(&av)
	db := json.NewDecoder(bytes.NewReader(bb))
	db.UseNumber()
	_ = db.Decode(&bv)
	ab2, errA := json.Marshal(av)
	bb2, errB := json.Marshal(bv)
	return errA == nil && errB == nil && bytes.Equal(ab2, bb2)
}

func pruneSchemaDefaults(value any, schema map[string]any) any {
	switch v := value.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		out := make(map[string]any, len(v))
		for k, item := range v {
			ps, ok := props[k].(map[string]any)
			if !ok {
				out[k] = item
				continue
			}
			if def, has := ps["default"]; has && jsonValuesEqual(item, def) {
				continue
			}
			out[k] = pruneSchemaDefaults(item, ps)
		}
		return out
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			out := make([]any, len(v))
			for i, item := range v {
				out[i] = pruneSchemaDefaults(item, items)
			}
			return out
		}
	}
	return value
}

func strictHistoryCallArgs(name string, args map[string]any, decls map[string]*genai.FunctionDeclaration) string {
	normalized := args
	if decl, ok := decls[name]; ok {
		if schema := declSchemaMap(decl); schema != nil {
			if pruned, ok := pruneSchemaDefaults(args, schema).(map[string]any); ok {
				normalized = pruned
			}
		}
	}
	return canonicalJSON(normalized)
}

// historyKeys identifies every prefix of a conversation: keys[m] is the key of contents[:m]. A key covers what reaches the model: the text of each message, its attachments, its tool calls by ID and name, and its tool results with their IDs. Thought signatures, Claude Code's cache markers and the split of a text into blocks do not matter, so a model turn hashes the same whether NeoSwitch built it from agy's answer or translated it from the copy Claude Code sends back.
func historyKeys(contents []*genai.Content) []string {
	return historyKeysWithOptions(contents, historyKeyOptions{})
}

func historyKeysWithOptions(contents []*genai.Content, opts historyKeyOptions) []string {
	h := sha256.New()
	keys := make([]string, 0, len(contents)+1)
	keys = append(keys, hex.EncodeToString(h.Sum(nil)))
	for _, content := range contents {
		if content != nil {
			writeContentWithOptions(h, content, opts)
		}
		keys = append(keys, hex.EncodeToString(h.Sum(nil)))
	}
	return keys
}

// historyKey is the key of the whole conversation.
func historyKey(contents []*genai.Content) string {
	keys := historyKeys(contents)
	return keys[len(keys)-1]
}

func writeContent(h hash.Hash, content *genai.Content) {
	writeContentWithOptions(h, content, historyKeyOptions{})
}

func writeContentWithOptions(h hash.Hash, content *genai.Content, opts historyKeyOptions) {
	writeField(h, "role", string(content.Role))
	var text strings.Builder
	flush := func() {
		if t := strings.TrimSpace(text.String()); t != "" {
			writeField(h, "text", t)
		}
		text.Reset()
	}
	for _, part := range content.Parts {
		if part == nil || part.Thought {
			continue
		}
		text.WriteString(part.Text)
		if part.InlineData == nil && part.FunctionCall == nil && part.FunctionResponse == nil {
			continue
		}
		flush()
		if part.InlineData != nil {
			writeBlob(h, part.InlineData.MIMEType, part.InlineData.Data)
		}
		if call := part.FunctionCall; call != nil {
			if opts.strict {
				// Strict reuse includes the complete normalized call arguments:
				// a changed file_path/old_string/new_string or replace_all value
				// must not attach to an older answer, while values matching a
				// schema-declared default are provably equivalent to omission.
				writeField(h, "call", call.ID+"\x00"+call.Name+"\x00"+strictHistoryCallArgs(call.Name, call.Args, opts.decls))
			} else {
				// A call is identified by its ID, which is unique, and not by its input: Claude Code sends back the input as its tool read it, not as the model wrote it. Its Edit tool, for one, adds "replace_all": false, so keying on the input loses the session after every edit.
				args := ""
				if call.ID == "" {
					args = canonicalJSON(call.Args)
				}
				writeField(h, "call", call.ID+"\x00"+call.Name+"\x00"+args)
			}
		}
		if response := part.FunctionResponse; response != nil {
			writeField(h, "result", response.ID+"\x00"+response.Name+"\x00"+canonicalJSON(response.Response))
			for _, media := range response.Parts {
				if media != nil && media.InlineData != nil {
					writeBlob(h, media.InlineData.MIMEType, media.InlineData.Data)
				}
			}
		}
	}
	flush()
	writeField(h, "end", "")
}

// writeField writes a length-prefixed field, so that no two different conversations write the same bytes.
func writeField(h hash.Hash, name, value string) {
	h.Write([]byte(name + ":" + strconv.Itoa(len(value)) + ":" + value))
}

func writeBlob(h hash.Hash, mimeType string, data []byte) {
	sum := sha256.Sum256(data)
	writeField(h, "data", mimeType+"\x00"+hex.EncodeToString(sum[:]))
}

// canonicalJSON encodes a decoded JSON object with sorted keys; an absent object and an empty one are the same.
func canonicalJSON(value map[string]any) string {
	if len(value) == 0 {
		return "{}"
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func textKey(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func shortPrefixHash(key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return h.Sum64()
}

// recordHistoryKeys saves the conversation's terminal key, compact per-prefix hashes for key_mismatch diagnostics, and up to maxCompactionSkip non-empty trailing prefix keys on s.
func recordHistoryKeys(s *acpSession, fullKeys []string) {
	if len(fullKeys) == 0 {
		return
	}
	n := len(fullKeys) - 1
	s.key = fullKeys[n]
	s.msgCount = n
	ph := make([]uint64, len(fullKeys))
	for i, k := range fullKeys {
		ph[i] = shortPrefixHash(k)
	}
	s.prefixHashes = ph
	nTail := min(maxCompactionSkip, max(0, n-1))
	if nTail == 0 {
		s.tailKeys = nil
		return
	}
	s.tailKeys = make([]string, nTail)
	for i := 0; i < nTail; i++ {
		s.tailKeys[i] = fullKeys[n-1-i]
	}
}

// compactionSkip reports whether s matches key either exactly (skip == 0) or at a bounded trailing prefix (1 <= skip <= maxCompactionSkip) where at least half of s's conversation is still being summarized (skip <= msgCount-skip and msgCount-skip >= 1).
func compactionSkip(s *acpSession, key string) (int, bool) {
	if s.key == key {
		return 0, true
	}
	for i, tk := range s.tailKeys {
		d := i + 1
		m := s.msgCount - d
		if tk == key && m >= 1 && d <= m {
			return d, true
		}
	}
	return 0, false
}

// keyMismatchDetail carries bounded, privacy-safe counts describing why claim missed (populated with concurrency/pool stats on every miss and prefix-divergence fields on key_mismatch).
type keyMismatchDetail struct {
	reqMsgs          int
	active           int
	idleSessions     int
	expiredCount     int
	ownerActive      bool
	parentActive     bool
	ownerIdle        int
	ownerMaxMsgs     int
	ownerEmptyBranch bool
	ownerBranchMsgs  int
	commonPrefix     int
	diffRole         string
	parentIdleMsgs   int
}

// parentOwnerFor returns the parent main or subagent owner string for a background/auxiliary owner, or "".
func parentOwnerFor(owner string) string {
	if owner == "" {
		return ""
	}
	parts := strings.Split(owner, "\x00")
	if len(parts) == 5 && parts[1] == "agent" && (parts[3] == "auxiliary" || parts[3] == "side_reply") {
		return parts[0] + "\x00agent\x00" + parts[2]
	}
	if len(parts) == 3 && parts[1] != "agent" && parts[1] != "main" {
		return parts[0] + "\x00main"
	}
	return ""
}

func contentRoles(contents []*genai.Content) []byte {
	if len(contents) == 0 {
		return nil
	}
	roles := make([]byte, len(contents))
	for i, c := range contents {
		if c == nil {
			continue
		}
		switch c.Role {
		case genai.RoleUser:
			roles[i] = 'u'
		case genai.RoleModel:
			roles[i] = 'm'
		}
	}
	return roles
}

// claim removes and returns the idle session a request may continue, with how many of the request's messages it holds already, how many trailing messages in the session lie past that point (non-zero only for roleCompaction prefix matches), and when none matches, a short reason for logs; nil when there is none. keys are the request's historyKeys. Sessions idle for longer than acpIdleTimeout are closed on the way.
func (c *acpConn) claim(keys []string, role acpRole, owner, model string) (*acpSession, int, int, string) {
	s, from, skip, miss, _ := c.claimWithRoles(keys, nil, role, owner, model)
	return s, from, skip, miss
}

func (c *acpConn) claimWithDetail(keys []string, role acpRole, owner, model string) (*acpSession, int, int, string, keyMismatchDetail) {
	return c.claimWithRoles(keys, nil, role, owner, model)
}

func (c *acpConn) claimWithRoles(keys []string, reqRoles []byte, role acpRole, owner, model string) (*acpSession, int, int, string, keyMismatchDetail) {
	return c.claimWithOptions(keys, reqRoles, role, owner, model, sessionClaimOptions{})
}

type sessionClaimOptions struct {
	strict      bool
	protocolKey string
	owner       string
}

func (c *acpConn) claimWithOptions(keys []string, reqRoles []byte, role acpRole, owner, model string, opts sessionClaimOptions) (*acpSession, int, int, string, keyMismatchDetail) {
	c.mu.Lock()
	var expired []*acpSession
	defer func() {
		if len(expired) > 0 {
			go c.closeSessions(expired)
		}
	}()
	defer c.mu.Unlock()
	held := len(keys) - 2 // every message but the new one
	roleOwnerOK := func(s *acpSession) bool {
		if opts.strict {
			if owner == "" {
				if s.owner != "" {
					return false
				}
			} else if s.owner != owner {
				return false
			}
		}
		switch role {
		case roleUnknown:
			return true
		case roleMain, roleCompaction:
			return s.owner == owner || s.owner == ""
		case roleOther:
			return s.owner == owner
		}
		return false
	}
	matchesRole := func(s *acpSession) bool {
		if !roleOwnerOK(s) {
			return false
		}
		if opts.strict && s.protocolKey != opts.protocolKey {
			return false
		}
		return true
	}
	var at map[string]int
	if role == roleOther {
		at = make(map[string]int, len(keys))
		for m, key := range keys[:held+1] {
			at[key] = m
		}
	}
	for {
		expired = append(expired, c.expireLocked(time.Now())...)
		waitForFork := false
		for i, s := range c.idle {
			if s.key != keys[held] || s.model != model {
				continue
			}
			if matchesRole(s) {
				if opts.strict {
					matches := 0
					for _, cand := range c.idle {
						if cand.key == keys[held] && cand.model == model && matchesRole(cand) {
							matches++
						}
					}
					if matches > 1 {
						return nil, 0, 0, "ambiguous_session", keyMismatchDetail{}
					}
				}
				if s.forking > 0 && c.cond != nil {
					waitForFork = true
					break
				}
				c.idle = slices.Delete(c.idle, i, i+1)
				return s, held, 0, "", keyMismatchDetail{}
			}
		}
		if waitForFork {
			c.cond.Wait()
			continue
		}
		if role == roleCompaction {
			best, bestSkip := -1, 0
			for i, s := range c.idle {
				if s.model != model || !matchesRole(s) {
					continue
				}
				skip, ok := compactionSkip(s, keys[held])
				if !ok || skip == 0 {
					continue
				}
				if best < 0 || skip < bestSkip || (skip == bestSkip && s.idleSince.After(c.idle[best].idleSince)) {
					best, bestSkip = i, skip
				}
			}
			if best >= 0 {
				s := c.idle[best]
				if opts.strict {
					matches := 0
					for _, cand := range c.idle {
						if cand.model == model && matchesRole(cand) {
							if sk, ok := compactionSkip(cand, keys[held]); ok && sk == bestSkip {
								matches++
							}
						}
					}
					if matches > 1 {
						return nil, 0, 0, "ambiguous_session", keyMismatchDetail{}
					}
				}
				if s.forking > 0 && c.cond != nil {
					c.cond.Wait()
					continue
				}
				c.idle = slices.Delete(c.idle, best, best+1)
				return s, held, bestSkip, "", keyMismatchDetail{}
			}
		}
		if role == roleOther {
			// A background session continues from the main history it branched from, when this request extends it; the longest such history wins.
			best, from := -1, 0
			for i, s := range c.idle {
				if m, ok := at[s.branch]; ok && matchesRole(s) && s.model == model && s.branch != "" && m > from {
					best, from = i, m
				}
			}
			if best >= 0 {
				s := c.idle[best]
				if opts.strict {
					matches := 0
					for _, cand := range c.idle {
						if m, ok := at[cand.branch]; ok && cand.owner == owner && cand.model == model && matchesRole(cand) && cand.branch != "" && m == from {
							matches++
						}
					}
					if matches > 1 {
						return nil, 0, 0, "ambiguous_session", keyMismatchDetail{}
					}
				}
				if s.forking > 0 && c.cond != nil {
					c.cond.Wait()
					continue
				}
				c.idle = slices.Delete(c.idle, best, best+1)
				return s, from, 0, "", keyMismatchDetail{}
			}
		}
		break
	}
	parent := parentOwnerFor(owner)
	parentIdleMsgs := 0
	if parent != "" {
		for _, s := range c.idle {
			if s.owner == parent && s.msgCount > parentIdleMsgs {
				parentIdleMsgs = s.msgCount
			}
		}
	}
	baseDetail := keyMismatchDetail{
		reqMsgs:        len(keys) - 1,
		active:         c.active,
		idleSessions:   len(c.idle),
		expiredCount:   len(expired),
		ownerActive:    owner != "" && c.activeOwners[owner] > 1,
		parentActive:   parent != "" && c.activeOwners[parent] > 0,
		parentIdleMsgs: parentIdleMsgs,
	}
	for _, s := range expired {
		if s.model != model || !matchesRole(s) {
			continue
		}
		if s.key == keys[held] {
			return nil, 0, 0, "expired", baseDetail
		}
		if role == roleCompaction {
			if _, ok := compactionSkip(s, keys[held]); ok {
				return nil, 0, 0, "expired", baseDetail
			}
		}
		if role == roleOther && s.branch != "" {
			if m, ok := at[s.branch]; ok && m > 0 {
				return nil, 0, 0, "expired", baseDetail
			}
		}
	}
	if opts.strict {
		for _, s := range c.idle {
			if s.key == keys[held] && s.model == model && roleOwnerOK(s) && s.protocolKey != opts.protocolKey {
				return nil, 0, 0, "policy_mismatch", baseDetail
			}
		}
	}
	if len(c.idle) == 0 {
		return nil, 0, 0, "no_idle", baseDetail
	}
	var (
		sameOwnerModel, sameOwnerOtherModel, keyOtherOwner bool
		ownerIdle, ownerMaxMsgs                            int
		ownerNonEmptyBranch                                bool
	)
	for _, s := range c.idle {
		if matchesRole(s) {
			if s.model == model {
				sameOwnerModel = true
				ownerIdle++
				if s.msgCount > ownerMaxMsgs {
					ownerMaxMsgs = s.msgCount
				}
				if s.branch != "" && s.branch != keys[0] {
					ownerNonEmptyBranch = true
				}
			} else {
				sameOwnerOtherModel = true
			}
		} else if s.key == keys[held] && s.model == model {
			keyOtherOwner = true
		}
	}
	switch {
	case sameOwnerModel:
		reqHashes := make([]uint64, held+1)
		for i := 0; i <= held; i++ {
			reqHashes[i] = shortPrefixHash(keys[i])
		}
		commonPrefix := -1
		ownerBranchMsgs := 0
		bestSessionCap := 0
		var bestIdleSince time.Time
		for _, s := range c.idle {
			if !matchesRole(s) || s.model != model || len(s.prefixHashes) == 0 {
				continue
			}
			sessCap := s.msgCount
			if role == roleOther && s.branch != "" {
				sessCap = min(s.branchMsgs, s.msgCount)
			}
			if sessCap >= len(s.prefixHashes) {
				sessCap = len(s.prefixHashes) - 1
			}
			limit := min(held, sessCap)
			cp := 0
			for m := 1; m <= limit; m++ {
				if s.prefixHashes[m] != reqHashes[m] {
					break
				}
				cp = m
			}
			if commonPrefix < 0 || cp > commonPrefix ||
				(cp == commonPrefix && s.branchMsgs > ownerBranchMsgs) ||
				(cp == commonPrefix && s.branchMsgs == ownerBranchMsgs && s.idleSince.After(bestIdleSince)) {
				commonPrefix = cp
				ownerBranchMsgs = s.branchMsgs
				bestSessionCap = sessCap
				bestIdleSince = s.idleSince
			}
		}
		diffRole := ""
		if commonPrefix >= 0 {
			if commonPrefix == held && held < bestSessionCap {
				diffRole = "shorter"
			} else if commonPrefix < len(reqRoles) {
				switch reqRoles[commonPrefix] {
				case 'u':
					diffRole = "user"
				case 'm':
					diffRole = "model"
				}
			}
		}
		detail := baseDetail
		detail.ownerIdle = ownerIdle
		detail.ownerMaxMsgs = ownerMaxMsgs
		detail.ownerEmptyBranch = role == roleOther && !ownerNonEmptyBranch
		detail.ownerBranchMsgs = ownerBranchMsgs
		detail.commonPrefix = commonPrefix
		detail.diffRole = diffRole
		return nil, 0, 0, "key_mismatch", detail
	case sameOwnerOtherModel:
		return nil, 0, 0, "model_mismatch", baseDetail
	case keyOtherOwner:
		return nil, 0, 0, "key_matches_other_owner", baseDetail
	default:
		return nil, 0, 0, "no_owner_session", baseDetail
	}
}

// acquireCompactionForkSource finds the best idle session for a compaction request (exact match first, then smallest bounded trailing skip, tie-breaking by newest idleSince) and pins it against claim/mutation/eviction until release runs. Forking keeps the live owner session intact in c.idle if compaction is cancelled or retried; successful delivery reaps it in end().
func (c *acpConn) acquireCompactionForkSource(keys []string, owner, model string) (*acpSession, int, int, func()) {
	return c.acquireCompactionForkSourceOpts(keys, owner, model, sessionClaimOptions{})
}

func (c *acpConn) acquireCompactionForkSourceOpts(keys []string, owner, model string, opts sessionClaimOptions) (*acpSession, int, int, func()) {
	held := len(keys) - 2
	if !c.sessionFork || held < 1 {
		return nil, 0, 0, nil
	}
	c.mu.Lock()
	if c.retired {
		c.mu.Unlock()
		return nil, 0, 0, nil
	}
	if c.conn != nil {
		select {
		case <-c.conn.Done():
			c.mu.Unlock()
			return nil, 0, 0, nil
		default:
		}
	}
	now := time.Now()
	var best *acpSession
	bestSkip := 0
	for _, s := range c.idle {
		if now.Sub(s.idleSince) > idleTimeoutFor(s) {
			continue
		}
		if s.model != model || (s.owner != owner && s.owner != "") {
			continue
		}
		if opts.strict {
			if (owner == "" && s.owner != "") || (owner != "" && s.owner != owner) || s.protocolKey != opts.protocolKey {
				continue
			}
		}
		skip, ok := compactionSkip(s, keys[held])
		if !ok {
			continue
		}
		if best == nil || skip < bestSkip || (skip == bestSkip && s.idleSince.After(best.idleSince)) {
			best, bestSkip = s, skip
		}
	}
	if best == nil {
		c.mu.Unlock()
		return nil, 0, 0, nil
	}
	if opts.strict {
		matches := 0
		for _, s := range c.idle {
			if now.Sub(s.idleSince) > idleTimeoutFor(s) || s.model != model || s.protocolKey != opts.protocolKey {
				continue
			}
			if (owner == "" && s.owner != "") || (owner != "" && s.owner != owner) {
				continue
			}
			if sk, ok := compactionSkip(s, keys[held]); ok && sk == bestSkip {
				matches++
			}
		}
		if matches > 1 {
			c.mu.Unlock()
			return nil, 0, 0, nil
		}
	}
	best.forking++
	c.mu.Unlock()
	release := func() {
		c.mu.Lock()
		best.forking--
		if c.cond != nil {
			c.cond.Broadcast()
		}
		c.mu.Unlock()
	}
	return best, held, bestSkip, release
}

// dropIdleSession removes target from c.idle if still idle and unpinned, closing it asynchronously.
func (c *acpConn) dropIdleSession(target *acpSession) {
	c.mu.Lock()
	var closing []*acpSession
	c.idle = slices.DeleteFunc(c.idle, func(s *acpSession) bool {
		if s == target && s.forking == 0 {
			closing = append(closing, s)
			return true
		}
		return false
	})
	c.mu.Unlock()
	if len(closing) > 0 {
		go c.closeSessions(closing)
	}
}

// reapCompacted closes idle pre-compaction sessions belonging to the compacted thread once a compaction answer is delivered, preventing orphaned sessions from lingering in c.idle and causing post-compaction key_mismatch logs.
func (c *acpConn) reapCompacted(owner, ccSession string, isMain bool, started time.Time) {
	if owner == "" || ccSession == "" {
		return
	}
	c.mu.Lock()
	var reaped []*acpSession
	c.idle = slices.DeleteFunc(c.idle, func(old *acpSession) bool {
		if old.forking > 0 || old.idleSince.After(started) {
			return false
		}
		if old.owner == owner ||
			(isMain && old.auxiliary && old.ccSession == ccSession) ||
			(!isMain && (strings.HasPrefix(old.owner, owner+"\x00auxiliary\x00") || strings.HasPrefix(old.owner, owner+"\x00side_reply\x00"))) {
			reaped = append(reaped, old)
			return true
		}
		return false
	})
	c.mu.Unlock()
	if len(reaped) > 0 {
		go c.closeSessions(reaped)
	}
}

// acquireForkSource finds the best idle session whose exact conversation key matches a prefix of keys strictly past minFrom (at least one full user+model exchange) and pins it against claim/mutation/eviction until release runs. It matches s.key directly (never s.branch) so forked sessions never inherit unrelated background exchanges.
func (c *acpConn) acquireForkSource(keys []string, ccSession, model string, minFrom int) (*acpSession, int, func()) {
	src, from, release, _ := c.acquireForkSourceDetail(keys, ccSession, model, minFrom)
	return src, from, release
}

// acquireForkSourceDetail is acquireForkSource plus a static privacy-safe reason when no fork source is acquired.
func (c *acpConn) acquireForkSourceDetail(keys []string, ccSession, model string, minFrom int) (*acpSession, int, func(), string) {
	return c.acquireForkSourceDetailOpts(keys, ccSession, model, minFrom, sessionClaimOptions{})
}

func (c *acpConn) acquireForkSourceDetailOpts(keys []string, ccSession, model string, minFrom int, opts sessionClaimOptions) (*acpSession, int, func(), string) {
	held := len(keys) - 2
	start := max(2, minFrom+1)
	if !c.sessionFork {
		return nil, 0, nil, "fork_disabled"
	}
	if held < start {
		return nil, 0, nil, "too_short"
	}
	c.mu.Lock()
	if c.retired {
		c.mu.Unlock()
		return nil, 0, nil, "retired"
	}
	if c.conn != nil {
		select {
		case <-c.conn.Done():
			c.mu.Unlock()
			return nil, 0, nil, "retired"
		default:
		}
	}
	expired := c.expireLocked(time.Now())
	if len(c.idle) == 0 {
		c.mu.Unlock()
		if len(expired) > 0 {
			go c.closeSessions(expired)
		}
		return nil, 0, nil, "no_idle"
	}
	at := make(map[string]int, held-start+1)
	for m := start; m <= held; m++ {
		at[keys[m]] = m
	}
	var best *acpSession
	bestFrom := 0
	for _, s := range c.idle {
		m, ok := at[s.key]
		if !ok {
			continue
		}
		if opts.strict {
			if s.protocolKey != opts.protocolKey {
				continue
			}
			if (opts.owner == "" && s.owner != "") || (opts.owner != "" && s.owner != opts.owner) {
				continue
			}
		}
		if best == nil || betterForkSource(s, best, m, bestFrom, ccSession, model) {
			best, bestFrom = s, m
		}
	}
	if best == nil {
		c.mu.Unlock()
		if len(expired) > 0 {
			go c.closeSessions(expired)
		}
		return nil, 0, nil, "no_prefix_match"
	}
	if opts.strict {
		bestSameCC := ccSession != "" && best.ccSession == ccSession
		bestSameModel := best.model == model
		matches := 0
		for _, s := range c.idle {
			if s.protocolKey != opts.protocolKey {
				continue
			}
			if (opts.owner == "" && s.owner != "") || (opts.owner != "" && s.owner != opts.owner) {
				continue
			}
			if m, ok := at[s.key]; ok && m == bestFrom &&
				(ccSession != "" && s.ccSession == ccSession) == bestSameCC &&
				(s.model == model) == bestSameModel && s.main == best.main {
				matches++
			}
		}
		if matches > 1 {
			c.mu.Unlock()
			if len(expired) > 0 {
				go c.closeSessions(expired)
			}
			return nil, 0, nil, "ambiguous_source"
		}
	}
	best.forking++
	c.mu.Unlock()
	if len(expired) > 0 {
		go c.closeSessions(expired)
	}
	release := func() {
		c.mu.Lock()
		best.forking--
		if c.cond != nil {
			c.cond.Broadcast()
		}
		c.mu.Unlock()
	}
	return best, bestFrom, release, ""
}

func betterForkSource(s, best *acpSession, m, bestFrom int, ccSession, model string) bool {
	if m != bestFrom {
		return m > bestFrom
	}
	sameCC := ccSession != "" && s.ccSession == ccSession
	bestCC := ccSession != "" && best.ccSession == ccSession
	if sameCC != bestCC {
		return sameCC
	}
	sameModel := s.model == model
	bestModel := best.model == model
	if sameModel != bestModel {
		return sameModel
	}
	if s.main != best.main {
		return s.main
	}
	return s.idleSince.After(best.idleSince)
}

// keepSession files an answered session for the next request of its conversation. A connection that is retired or has exited keeps nothing. Over acpIdleSessions, the session answered longest ago is closed, those of main threads last.
func (c *acpConn) keepSession(s *acpSession) {
	now := time.Now()
	c.mu.Lock()
	select {
	case <-c.conn.Done():
		c.mu.Unlock()
		return
	default:
	}
	if c.retired {
		c.mu.Unlock()
		c.closeSessions([]*acpSession{s})
		return
	}
	var closing []*acpSession
	// A main thread only ever continues its newest session for a given (owner, model); close any older idle main session for the same owner+model (e.g. after rewind or edit) so orphaned main sessions do not accumulate.
	if s.main && s.owner != "" {
		c.idle = slices.DeleteFunc(c.idle, func(old *acpSession) bool {
			if old.main && old.owner == s.owner && old.model == s.model && old.forking == 0 {
				closing = append(closing, old)
				return true
			}
			return false
		})
	}
	s.idleSince = now
	c.idle = append(c.idle, s)
	closing = append(closing, c.expireLocked(now)...)
	for len(c.idle) > acpIdleSessions {
		evict := evictionChoice(c.idle)
		if evict < 0 {
			break
		}
		closing = append(closing, c.idle[evict])
		c.idle = slices.Delete(c.idle, evict, evict+1)
	}
	c.mu.Unlock()
	go c.closeSessions(closing)
}

// touchMain refreshes idleSince on the newest live idle main-thread session per model belonging to ccSession, keeping a parent session alive while its workflow agents or subagents run past acpIdleTimeout. Already-expired sessions are skipped without pruning c.idle so subsequent claimWithRoles still sees and reports reuse_miss=expired and expired_idle accurately.
func (c *acpConn) touchMain(ccSession string) {
	if ccSession == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	newest := make(map[string]*acpSession)
	for _, s := range c.idle {
		if s.main && s.ccSession == ccSession && now.Sub(s.idleSince) <= idleTimeoutFor(s) {
			if cur := newest[s.model]; cur == nil || s.idleSince.After(cur.idleSince) {
				newest[s.model] = s
			}
		}
	}
	for _, s := range newest {
		s.idleSince = now
	}
	c.mu.Unlock()
}

// allIdleExpiredLocked reports whether every session currently in c.idle is unpinned and past its idle TTL. It is read-only so callers can check recycle eligibility without pruning c.idle before claimWithRoles.
func (c *acpConn) allIdleExpiredLocked(now time.Time) bool {
	for _, s := range c.idle {
		if s.forking > 0 || now.Sub(s.idleSince) <= idleTimeoutFor(s) {
			return false
		}
	}
	return true
}

func idleTimeoutFor(s *acpSession) time.Duration {
	if s.main || s.auxiliary {
		return acpMainIdleTimeout
	}
	return acpIdleTimeout
}

// evictionChoice picks the idle session to close first: the one answered longest ago, among those of main threads only when no other is left, skipping any session currently being forked. Returns -1 when every idle session is pinned by an active fork.
func evictionChoice(idle []*acpSession) int {
	choice := -1
	for i, s := range idle {
		if s.forking > 0 {
			continue
		}
		if choice < 0 {
			choice = i
			continue
		}
		if s.main != idle[choice].main {
			if !s.main {
				choice = i
			}
			continue
		}
		if s.idleSince.Before(idle[choice].idleSince) {
			choice = i
		}
	}
	return choice
}

func (c *acpConn) expireLocked(now time.Time) []*acpSession {
	var expired []*acpSession
	c.idle = slices.DeleteFunc(c.idle, func(s *acpSession) bool {
		if s.forking == 0 && now.Sub(s.idleSince) > idleTimeoutFor(s) {
			expired = append(expired, s)
			return true
		}
		return false
	})
	return expired
}

// closeSessions ends sessions in agy. It uses a context of its own, so that a cancelled request still releases its session.
func (c *acpConn) closeSessions(sessions []*acpSession) {
	if c.conn == nil {
		return
	}
	for _, s := range sessions {
		ctx, cancel := context.WithTimeout(context.Background(), acpCloseTimeout)
		_, _ = c.conn.CloseSession(ctx, acp.CloseSessionRequest{SessionId: s.id})
		cancel()
		forgetDecisions(c.workspace, string(s.id))
	}
}

// acpExchange is a request's hold on its session and on the agy serving it, from the answer until NeoSwitch knows whether Claude Code got that answer.
type acpExchange struct {
	c       *acpConn
	session *acpSession
	// contents is the conversation the session holds, without the answer.
	contents  []*genai.Content
	role      acpRole
	owner     string
	ccSession string
	agent     string
	auxiliary bool
	// ephemeral marks one-shot requests (such as client-side Auto Mode safety checks) whose ACP sessions are closed immediately after delivery instead of occupying c.idle.
	ephemeral bool
	started   time.Time
	// model is the model the request asked for (modelFor).
	model string
	// branch is the main history a background session continues from, when it started from it or caught up with it for this request; "" when it continued its own exchange.
	branch     string
	branchMsgs int
	// reuseMiss, missDetail, and forkSkip record why continuation did not reuse or fork an idle session, for multi-prompt new_session logs.
	reuseMiss  string
	missDetail keyMismatchDetail
	forkSkip   string
	// ownerTracked records whether x.owner was incremented in c.activeOwners so release() decrements it once.
	ownerTracked bool
	released     bool
	// reuseMode, fromMsg, sentSysBytes, sentToolsBytes, lastMsgBytes record continuation diagnostics for multi-prompt reused/forked logs.
	reuseMode      string
	fromMsg        int
	sentSysBytes   int
	sentToolsBytes int
	lastMsgBytes   int
	lastAttemptID  string
	request        translate.Request
	result         acp.PromptResponse
	historyOpts    historyKeyOptions
	protocolKey    string
	strict         bool
	plan           *acpInputPlan
}

// release decrements active-owner tracking (if registered) and releases the underlying acpConn hold idempotently.
func (x *acpExchange) release() {
	if x.released {
		return
	}
	x.released = true
	if x.ownerTracked {
		x.c.untrackOwner(x.owner)
	}
	x.c.release()
}

// end releases the connection. The session is kept for the conversation's next request only when answer is exactly the model turn Claude Code received and will send back; otherwise it is closed, since the next request could not match it, or would build on an answer Claude Code never saw. A compaction's session is closed too, and once its answer is delivered any older idle sessions of the compacted conversation are reaped as well.
func (x *acpExchange) end(answer []*genai.Part, delivered bool) {
	defer x.release()
	if !delivered || len(answer) == 0 || x.result.StopReason != acp.StopReasonEndTurn || x.role == roleCompaction || x.ephemeral {
		if delivered && len(answer) > 0 && x.result.StopReason != acp.StopReasonEndTurn && x.role != roleCompaction && !x.ephemeral {
			acpLogger.Warn("Antigravity turn ended without end_turn; session will not be reused", "stop_reason", x.result.StopReason)
		}
		x.c.closeSessions([]*acpSession{x.session})
		if x.role == roleCompaction && delivered && len(answer) > 0 && x.result.StopReason == acp.StopReasonEndTurn {
			x.c.reapCompacted(x.owner, x.ccSession, x.agent == "", x.started)
		}
		return
	}
	s := x.session
	s.owner, s.ccSession, s.main, s.auxiliary = x.owner, x.ccSession, x.role == roleMain, x.auxiliary
	fullKeys := historyKeysWithOptions(append(slices.Clone(x.contents), &genai.Content{Role: genai.RoleModel, Parts: answer}), x.historyOpts)
	recordHistoryKeys(s, fullKeys)
	if x.branch != "" {
		s.branch = x.branch
		s.branchMsgs = x.branchMsgs
	}
	s.protocolKey = x.protocolKey
	s.explicitOwner = x.ccSession != ""
	x.c.keepSession(s)
}

// acpSessionProtocolKey identifies the protocol configuration under which a
// session's history was recorded. Strict session reuse requires an identical
// key so history written under a different mode/policy/constraint set is
// never attached to a new request.
func acpSessionProtocolKey(req translate.Request) string {
	h := sha256.New()
	writeField(h, "mode", string(req.Mode))
	writeField(h, "policy", req.PolicyRev)
	writeField(h, "task", req.TaskID)
	keys := make([]string, 0, len(req.RequiredConstraints))
	for k, v := range req.RequiredConstraints {
		if v {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		writeField(h, "required", k)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
