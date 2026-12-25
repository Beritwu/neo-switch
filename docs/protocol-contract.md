# NeoSwitch protocol contract

## Scope and responsibility

NeoSwitch presents the subset of the Anthropic Messages API that Claude Code needs and translates it to Gemini `generateContent` / `streamGenerateContent` through the official `google.golang.org/genai` SDK, to the Antigravity `agy acp` process, or to the experimental opt-in OpenAI Responses backend. The proxy is local-only by default and is not a general-purpose multi-provider gateway.

NeoSwitch is responsible for transport, translation, protocol validation, delivery boundaries and redacted call records. It is **not** the tool executor and cannot verify external effects:

- Claude Code or another external executor runs tools. A successful response or a delivered `tool_use` block only proves that the upstream produced an answer or tool request and that NeoSwitch wrote it to the client connection. It does not prove that a tool ran, that a file was written, or that a test suite was or was not modified.
- A `tool_result` in a later request is a client-supplied receipt. NeoSwitch pairs it with its tool call for the conversation and records `ok` or `error`, but it is still a client claim, not independent execution evidence.
- `external_acceptance` in a turn record is reserved for the external executor/workflow. NeoSwitch never fills it and never uses a model answer to fill it.
- Delivered generated tool actions are recorded with `result: "unknown"` and an informational `execution_status_pending_verification` diagnostic. This means delivery happened and execution is unobserved, not that execution succeeded.

## Endpoints

| Method | Path | Contract |
|---|---|---|
| GET | `/healthz` | Returns `200 {"status":"ok"}` when the process is serving. It does not call upstream. |
| GET | `/v1/models` | Returns the configured model as an Anthropic-style model entry. |
| POST | `/v1/messages` | Accepts an Anthropic Messages request and returns JSON, or Anthropic SSE when `stream` is true. |
| POST | `/v1/messages/count_tokens` | Returns `{"input_tokens": n}` for the same request shape (no `max_tokens` required). It always runs in compatibility mode and does not enforce strict protocol checks. |

Query strings such as `?beta=true` are ignored. Every POST endpoint requires the configured token as `Authorization: Bearer`, `x-api-key` or `X-NeoSwitch-Token` when a token is set.

## Credentials

genai resolves credentials from the standard environment: `GEMINI_API_KEY` (or `GOOGLE_API_KEY`) for the Gemini Developer API, or `GOOGLE_GENAI_USE_VERTEXAI=true` with `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION` and Application Default Credentials for Vertex AI. The Developer API is called on `v1beta` unless `GOOGLE_GENAI_API_VERSION` is set. `GEMINI_BASE_URL` overrides the API host; a trailing `/v1beta` or `/v1` is accepted and stripped.

## Protocol modes

The default mode is `compat`, which preserves the historical Claude Code contract and reports every omission, inference, approximation or repair as a readable diagnostic. `strict` refuses to start or finish a turn normally when a required guarantee cannot be provided.

- **Explicit selection before generation.** A workflow chooses strict mode for a turn with either `X-NeoSwitch-Mode: strict` or the daemon-wide `NEOSWITCH_PROTOCOL_MODE=strict`. The request header overrides the environment variable. `compat`/`compatible`/empty select compatibility mode; any other value is rejected with `400 invalid_request_error`, reason `invalid_protocol_mode`, stage `config`, retryable `false`, before any backend call.
- **Fixed per turn.** The mode is fixed for the logical turn. Retries and re-fetches never silently fall back from strict to compat; a strict turn that cannot meet its guarantee fails as strict and starts no compatibility fallback. A client may explicitly start a new turn in another mode.
- **Policy revision.** Every turn, session reuse key and strict replay key carries `policy_rev` (`protocol-v1`). A future semantic change must change this revision so old sessions and replayed answers cannot attach.
- **Strict approvals.** `X-NeoSwitch-Approvals` (per request) and `NEOSWITCH_STRICT_APPROVALS` (daemon-wide) are comma-separated tokens. The only approved degradations are `effort:max` (approximate mapping of `max` to `xhigh`) and `effort:budget_tokens` (approximate mapping of a manual `thinking.budget_tokens`). Header values are merged with the environment setting. An approval does not weaken required request constraints, model/effort evidence, tool or terminal guarantees.
- **Required constraints.** `X-NeoSwitch-Required-Constraints` lists constraints that must be satisfied exactly before generation. Without this header no optional field becomes a hard requirement. See [Capabilities and required constraints](#capabilities-and-required-constraints).

`/v1/messages/count_tokens` ignores strict mode headers and uses compatibility translation.

### Request and response headers

| Header | Direction | Meaning |
|---|---|---|
| `X-NeoSwitch-Mode` | request and response | Requested protocol mode on requests, resolved mode (`compat` or `strict`) on responses. |
| `X-NeoSwitch-Approvals` | request | Comma-separated strict approval tokens (`effort:max`, `effort:budget_tokens`). |
| `X-NeoSwitch-Required-Constraints` | request | Comma-separated required constraint names. Aliases are accepted; only the six known constraints are checked. |
| `X-NeoSwitch-Task-Id` | request | Workflow task identity. In strict mode it is part of the replay key and, even without a Claude session header, makes the turn shareable and its owner distinct from other tasks. |
| `X-NeoSwitch-Turn-Id` | response | Local logical turn ID used by `neoswitch trace`. Shared retries/re-fetches return the same ID. |
| `X-NeoSwitch-Request-Id` | response | Local ID for this HTTP request. Each retry or re-fetch that shares a logical turn gets a new request ID. |
| `X-NeoSwitch-Policy-Rev` | response | Fixed policy revision of the turn (`protocol-v1`). |
| `X-NeoSwitch-Diagnostics` | response | Semicolon-separated readable diagnostics (`code: message`) present when written. SSE headers are written when the stream opens; the final `message_delta` also carries the complete diagnostics array. |
| `X-NeoSwitch-Reason-Code` | error response | Stable reason code; also in `error.reason_code`. |
| `X-NeoSwitch-Stage` | error response | Stable failure/diagnostic stage; also in `error.stage`. |
| `X-NeoSwitch-Retryable` | error response | `true` or `false`; also in `error.retryable`. |

Anthropic request-class headers (`X-Claude-Code-Session-Id`, `X-Claude-Code-Request-Class`, `X-Claude-1p-Request-Class`, `X-Claude-Code-Agent-Id`) are used for purpose classification, ownership and history reuse. They are never logged raw or stored raw in traces.

## Request translation

- `model` is accepted for Claude Code compatibility and echoed as the client alias. The model that actually answers is selected by `GEMINI_MODEL` / `OPENAI_MODEL` / the Antigravity session model. See [Model and effort evidence](#model-and-effort-evidence).
- `system` and mid-conversation `role: "system"` messages (Claude Code sends its environment block and mid-conversation tool changes this way): `text` blocks become Gemini `systemInstruction` text in order; in mid-conversation `role: "system"` messages, `tool_addition` (`tool_reference` or inline `tool_definition`) and `tool_removal` (`tool_reference`) blocks mutate the active tool declarations in order. When `anthropic-beta` includes `mid-conversation-tool-changes-*` (or the messages carry `tool_addition`/`tool_removal`), top-level tools marked `defer_loading: true` remain in the catalog until activated by `tool_addition` (or `tool_reference` in a `tool_result`).
- `user` / `assistant` messages become `user` / `model` contents. Messages that translate to no parts are dropped, because Gemini rejects empty contents.
- Content blocks:

| Anthropic block | Gemini |
|---|---|
| `text` | text part; empty text is dropped |
| `image` (base64) | `inlineData` |
| `document` (base64, e.g. PDF) | `inlineData` |
| `document` (text source) | text part |
| `tool_use` | `functionCall`, with the thought signature and call ID recovered from the tool ID |
| `tool_result` | `functionResponse` with `{"output": text}` or `{"error": text}` when `is_error`; images inside become multimodal `functionResponse.parts` |
| `thinking`, `redacted_thinking` | dropped: Claude's signed reasoning has no Gemini representation |
| anything else, URL sources | rejected with `400` |

- Tools are sent as one Gemini tool with every function declaration. `input_schema` is passed unmodified as `parametersJsonSchema` (full JSON Schema), not the OpenAPI-subset `parameters` field, which rejects keywords Claude Code schemas use (`$schema`, `additionalProperties`, `allOf`, `exclusiveMinimum`, ...). Server tools (typed `web_search_*`, `code_execution_*`, ...) are rejected, except a request whose only tool is `web_search_*`. Claude Code's WebSearch tool sends exactly that, and a backend that can search answers it (`server.WebSearcher`). The answer is a `server_tool_use` block per query, then one `web_search_tool_result` block holding the pages, then the summary as text, with `usage.server_tool_use.web_search_requests` set. A stream starts at the first query, so later failures become `error` events. A search that ran no query, or more than `max_uses`, answers with a `web_search_tool_result_error` (`unavailable`, `max_uses_exceeded`). Only the Antigravity route can search; the Gemini API route still rejects the request.
- `tool_choice` `auto` / `any` / `none` / `tool` map to function calling modes `AUTO` / `ANY` / `NONE` / `ANY` restricted to the named function.
- `max_tokens`, `temperature`, `top_p`, `top_k` and `stop_sequences` map to the generation config. `metadata`, `context_management`, `cache_control` are ignored; `output_config.format` is not translated (reported as an unsupported constraint when present).
- JSON request numbers are decoded with `json.Number` so tool arguments keep exact integer/decimal precision. The ACP JSON parser also uses `json.Number`. Request and response tool inputs preserve CJK, backslashes, newlines, empty strings, empty arrays and `null`; strict outputs additionally validate argument types and required fields against the offered schema without echoing values in errors.

### Effort and thinking

`output_config.effort` accepts `low`, `medium`, `high`, `xhigh`, `max`. When `output_config.effort` is absent and `thinking.type` is `enabled` with positive `thinking.budget_tokens`, the request label is `budget_tokens:<n>` and maps `1..5999` → `low`, `6000..11999` → `medium`, `12000..23999` → `high`, `>=24000` → `xhigh`. `output_config.effort` wins over a thinking budget when both are present. No request without an effort or thinking budget carries a thinking-level selection.

**Strict mode**

- An explicit effort label is required (`output_config.effort` or a positive enabled thinking budget). Missing effort fails before generation with `400 missing_effort`, stage `validation`.
- Unknown effort labels fail with `400 unknown_effort`, stage `validation`.
- `max` maps only approximately (Gemini has no level above `xhigh`) and manual `budget_tokens` is approximate. Without `effort:max` or `effort:budget_tokens` approval the request fails with `400 effort_approximation_unapproved`, stage `validation`.
- A backend that cannot honor the requested level fails before or during setup rather than falling back: OpenAI rejects any requested effort with `effort_unavailable`; Antigravity ACP requires an offered thought level, rejects capped/background levels above `low` and confirms the selection and acknowledgement; Gemini rejects a thought configuration that the upstream refuses with `effort_unavailable` and does not retry without it. ACP strict never lowers intermediate replay prompts or model-repair prompts from the locked level, and confirms restoration/acknowledgement for every segment.
- Strict mode never records `effort_degraded`; failures are errors with stable reason codes.

**Compatibility mode**

- Known `low`/`medium`/`high`/`xhigh` map directly. `max` and manual `budget_tokens` map approximately and record an `effort_degraded` diagnostic (which level was used). Unknown effort is sent without a thinking level and records `effort_degraded` (on Gemini, ACP and OpenAI paths).
- Gemini direct: if upstream rejects the thinking configuration with HTTP `400` naming thinking, compat retries the request **once** without the level (for streams only when rejection arrives before the first chunk). The first attempt is recorded as rejected with `effort_unavailable`; the second is a separate attempt with trigger `effort_rejected`, sent effort `default`, and a visible `effort_degraded` diagnostic. The rejection is remembered per backend/model/level/`IncludeThoughts`/capability ID with a TTL (default 10 minutes, `NEOSWITCH_THINKING_REJECT_TTL`; `0` disables memory; invalid values use the default). A different model, level or thought setting probes upstream independently. Expired entries probe again. `InvalidateThinkingRejections` clears cached evidence (for example after configuration changes).
- Antigravity ACP: background/auxiliary requests capped to `low`; unavailable levels run at the session's current/default level; intermediate replay prompts and model repair prompts use `low` when the requested/default level can be restored on the final answer; an upstream acknowledgement that differs from the requested level continues with the acknowledged level. Degradations are reported via `effort_degraded` (at most one pre-output selection degradation per request). Strict mode never does any of these.
- OpenAI: effort is not sent as `reasoning.effort`; compat records `effort_degraded`, strict rejects before the request.
- Multi-segment replay after the final answer restores the requested or default level; both `sent_effort` per attempt and the response evidence show what was actually used.

## Tool call IDs, thought signatures and receipts

Gemini 3+ attaches a `thoughtSignature` to function calls and rejects a later request whose history replays the call without it (finish reason `MISSING_THOUGHT_SIGNATURE`). Claude Code keeps only Anthropic blocks in its history, so NeoSwitch embeds the signature and Gemini's call ID in the `tool_use` ID it mints: `toolu_ns_` followed by base64url JSON. The ID is restricted to `[A-Za-z0-9_-]`, needs no server-side state, and survives proxy restarts and `claude --resume`. Tool IDs not minted by NeoSwitch carry no signature: they come from Claude, in a session that ran on Anthropic before switching to NeoSwitch or was resumed through it. Gemini validates only the first function call of each model step, so that call gets the placeholder signature `skip_thought_signature_validator` that Gemini documents for history from other models; later parallel calls stay unsigned.

Within a logical turn, tool IDs are deterministic for the same generated call (scope includes turn identity, task ID and replay key) so a stream/non-stream fallback or re-fetch returns the same external IDs; a new turn or a changed strict key gets new IDs, even for identical arguments.

Each history `tool_use`/`tool_result` pair is mapped in the trace's `tool_links` table using redacted references, never raw tool IDs:

| Link field | Meaning |
|---|---|
| `client_ref` | `client_<digest>` of the Anthropic `tool_use` ID. |
| `internal_ref` | `internal_<digest>` of the upstream call ID, or of a deterministic synthetic `tool_ns_hist_<digest>` ID for foreign client IDs that carry no upstream call ID. |
| `upstream_ref` | `upstream_<digest>` of the embedded upstream call ID when one exists. |
| `result` | `pending` until a receipt arrives; `ok` or `error` from a matching `tool_result` (`is_error`). A missing receipt stays `pending`; a duplicate receipt never becomes success. |
| `tool` | Tool name. |

Rules:

- Duplicate `tool_use` IDs in one request are rejected (`400 duplicate_tool_use_id`).
- A `tool_result` for an unknown `tool_use_id` is rejected (`400 unknown_tool_result`) and pairs with no call.
- Two receipts for the same call with identical content are counted once and produce `duplicate_tool_result_deduplicated`; conflicting receipts reject the request (`400 conflicting_tool_result`).
- A valid partial batch is allowed: results for a subset of calls leave the rest `pending`, with a `tool_result_pending` diagnostic naming the missing calls by redacted ref. A pending call never becomes `ok`.
- Tool results are reordered to the order of their calls before translation so parallel same-name calls are paired correctly regardless of completion order.
- Generated delivered tool calls get an `ActionRecord` (`ref` `C1`…, `origin: upstream`, `delivery: delivered`, `result: unknown`) and a `pending` tool link. Tool batches withheld or rejected have delivery `withheld`/`rejected` and no delivered link.

## Tool choice, batches, terminal states and delivery

A turn is complete only after an explicit upstream terminal state. The transport maps refusal, truncation, cancellation, missing terminal and errors distinctly; only normal completion is reported as a normal answer.

**Strict mode**

- Request-side `tool_choice` must reference an effective tool (`tool_choice_target_missing`) or have at least one tool for `any` (`tool_choice_violation`); duplicate tool definitions are rejected (`duplicate_tool_definition`) instead of replaced.
- ACP answers must be exactly one clean JSON envelope: unique top-level keys limited to `text`, `tool_use`, `tool_uses` and unique call keys limited to `name`, `input`; no second envelope, no unexplained trailing content, no tool call after plain text; no duplicate explicit call IDs and no repeated identical call without distinct explicit IDs; every called tool must be offered; inputs must be JSON objects and satisfy the offered JSON Schema with exact number handling. Violations reject the whole batch (`tool_batch_rejected`, `duplicate_tool_call`, `multiple_tool_envelopes`, `unexplained_trailing_content`, `tool_not_offered`, `tool_choice_violation`) and deliver zero tool calls.
- All providers: `tool_choice: none` with a generated tool, `tool_choice: tool` generating another tool or no tool on `end_turn`, `tool_choice: any` with no tool on `end_turn`, calling a tool that was not offered, or a schema-invalid generated input fails before delivery (`tool_choice_violation`, `tool_not_offered`, `tool_batch_rejected`). Validation errors do not echo argument values.
- Truncated (`max_tokens`) or refused answers carrying tool calls are withheld (`upstream_truncated` / `upstream_refused`). A stream or half-answer without an explicit terminal state fails with `missing_terminal`; a normal terminal with neither text nor tool call fails with `empty_answer`. Cancellation fails with `upstream_cancelled`; upstream errors remain failures.
- A stream may deliver ordinary text/thinking blocks live, but once a tool block arrives, that tool block and any later blocks are buffered. Only after the terminal state, model evidence, tool terminal, tool choice and schema checks pass are the buffered tool blocks written. If validation fails, the whole batch is withheld (`delivery: withheld`, zero tool blocks sent) and the stream ends with an SSE `error` event and no `message_stop`. If the client connection fails mid-batch, blocks already written are recorded `delivered` with unknown execution and the rest `withheld`.
- Non-streaming responses validate terminal state, model evidence, tool choice and schema before returning or recording any tool action. Delivered generated actions are always recorded as `result: unknown` plus the informational `execution_status_pending_verification` diagnostic.
- ACP local deterministic repairs (tail punctuation, schema-guided quote escaping) may still run in strict mode and are recorded as local attempts with before/after digests. Strict forbids model-based rewriting of write-like tool arguments (`param_repair_denied`) and rejects ambiguous tool/action boundaries or values rather than guessing (`tool_batch_rejected`). Model repair is never run for a write-like tool or when an action/value is ambiguous.

**Compatibility mode**

- Legacy response leniency is preserved and every adjustment is recorded as a diagnostic: `tool_batch_adjusted` (merged objects/dropped duplicate calls), `trailing_content_ignored`, `streamed_text_conflict`, `local_repair`, `unstructured_answer`, `duplicate_tool_definition_replaced`, `tool_choice_dropped_no_tools`, `tool_choice_dropped_target_removed`. Multiple top-level objects are merged/deduped as before; duplicate definitions are replaced; forced tool choice that no longer matches active tools is dropped.
- Tool blocks are delivered as they arrive (no strict batch withholding), so delivered actions are immediately marked `delivered`/`result: unknown`; a failure after delivery leaves those delivered actions unverified. An SSE stream still ends with an error and no normal completion when the terminal state is missing, empty or a failed finish reason. Non-streaming compat keeps the historical finish-reason mapping (for example `STOP`/unspecified → `end_turn` unless the response is empty). Refusal and truncation map to their Anthropic stop reasons; they are not reported as normal completion.
- ACP repair: deterministic local repairs are preferred; model-based repair is restricted by `NEOSWITCH_AUXILIARY_PURPOSES` / `NEOSWITCH_AUXILIARY_MODELS` / `NEOSWITCH_AUXILIARY_FALLBACKS`; when disabled, the turn fails with `param_repair_denied` and no repair model call is made.

## Model and effort evidence

Every upstream model call appends an `AttemptRecord`; attempts are never rewritten to erase a failure or a prior model. Fields distinguish what was requested, selected, sent and reported:

| Field | Meaning |
|---|---|
| `requested_model` | Client `model` alias, or `unknown`. |
| `resolved_model` / `sent_model` | Backend model selected and sent (direct providers use the configured model; ACP uses the session model). |
| `selection_ack` | Upstream selection acknowledgement when a protocol provides one (ACP `session/set_config_option`), otherwise `unknown`. |
| `reported_model` | Model the upstream explicitly reported in its response when available, otherwise `unknown`. |
| `model_evidence_source` | `provider_request`, `provider_request+upstream_response`, `acp_session_config_ack`, or `none`. |
| `requested_effort` / `sent_effort` / `reported_effort` | Requested label, actual level sent (`default` when none), and upstream acknowledgement/report when available. |
| `effort_evidence_source` | `provider_request`, `acp_config_option_ack`, or `none`. |
| `purpose`, `origin`, `backend` | Role of the call (`main`, `replay`, `background`, `summary`, `title`, `auxiliary`, `auto_check`, `search`, `param_repair`, `safeguard`, `compaction`), caller origin and backend (`gemini-direct`, `openai`, `antigravity-acp`, `local`). |
| `attempt_id`, `parent_attempt_id`, `trigger`, `segment`/`segments`, `generation` | Local correlation; `generation: 0` marks an intermediate context segment, `trigger` records causes such as `effort_rejected`, `context_replay`, `malformed_tool_envelope`, `web_search`. |
| `repair_type`, `before_digest`, `after_digest` | Redacted repair evidence; raw before/after content is never stored. |
| `usage_source`, `usage`, `termination`, `reason_code` | Accounting source, normalized usage, stop label and stable reason code. |
| `history_reuse`, `history_ref` | Reuse mode (`new_session`, `exact`/continued, `fork`, `compaction`, branch) and redacted history digest. |

Strict evidence rules:

- Before any tool delivery, the server validates main/replay attempts: a non-unknown `selection_ack` that differs from `sent_model`, or a non-unknown `reported_model` that differs from `sent_model`/`resolved_model`, fails with `502 model_mismatch`, stage `upstream`, retryable `false`, and zero tool actions are delivered.
- Absence of upstream evidence (`reported_model: unknown`, `selection_ack: unknown`, source `none`) is not a mismatch and is reported as unknown. A workflow that requires upstream proof must treat `unknown` as unverified, never as a pass.
- Compatibility mode records a reported-model mismatch as a warning diagnostic instead of failing the response.
- Response `model` continues to echo the client alias. Actual evidence is in the top-level non-stream `neoswitch.evidence` object (`resolved_model`, `sent_model`, `selection_ack`, `reported_model`, `sent_effort`, `reported_effort`) and in the full trace. Streaming `message_start.message.neoswitch` carries turn/policy/mode/requested-model metadata and diagnostics; final `message_delta.delta.neoswitch` carries the full evidence metadata. `message_delta` also carries `neoswitch_diagnostics` when diagnostics exist, and strict streams add `neoswitch_turn_id`.
- Error responses carry `reason_code`, `stage` and `retryable` in both the JSON error and `X-NeoSwitch-*` headers; SSE error events carry the same fields in the event data.

## History reuse and replay identity

There are two separate mechanisms:

### Logical turn sharing and answer pickup

The server keeps a logical turn per compatible request key for `NEOSWITCH_RETRY_PICKUP` (default `2m`; `0`/`false`/`no`/`off` disables; malformed values use the default). A retry/re-fetch attaches to the same turn when it has a stable identity: a Claude Code session header, or strict mode with `X-NeoSwitch-Task-Id`. Shared turns keep one `turn_id`, append a `RequestRecord` with a new request ID, deduplicate diagnostics and share deterministic tool IDs. Provider answer pickup (ACP) also joins an in-flight or recently finished answer for the same key, so a client retry downloads the same answer and tool IDs without a second generation. The server itself does not cache generic backend answers; a new backend call is recorded as a new attempt.

The key is `translate.ReplayKey`:

- **Compat legacy key:** requester origin (session/agent/class/kind, auto-mode marker), `IncludeThoughts`, system instruction, tools, tool config and contents. It intentionally omits model alias, effort/thinking level, task ID, approvals, required constraints, generation config limits/sampling/stop and `stream`, preserving Claude Code's streaming→non-streaming fallback pickup.
- **Strict key:** all of the compat requester/contents plus purpose, task ID, mode, policy revision, requested model, requested effort, mapped thinking level, approximate-effort flag/source, tool choice type/name, required constraints, approvals, web search config, `IncludeThoughts`, and the complete generation config (including `max_tokens`, stop sequences, sampling and tools). `stream` is still not keyed, so a stream/non-stream retry of the exact same logical request gets the same IDs; changing effort, model, task ID, required constraints, tool choice, config or contents starts a new turn and new IDs.

Grace expiry, process restart or missing evidence means the pickup/share evidence is gone. NeoSwitch does not claim exactly-once external execution across processes; the external executor/workflow must verify or deduplicate.

Anonymous requests (no session and no task ID) do not share logical turns. If an identical anonymous generation request is still in flight, or within the grace window after a response delivered tool actions, a repeat is refused with `409 execution_status_pending_verification`, stage `delivery`, retryable `false`, without calling upstream. The ledger is in-memory only and expires with the grace window. A text-only anonymous answer releases the guard immediately and may be retried.

### ACP session history reuse

For ACP, an idle session is reused when it holds the conversation's history; otherwise the history is replayed in prompts or cloned by fork:

- Sessions belong to a sender (`originRole`, derived from Claude Code hint headers) and only continue with the same model. Main, compaction, subagent/workflow, agent-scoped auxiliary/side reply and session-level background requests have separate owners. Compaction may match a bounded trailing prefix (up to 8 messages, at least half of the session summarized); fork clones an idle matching prefix when advertised by `agy`.
- **Compat** matches a tool call by ID and name (not input), so Claude Code's echoed input (e.g. adding `"replace_all": false`) still matches. **Strict** hashes normalized call arguments including the full argument object, pruning only values provably equal to a schema-declared default; changed `file_path`, `old_string`, `new_string`, `content`, etc. cannot reuse an old context where the old values were hidden. Strict also requires exact owner match, matching `protocolKey` (purpose/mode/policy/task ID/required constraints), a unique candidate (ambiguous session is a miss), and matching model.
- Reuse records a `history_reused` info diagnostic, attempt `history_reuse`/`history_ref`, and input-plan dispositions `history_reused`. A missed match starts a new session; missing ownership metadata still works for independent requests.
- Replay means sending history again in one or more prompts. Each replay segment is an attempt with purpose `replay`, `generation: 0`; the final segment has the request purpose. Strict locks the selected effort level for every segment and confirms it upstream. Compat may run intermediate replay segments at low when the requested/default level can be restored for the final answer.
- Auxiliary policy (`NEOSWITCH_AUXILIARY_PURPOSES`, `NEOSWITCH_AUXILIARY_MODELS`) applies to replay prompts; strict denies a restricted multi-segment replay with `auxiliary_policy_denied` before sending, compat continues with `auxiliary_degraded`.
- Another process or a new daemon loses in-memory sessions; replay from history is always safe and costs more upstream prompts.

## Attachments and context segments

Before an ACP request starts, NeoSwitch builds an input plan (`input_plan`, `attachments`) mapping input blocks (`M0001`…) and inline attachments (`A0001`…) to order, owner (message or tool result), MIME type, size and segment. It never stores attachment bytes or message text in the trace.

- Images can be delivered only when `agy` advertises image prompts. PDFs, text documents and other binaries cannot travel over ACP and are omitted with a specific reason (`text_document_not_transferable`, `binary_not_transferable`, `image_prompt_capability_disabled`, `missing_attachment_data`, `unknown_mime_type`).
- **Strict:** any attachment that ACP cannot deliver rejects the whole request before any session or prompt is sent (`400 attachment_unsupported`, stage `validation`; blocks recorded `not_sent`). This includes images inside tool results.
- **Compat:** omitted attachments are listed in the prompt as omission notes and recorded with disposition `omitted` and their reason (`attachment_unsupported` diagnostics). An omission note never changes the attachment to `delivered`; the model knows it was present but did not receive it.
- Segment plans record `index`/`total`, input block refs, attachment refs, tool refs, byte size, and per-segment terminal/reason. Attachments of a segment become `delivered` only when that segment reaches a normal `end_turn`; on failure they become `not_delivered`. A truncated, refused, cancelled or missing-terminal intermediate segment stops the request immediately: later segments are marked `not_sent`, their attachments `not_delivered`, the incomplete context is discarded and the session closed. Reason codes are `context_segment_truncated`, `context_segment_rejected`, `upstream_cancelled`, `missing_terminal`.
- Prompts are split so no single ACP prompt exceeds NeoSwitch's 150,000-byte cap (below `agy`'s 192,000-byte read limit). `agy` reads only the first 192,000 bytes; later bytes would be replaced by a truncation marker, so splitting keeps ordering and ownership explicit.

## Auxiliary calls, repairs and attempts

- Purpose classification from request headers: `main`, `auxiliary`, `compaction`, `background` (followup-generation), `summary` (summary-extraction), `title`, `auto_check` (Auto Mode client-side check), `side_reply` (auxiliary); `replay`, `search`, `param_repair` and `safeguard` are internal provider purposes.
- `NEOSWITCH_AUXILIARY_PURPOSES`, `NEOSWITCH_AUXILIARY_MODELS` and `NEOSWITCH_AUXILIARY_FALLBACKS` (CSV, case-insensitive; empty means unrestricted) constrain auxiliary calls belonging to a turn.
- **Safety is never disabled:** if `safeguard` or `auto_check` is restricted, the main model runs the safety check and an `auxiliary_policy_override` diagnostic is recorded in both modes. A failure is reported fail-closed (`safeguard_unavailable`).
- For other auxiliary purposes, strict mode denies a restricted purpose/model/model call before generation (`400 auxiliary_policy_denied`, stage `auxiliary`); compat falls back to the main model with `auxiliary_degraded`. Search may use a configured explicitly allowed fallback model, reported as `auxiliary_fallback` in strict or `auxiliary_degraded` in compat; if none is allowed, strict denies.
- Every auxiliary call is a separate attempt in the same logical turn with its purpose, model/effort fields, parent attempt (where applicable), trigger, usage and termination. It is included in turn usage and cannot be presented as the main answer alone. A failed auxiliary call records `auxiliary_failure` on the request trace; it does not turn a failed main answer into success or vice versa.
- Deterministic local repairs are recorded as attempts with `origin: "local"`, purpose `param_repair`, `usage_source: "not_applicable"`, before/after SHA digests, `repair_type`, and a `local_repair` diagnostic. They are excluded from upstream attempt counts and usage totals.
- Model-based repairs are separate upstream attempts with trigger `malformed_tool_envelope` or tagged-quote verification, parent attempt ID, repair type, and digests; success adds `model_repair`. Strict forbids write-like/ambiguous model rewrites as described above. With auxiliary repair disabled, no repair model call is made; the failure is `param_repair_denied` (strict policy denial uses `auxiliary_policy_denied`).

## Capabilities and required constraints

Each backend declares how six stable request constraints travel to the model. `native` and `equivalent` satisfy a requirement exactly; `approximate` and `unsupported` do not satisfy a required constraint.

| Constraint | Gemini API / Vertex | OpenAI Responses | Antigravity ACP | Generic/embedded fallback |
|---|---|---|---|---|
| `max_tokens` | native (`maxOutputTokens`) | native (`max_output_tokens`) | unsupported (`agy` applies its own limit) | native |
| `stop_sequences` | native (`stopSequences`) | unsupported (no Responses equivalent) | unsupported | native |
| `sampling` | native (`temperature`, `topP`, `topK`) | approximate (`temperature`/`top_p`; `top_k` not representable) | unsupported | native |
| `structured_output` | unsupported (`output_config.format` not translated) | unsupported | unsupported (JSON envelope only) | unsupported |
| `parallel_tool_use` | unsupported (cannot disable parallel calls) | unsupported (`parallel_tool_calls` not set) | unsupported | unsupported |
| `search_domains` | unsupported (no server-side search on direct path) | unsupported (no server-side search) | approximate (links filtered and summary omitted/replaced; Google search cannot be site-limited) | unsupported, or approximate when the backend implements `WebSearcher` |

Rules:

- Required constraints are **only** those explicitly listed in `X-NeoSwitch-Required-Constraints` (comma-separated, case-insensitive; aliases: `tools`/`parallel_tool_disable`/`parallel_tool_use` → `parallel_tool_use`, `domains`/`search_domain_limits` → `search_domains`, `sampling_params` → `sampling`, `max_output_tokens` → `max_tokens`). Unknown tokens are ignored. Without the header, optional fields remain best-effort.
- A constraint is "present" only when the request carries it: `max_tokens > 0`, non-empty `stop_sequences`, any sampling parameter, non-empty/non-`null` `output_config.format`, `tool_choice.disable_parallel_tool_use`, or web-search domain restrictions.
- In strict mode, any present required constraint whose capability is `approximate` or `unsupported` rejects the request before generation: `400 unsupported_constraint`, stage `validation`, retryable `false`, zero model generation. For example `X-NeoSwitch-Required-Constraints: max_output_tokens` is rejected on Antigravity ACP because ACP does not accept output-token limits, even though `max_tokens` is a normal request field.
- In both modes, a present constraint that the backend cannot satisfy exactly adds a `constraint_degraded` diagnostic with the capability level and note. Compat keeps best-effort behavior.
- `neoswitch capabilities` prints the configured backend's table as JSON (`backend`, `model`, `policy_rev`, `capabilities` rows and `table`).

## Response metadata, failures and diagnostics

Non-streaming success responses add a redacted top-level `neoswitch` object (Anthropic clients ignore unknown fields):

```json
{
  "turn_id": "turn_...",
  "policy_rev": "protocol-v1",
  "mode": "strict",
  "requested_model": "<client alias>",
  "diagnostics": [{ "code": "...", "stage": "...", "message": "...", "severity": "...", "reason_code": "...", "retryable": false }],
  "budget": { "limit": 67108864, "used": 0, "peak": 0, "released": 0, "rejected": 0 },
  "evidence": {
    "resolved_model": "...",
    "sent_model": "...",
    "selection_ack": "...",
    "reported_model": "...",
    "sent_effort": "...",
    "reported_effort": "..."
  }
}
```

Optional fields are omitted when absent; `diagnostics` is deduplicated by code/message. Streaming responses put the initial metadata and diagnostics in `message_start.message.neoswitch`, and the final metadata/diagnostics/evidence in `message_delta.delta.neoswitch` (plus `neoswitch_diagnostics` when non-empty, and `neoswitch_turn_id` in strict mode). SSE error events use the Anthropic error shape with `reason_code`, `stage` and `retryable`.

Stages are `request`, `translate`, `validation`, `upstream`, `stream`, `delivery`, `auxiliary`, `config`, `tool` and `termination`.

Stable reason codes used by failures and diagnostics include:

| Reason code | Typical stage | Meaning |
|---|---|---|
| `invalid_request`, `invalid_protocol_mode` | request/config | Malformed request or mode value. |
| `missing_effort`, `unknown_effort`, `effort_approximation_unapproved`, `effort_unavailable`, `effort_degraded` | validation/upstream | Effort requirement, mapping or refusal/degradation. |
| `model_mismatch` | upstream | Acknowledged/reported model differs from selected/sent model (strict failure; compat warning). |
| `unsupported_constraint` | validation | A required constraint cannot be honored on this path. |
| `duplicate_tool_definition`, `duplicate_tool_use_id`, `unknown_tool_result`, `conflicting_tool_result` | validation | Tool definition/history pairing errors. |
| `tool_not_offered`, `tool_choice_violation`, `tool_choice_target_missing`, `duplicate_tool_call`, `multiple_tool_envelopes`, `unexplained_trailing_content` | validation/tool | Generated tool choice or envelope discipline violated. |
| `tool_batch_rejected`, `param_repair_denied` | tool/auxiliary | Batch rejected or repair not allowed. |
| `streamed_text_conflict` | stream | Final answer conflicts with text already streamed. |
| `missing_terminal`, `upstream_error`, `upstream_refused`, `upstream_truncated`, `upstream_cancelled`, `empty_answer`, `rate_limited`, `timeout` | termination/upstream | Terminal/error classification; refusal/truncation/cancel are distinct from normal completion. |
| `attachment_unsupported`, `context_segment_rejected`, `context_segment_truncated` | validation/termination | Attachment or replay segment could not be delivered completely. |
| `context_budget_exceeded` | stream | Byte budget stopped the affected turn in order. |
| `auxiliary_policy_denied`, `auxiliary_failure`, `safeguard_unavailable`, `param_repair_denied` | auxiliary/tool | Auxiliary policy denial, safety unavailable, auxiliary call failure or disallowed repair. |
| `execution_status_pending_verification` | delivery | Tool actions were delivered (anonymous duplicate guard or post-delivery diagnostic); execution is unobserved. |

Additional protocol reason codes are reserved for future paths and are not emitted by the current implementation: `model_unavailable`, `constraint_unavailable`, `tool_batch_incomplete`, `auxiliary_unavailable` and `trace_unavailable`. No warning or diagnostic is used as proof of tool execution, real model identity or external acceptance.

## Redacted trace records and CLI

Turn traces are metadata only. They never contain prompts, messages, system text, tool definitions, tool arguments, tool results, raw answers, API keys, tokens, raw session IDs or raw tool IDs. Identifiers are hashed into redacted references/digests; repair records keep only before/after SHA-256 prefixes; diagnostics contain redacted reasons and counts.

A persisted `Record` contains:

- `turn_id`, `policy_rev`, `mode`, `purpose`, `session_ref` (hash, never raw), `created_at`, `updated_at`.
- `requests[]`: one per HTTP request joined to this logical turn (`request_id`, `requested_model`, `mode`, `stream`, `purpose`).
- `input_plan[]`, `attachments[]`, `segments[]`: ACP ordering/ownership/attachment dispositions and segment terminals; omitted or unsent material is never marked delivered.
- `attempts[]`: append-only upstream/local attempts with model/effort evidence, usage, termination, reason, repair/history metadata.
- `actions[]`: generated tool actions with `delivery` (`pending`/`withheld`/`delivered`/`rejected`) and `result` (`unknown`/`pending`/`ok`/`error`). Delivered generated actions stay `result: unknown`.
- `tool_links[]`: redacted client/internal/upstream call/receipt mapping with `pending`/`ok`/`error`.
- `diagnostics[]`: code, stage, message, severity, reason code, retryability.
- `usage`: normalized aggregate (see below).
- `budget`: turn byte-budget snapshot when compiled/attached.
- `external_acceptance`: `null` unless an external workflow records acceptance; NeoSwitch never fills it.

Trace directory resolution: explicit `Config.TraceDir`, else `NEOSWITCH_TRACE_DIR`, else `<daemon state dir>/traces`. The CLI and in-process `claude`/`serve` proxies use the same resolution. `TraceStore` validates IDs (`[A-Za-z0-9_-]{1,128}`), writes `<dir>/<turn_id>.json` atomically via temp file + rename, creates directories `0700` and files `0600` on POSIX, and refuses to overwrite a newer snapshot with an older one in the same store. Persistence failures do not change client responses; missing or unreadable records are reported as evidence unavailable.

CLI usage:

```text
neoswitch trace                 # list redacted turn summaries, newest first
neoswitch trace list            # same
neoswitch trace <turn-id>       # print one redacted JSON record
neoswitch capabilities          # print backend/model/policy_rev and constraint table JSON
```

`trace` with no records prints `no turn records yet`; a missing record prints `unavailable (evidence missing)` (exit error); invalid IDs and extra arguments are refused. Listing skips unsafe names and corrupt files rather than loading them. Trace records show protocol evidence only; they do not prove file changes or test outcomes.

## Usage accounting

Each attempt stores a normalized `UsageRecord`:

- `input_tokens` is the full prompt/context size reported by upstream, including cached tokens.
- `cache_read_tokens` is the cached portion; `uncached_input_tokens` is `input_tokens - cache_read_tokens` clamped to zero with a `cache_exceeds_input` anomaly and diagnostic when cache exceeds input.
- `output_tokens` includes reasoning/thinking tokens where the upstream reports them (Gemini candidates + thoughts; OpenAI output including reasoning).
- `context_tokens` is the full context size and `new_consumption_tokens` is uncached input plus output.
- `source` is `upstream`, `estimate` or `unknown`; `missing_fields` lists absent counters; `anomalies` records negative clamping or cache/input inconsistency. Missing fields remain `null`, never fabricated as zero.

Anthropic-facing usage keeps its historical mapping: `input_tokens` = uncached input, `cache_read_input_tokens` = cached tokens, `output_tokens` = output including thinking. ACP `input_tokens` adds cache reads back to the reported uncached prompt tokens.

Turn aggregate (`usage` in trace and `neoswitch` metadata when present):

- Deterministic local repairs (`origin: local`) are recorded for audit but excluded from attempt and usage totals.
- Upstream attempts are counted by purpose (`main`, `replay`, `param_repair`, `auxiliary`, `background`, `safeguard`, `auto_check`, `summary`, `search`, `title`); each actual provider call is one attempt.
- An `upstream` record counts as actual only when both input and output tokens were reported. If either core field is missing, or source is unknown, the attempt is counted as unknown and is **not** treated as free; its values are not added.
- An `estimate` attempt is counted as estimated and is never added to actual totals. Estimates are not mixed with actual usage for the same attempt.
- `usage.complete` is `true` only when there are zero unknown and zero estimated attempts. Otherwise the known actual subtotal is returned and the unknown/estimate counts make the incompleteness explicit; no total cost or fabricated token count is produced.
- Two downloads of one ACP answer-pickup turn share the logical turn's attempt history; replayed context segments, the final main call, auxiliary calls and model repairs are distinct attempts. A true new upstream call always appends an attempt.

## Memory budgets

NeoSwitch bounds bytes retained for pending answer chunks, decoder buffers and replay caches for retries:

- Per-turn limit defaults to 64 MiB (`NEOSWITCH_TURN_BYTE_BUDGET`); daemon-wide limit defaults to 256 MiB (`NEOSWITCH_GLOBAL_BYTE_BUDGET`). Values are positive byte counts and accept binary suffixes (`KiB`, `MiB`, `GiB`, etc.; invalid values fall back to the default). A reservation that precisely reaches the limit succeeds; one byte over the limit is rejected.
- ACP reservations use `pending_chunks`, `decoder_buffer` and `replay_cache`. Reserving never blocks and never silently drops a chunk. When a turn exceeds its budget, or the global budget cannot be reserved even after evicting the oldest finished unattended replay cache once (`cache_evicted`), the affected turn is cancelled in order and fails with `context_budget_exceeded` (stage `stream`, retryable `false`); other concurrent turns continue.
- Budget snapshots expose `limit`, `used`, `peak`, `released`, `rejected`, `retained_by_kind` and `release_reasons`. Release reasons include `consumed`, `decoder_reset`, `budget_stopped`, `request_finished`, `grace_expired`, `turn_superseded`, `turn_timeout`, `turn_dropped`, `turn_failed`, `budget_exceeded` and `cache_evicted`.
- A provider-managed ACP turn keeps its budget while waiting for a retry during the pickup grace; when the grace expires, the turn is superseded/times out/fails, or the budget closes, all retained bytes are returned. The final budget accounting is persisted asynchronously if needed; unmanaged budgets are released when the HTTP request finishes.
- Disconnected non-shared requests drop immediately and release their budget. Slow readers can cause pending chunks to accumulate; reaching the limit stops that turn rather than growing without bound.

## Streaming

`stream: true` relays upstream SSE as it arrives. NeoSwitch waits for the first upstream chunk (up to 155 s, past `agy`'s ~2m20s internal 429 retry) before writing anything, so fast and upfront failures keep a real HTTP status (and `x-should-retry: false` on retried 429s). If a long reasoning, multi-prompt replay, or buffered tool-call turn stays silent past 155 s, NeoSwitch opens HTTP `200 text/event-stream` and sends SSE `ping` keepalives every 15 s (both before `message_start` and across any mid-stream pauses) so Claude Code's 5-minute connection idle timer does not drop live turns. Event order:

```text
ping*              (only when waiting > 155 s before the first chunk)
message_start
ping
(content_block_start content_block_delta+ content_block_stop | ping)*
message_delta
message_stop
```

Consecutive text chunks share one text block. Gemini delivers each function call whole (argument streaming is not requested), so a `tool_use` block is emitted as start, a single complete `input_json_delta`, stop. In strict mode tool blocks are buffered until terminal/evidence/choice/schema validation passes (see above); in compat they are emitted as they arrive. A failure after the SSE stream opened ends the stream with an Anthropic `error` event and no `message_stop`. A normal stream ends with exactly one `message_delta` and one `message_stop`.

## Token counting

On Vertex AI the system instruction and tools are counted natively. The Gemini Developer API countTokens call accepts contents only, so NeoSwitch prepends the system instruction and the serialized tool declarations as contents; the result is an estimate within the framing tokens Gemini adds around them. Antigravity ACP has no token-count method and estimates prompt text at about four characters per token plus learned prompt overhead (images are not counted). `/v1/messages/count_tokens` always uses compatibility mode.

## Failure policy

| Upstream / protocol condition | NeoSwitch response |
|---|---|
| translation error (unsupported block, URL source, unknown tool_use_id) | `400 invalid_request_error`, before any upstream call |
| invalid protocol mode | `400 invalid_request_error`, `reason_code: invalid_protocol_mode`, stage `config`, retryable `false` |
| strict missing/unknown/unapproved effort, tool choice/definition errors, model/constraint/attachment errors | `400 invalid_request_error`, stage `validation`/`request`/`config`, retryable `false`, zero upstream calls |
| strict model mismatch | `502 api_error`, `reason_code: model_mismatch`, stage `upstream`, retryable `false`, before tool delivery |
| strict terminal/tool/stream validation failure | `502 api_error` (or SSE `error` if stream opened), reason code as listed, no normal `message_stop`, zero or withheld tool batch |
| anonymous duplicate with unverified delivered actions | `409 invalid_request_error`, `reason_code: execution_status_pending_verification`, stage `delivery`, retryable `false`, no upstream call |
| turn/global memory budget exceeded | `502 api_error`, `reason_code: context_budget_exceeded`, stage `stream`, retryable `false`; affected turn stopped, other turns continue |
| Gemini 400 | `400 invalid_request_error`; token-limit errors are prefixed `prompt is too long:` so Claude Code offers compaction |
| Gemini 401 / 403 | `400 invalid_request_error` naming the credentials to check. Never 401 or 403: Claude Code reads both as a problem with the user's Claude login and tells them to run `/login` |
| Gemini 404 / 413 | same status, `not_found_error` / `request_too_large` |
| upstream that cannot answer until the user acts (agy signed out or missing, a plan without the model) | `400 invalid_request_error` with the fix, shown by Claude Code as it is and not retried |
| agy crashed or its handshake timed out | `529 overloaded_error`, which Claude Code retries; the next request starts agy again |
| agy reports that Google rate-limits the account | `429 rate_limit_error` quoting agy's reason, which Claude Code retries with backoff |
| agy reports the account's quota for the model used up | `400 invalid_request_error` quoting agy's reason, not retried |
| agy reports the conversation too long for the model | `400 invalid_request_error` starting `prompt is too long`, which makes Claude Code offer compaction |
| wrong NeoSwitch token, no backend | `400 invalid_request_error` naming `/neoswitch:on` or `/neoswitch:login` |
| Gemini 429 | `429 rate_limit_error` |
| Gemini 503 | `529 overloaded_error` |
| other Gemini 5xx | same status, `api_error` |
| no response within 10 minutes | `504 api_error`; with Antigravity, Claude Code's retry of the same request continues the answer still being written |
| network failure, unusable response | `502 api_error` |

- Error responses and SSE error events include `reason_code`, `stage` and `retryable`; logging contains no prompts, tool arguments, credentials or responses.
- No automatic model fallback: Claude Code owns retries. The only internal compatibility retries are the documented Gemini thinking-level rejection retry (compat only, once before output) and ACP stale-session replay (same request, before output); neither is a strict fallback to compat or a different model.

## OpenAI backend (experimental)

`NEOSWITCH_BACKEND=openai` (or `neoswitch backend openai`) sends requests to the OpenAI Responses API (`POST /v1/responses`) through the official `github.com/openai/openai-go/v3` SDK. Automatic selection never picks it, even when `OPENAI_API_KEY` is set. The backend converts the translated Gemini request above into a Responses request and the result back into a Gemini response, so request validation, tool IDs, stop reasons, usage mapping, streaming events and the failure policy are shared with the Gemini backend. It has only been tested against a scripted upstream (`internal/provider/openai_test.go`), not a live OpenAI account.

Configuration: `OPENAI_API_KEY` (required, never logged or echoed; key-shaped strings are removed from upstream error messages), `OPENAI_MODEL` (required; there is no default model), `OPENAI_BASE_URL` (optional, must include the version path, e.g. `https://api.openai.com/v1`). The SDK also honours `OPENAI_ORG_ID` and `OPENAI_PROJECT_ID`. SDK retries are disabled because Claude Code owns retries.

Mapped:

| Anthropic / Gemini side | Responses API |
|---|---|
| `system` and system messages | `instructions`, joined with blank lines |
| user text, base64 images, base64 PDFs | `message` input items with `input_text`, `input_image` (data URL, detail `auto`), `input_file` (data URL) |
| assistant text | assistant `message` input items with string content |
| `tool_use` | `function_call` item; `call_id` is recovered from the NeoSwitch tool ID, which embeds the OpenAI `call_id` exactly as it embeds Gemini's call ID |
| `tool_result` | `function_call_output` item with the same `call_id`; text as a string, images and PDFs as an `input_text` / `input_image` / `input_file` list |
| tools | `function` tools with `input_schema` passed unmodified as `parameters` and `strict: false` (strict mode requires every property to be required, which Claude Code schemas are not) |
| `tool_choice` `auto` / `any` / `none` / `tool` | `auto` / `required` / `none` / `{"type":"function","name":...}` |
| `max_tokens`, `temperature`, `top_p` | `max_output_tokens`, `temperature`, `top_p` |
| output `message` text, `function_call` items | text blocks, `tool_use` blocks; parallel calls each keep their own `call_id` |
| status `completed` / `incomplete` (`max_output_tokens`) / `incomplete` (`content_filter`) / `refusal` content | `end_turn` or `tool_use` / `max_tokens` / `refusal` / `refusal` with the refusal text |
| usage | `input_tokens` minus `cached_tokens` → `input_tokens`, `cached_tokens` → `cache_read_input_tokens`, `output_tokens` (which include reasoning tokens) → `output_tokens` |
| streaming | `response.output_text.delta` → text deltas; each `function_call` is emitted whole when its `response.output_item.done` arrives; `response.completed` / `response.incomplete` carry the stop reason and usage |
| HTTP errors | the upstream status, mapped by the failure policy above; `context_length_exceeded` becomes `prompt is too long` |
| `response.failed` and stream `error` events | `rate_limit_exceeded` → 429, `server_error` → 500, `invalid_prompt` and image errors → 400, others → 502 |
| `count_tokens` | `POST /v1/responses/input_tokens` with the same input, instructions, tools and tool choice (an exact count from OpenAI, not an estimate) |

Strict/evidence behavior on this path: strict requires an explicit terminal status and a recognized terminal event; a missing/incomplete/unknown terminal fails rather than mapping to normal completion. Requested effort is never sent; compat records `effort_degraded`, strict fails before the request with `effort_unavailable`. Model evidence records the configured/sent model and the `Model` reported by the response when present; strict server validation rejects a mismatch. Capability table: `max_tokens` native, `stop_sequences` unsupported, `sampling` approximate, `structured_output` unsupported, `parallel_tool_use` unsupported, `search_domains` unsupported.

Not mapped:

- `stop_sequences` and `top_k`: Not sent. `sampling` is approximate because `top_k` is not representable.
- `output_config.effort` / `/effort`: not sent as `reasoning.effort`, because `OPENAI_MODEL` can name a model without reasoning support, which rejects the parameter (strict mode rejects; compat degrades with a diagnostic).
- Reasoning items: returned reasoning is dropped and not replayed on the next turn. Requests use `store: false` and no `previous_response_id`, so reasoning models start each turn without their earlier reasoning.
- The `is_error` flag of a `tool_result`: `function_call_output` has no error flag, so only the result text is sent.
- Hosted tools (web search, file search, code interpreter, ...), images in assistant turns, media types other than images and PDF, and output items other than messages, function calls and reasoning (rejected as errors).
- Function call arguments are not streamed incrementally; a tool call arrives whole.
- Error messages are prefixed `OpenAI:` but still appear inside the server's generic `Gemini returned HTTP ...` wording.

## Compatibility matrix and verification status

| Scenario | Status | Acceptance check |
|---|---|---|
| Text, non-streaming and streaming | Supported | `server` tests; deltas merged into one block; e2e `text` |
| System prompt and system messages | Supported | `translate` tests |
| Claude Code built-in tool schemas | Supported | `testdata/claude-code-tools.json`, captured from Claude Code 2.1.329, passes unmodified; every e2e scenario sends the tools Claude Code really declares |
| Tool call → tool result → answer | Supported | `provider` wire test replays the signature through genai serialization; e2e `read`, `edit and write` and `bash` check the result content, the replayed signature and the file changed on disk |
| Parallel tool calls | Supported | Each call gets its own ID; results are sent in call order (`translate` test, e2e `parallel tool calls`) |
| Images and PDFs, including inside tool results | Supported on direct providers; ACP images only when advertised; ACP PDFs/text/binary omitted (strict rejects) | `translate`/`provider` tests; ACP attachment plan tests |
| Tool result precision and parameter fidelity | Supported | `translate` tests preserve `json.Number` exact values, CJK, escapes, newlines, empty strings/arrays and null; strict schema checks reject invalid types/required keys |
| Upstream errors | Supported | Status mapping table test; reason/stage/retryable headers and error fields |
| `count_tokens` | Supported, estimated on Developer API and ACP | `provider` and `server` tests |
| Session resume | Supported | Stateless tool IDs; e2e `resume` checks that `claude -p --resume` replays the earlier call with its signature and its result |
| Strict protocol validation, evidence and traces | Implemented and covered by scripted tests | `server`, `translate`, `provider`, `protocol`, `cmd/neoswitch` tests using fake ACP and `httptest` upstreams; see verification note below |
| Resource budgets and slow-reader stopping | Implemented and covered by scripted tests | `protocol` budget tests and ACP turn budget tests; per-kind reservations and release reasons |
| Claude Code permissions | Supported | e2e `permission denial`: a refused Bash call reaches the model as an `error` function response and the command does not run |
| Hooks | Supported | e2e `hooks`: project `PreToolUse` and `PostToolUse` hooks fire for a model tool call and receive the NeoSwitch tool ID |
| Skills | Supported | e2e `skill`: a project skill is advertised, invoked through the Skill tool and its instructions reach the model |
| Subagents | Supported | e2e `subagent`: the Agent tool's subagent sends its own request and its answer returns to the parent |
| MCP tools | Supported | e2e `mcp`: a deferred MCP tool from `claude mcp serve` is loaded with ToolSearch and called |
| Antigravity OAuth via ACP | Supported as an opt-in local adapter | Uses the official `agy acp` process through `github.com/coder/acp-go-sdk` and never reads OAuth tokens. Concurrent sessions, streamed text, usage and stop reasons are passed through. A conversation's session is continued with only its new message, and no prompt exceeds the 192,000 bytes `agy` reads ([antigravity.md](antigravity.md)). `provider` tests drive a scripted ACP server for concurrency, streaming with split escapes, single and parallel tool calls (`tool_uses`), `systemPrompt.append`, images, cancellation, agent exit, a stuck agent, session reuse, system instructions that only grew at the end, split prompts and Google's refusals. The scripted server refuses any prompt over agy's limit. Images are sent when `agy` advertises them; PDFs are marked as omitted |

The e2e scenarios live in `e2e/` behind the `e2e` build tag and run in CI. Each runs the real Claude Code CLI (`claude -p`, with a temporary home and config directory) through an in-process NeoSwitch proxy against a scripted Gemini server, which returns function calls with thought signatures and answers 400 when the next request does not carry what Claude Code should have sent back. They need no Gemini key or Anthropic login. One scenario (`TestClaudeCodeThroughAntigravity`) runs the Antigravity ACP route against a scripted `agy`. It checks that a tool loop continues one ACP session and sends it only the new message, and that Claude Code sends its request-class header from the project setting NeoSwitch writes. Session reuse rests on both. Run them with `go test -tags e2e ./e2e/`; `CLAUDE_CLI_PATH` selects the Claude Code executable.

### Verification note for protocol reliability work

The strict-mode, evidence, trace, budget, attachment/segment and recovery guarantees in this document were verified in this workspace with Go unit/integration tests using a **scripted ACP server** (`internal/provider`) and **`httptest` upstreams** (`internal/server`, `internal/provider`, `internal/translate`, `internal/protocol`, `cmd/neoswitch`). The real Antigravity ACP (`agy`/Google OAuth), Gemini Developer/Vertex and OpenAI Responses upstream paths were **not exercised live** for these guarantees and are **unverified** against real endpoints. Scripted tests verify NeoSwitch's protocol handling; they cannot prove live model identity, live effort support, real tool execution, file writes or that tests were untouched. Use a workflow's external evidence/acceptance checks for those claims.
