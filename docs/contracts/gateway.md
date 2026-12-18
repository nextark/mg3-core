# Contract: Gateway (`mg3-control`)

## Purpose

The gateway is the single ingress door for all LLM traffic. There is NO
authentication (operator ruling 2026-10-28 — a single-operator, ~~loopback-only~~
deployment): any ~~loopback~~ caller may call any route and read any job or
generation id. **AMENDED 2026-11-09 (R1):** LAN-trusted, WAN-blocked; the 9090
bind is all interfaces by design (`core/cmd/mg3-control/main.go` `defaultBindAddr =
"0.0.0.0:9090"`), other LAN consumers exist, and the host firewall blocks the
WAN. There is no per-route authentication. Only the D15 control↔execution
stream (`127.0.0.1:9101`) and the optional pprof door (refused unless its
address is loopback) bind loopback. Deferred option — owner
`core/control/gateway`, trigger "a caller outside the LAN": wire the
`mg3_shared.security.verify_body` semantics (:
domain-separated, constant-time, timestamp-bounded, optional nonce replay) in
front of the route table. Not built; no auth code until the trigger. The
deferred-HMAC trigger covers a caller OUTSIDE the LAN; LAN egress to the remote
llama-servers is a separate plaintext hop and the same option applies when that
egress leaves the trusted segment. The declared numeric priority (0-5; 0 is the
operator's P0 root lane, admitted only from a `root_lane_personas` persona) is
honored as-is; absent it,
the selected persona's `priority.default` rules (never a job class, purpose or
model label). The gateway admits a job exactly once under a stable identity,
hands it to the durable queue, and answers status and receipt reads. It owns no physical GPU, no lease, and no
backend port; every LLM request enters only here. The OpenAI-compatible chat
surface is the ecosystem-standard wire; the async receipt and lease surfaces are
redesigned cleanly for v1.

## Invariants

> Operator ruling 2026-10-28 (recorded in an internal design note
> "admission-simplification packet"): the admission complexity is
> overengineering for this single-operator, ~~loopback-only~~ deployment and is
> stripped. There is NO authentication or authorization on :9090. INV-gateway-4
> (uid mandate), INV-gateway-5 (scoped-idempotent family identities) and
> INV-gateway-6 (id-scope checks) are DELETED with their contract text;
> INV-gateway-2 is AMENDED as stated below.
>
> AMENDED 2026-11-09 (R1): LAN-trusted, WAN-blocked; the 9090 bind is all
> interfaces by design (see "Purpose" for the model and the deferred option).

- INV-gateway-1: All LLM traffic enters only the gateway HTTP surface; no
  consumer calls a backend port, a lease port, or the queue directly. Owner:
  core/control/gateway.

  The parallel run is over: mg3-control holds the ingress and the old stack's
  gateway is retired, so a `/healthz` of any other shape is a foreign surface
  (INV-installer-6's `unrecognized_shape`).
- INV-gateway-2 (AMENDED by operator ruling 2026-10-28; AMENDED AGAIN
  2026-12-14 for the P0 root lane): the declared numeric priority (body
  `priority`, legacy `queue_priority`) 0-5 is honored as-is — never a job
  class, purpose or model label, never re-derived, re-floored or capped;
  absent a declaration, the selected persona's `priority.default` rules
  (INV-queue-3's amended ladder). A declared value outside 0-5 is the
  INV-gateway-7 rejection. Declared 0 is the operator's P0 root lane: the
  gateway passes the declaration through as-is and the QUEUE is the single
  gate owner — a declared 0 from a persona outside `root_lane_personas` is the
  named INV-gateway-7 rejection (never a silent downgrade); a receipt echo
  reports the admitted priority as-is, 0 included. Owner:
  core/control/gateway.
- INV-gateway-3: A retry of an admitted identity (repeated prepare/release for
  one stable identity) returns the durable receipt in any state and never mints a
  second job; a non-idempotent enqueue accepts only the `queued` state. The
  receipt status is the durable outcome's TRUE state (the queue row is the one
  durable receipt, INV-queue-1): a cancelled or errored job answers
  `cancelled` / `error`, never a folded "done", and a terminal receipt carries
  both the `already_released` and the `terminal` marker — the typed terminal
  receipt every retry path stops on (terminal-exactly-once). Owner:
  core/control/gateway.
- (INV-gateway-4, INV-gateway-5, INV-gateway-6 DELETED by operator ruling
  2026-10-28 — see an internal design note "admission-simplification packet". The
  uid mandate, the scoped-idempotent family identities and the id-scope checks
  died with authentication: `idempotency_uid` is optional and is the durable
  identity ALONE, and every caller may read every id.)
- INV-gateway-7: The public error `code` of a rejected enqueue is the stable
  v1 value `admission_failed` and is unchanged across releases; the precise
  rejection rides `upstream_code` on the same error object, sanitized to
  lowercase ascii alphanumeric, `_` and `-`, at most 64 characters. Owner:
  core/wire.
- INV-gateway-8: A streaming client stream is bound to one durable generation.
  The simple case replays the completed answer as SSE chunks. The restart case
  re-attaches to the SAME generation: a deterministic successor identity
  derived from the interrupted job (a retry mints no second job), recovery
  requires released execution ownership first (a dead process alone does not
  release it), and the already-published prefix is preserved — a restarted
  generation is never appended to it (no duplicate job, no lost output).
  Owner: core/control/gateway.
  Amendment (2026-11-12, CO-17): execution ownership is recorded at the
  accept (the offer's accepted ack, or a late accept), before the queue row
  can read running, so a release-all `job.quiescent` that follows the
  running row always finds it.
  Amendment (2026-10-29, live in stream.go): the ownership-release requirement
  guards generations whose work RAN. A generation still in `admitted` never
  ran — no quiescent/Result will ever come for it — so its stale ownership
  releases at resume and the restart proceeds (202); only an interrupted
  generation with unreleased execution ownership is refused
  (`409 generation_not_released`). Rationale: a dead caller's queued job
  otherwise blocked its own resume forever behind an ownership flag that no
  living execution would ever clear. Pinned by
  TestINV8ResumeRefusedWhenOwnershipNotReleased (interrupted + unreleased →
  409) and TestINV8ResumeAutoReleasesAdmittedNeverRanGeneration (admitted →
  202 + the row flips released).
  RATIFICATION (2026-10-30 operator law, recorded 2026-11-01 — decision O25):
  the caller-gone path CANCELS the run (`stream_client_disconnected`) BY
  DESIGN — "an ESC must NOT leave the job queued or being inferred" — and
  interruption survival is exactly this successor-resume mechanism, never a
  live job detached from the caller socket. Do not "fix" the cancel-on-
  disconnect into survive-disconnect: that re-breaks the ESC contract (the
  recurring regression class). Observability gaps (e.g. surfacing the
  successor uid on the cancelled job's poll response) are fixed on the
  surface, never by weakening this invariant. Pinned by streamresume_test.go.
  RESTART CASE (2026-11-02, operator: "the running session should survive a
  gateway restart and auto resume"): the GATEWAY leaving is not the caller
  leaving. `Server.Drain` (main.go runs it before the HTTP shutdown) ends
  every blocking wait in-band with the retryable terminal
  `gateway_restarting` — an SSE error frame + `[DONE]` on a committed stream,
  a plain 503 otherwise — and cancels nothing: the run keeps executing, boot
  recovery re-adopts it, its result lands through the stream paths. The
  caller's retry of the SAME identity (`meta.idempotency_uid`) adopts the
  generation (INV-queue-1). A caller that adopts a generation ALREADY RUNNING
  takes no live deltas (it missed the published ones and the prefix is not
  durable): it heartbeats and is answered the whole synthesized completion
  at the end — never a tail that starts mid-answer. The identity is the
  CALLER'S to supply (the gateway derives none for uid-less bodies — the
  2026-11-01 external lesson): the OpenCode plugin's `http.request` hook sets
  it from the body's sha256 for the mg3 provider, and its `retry` hook
  resumes a mg3 turn cut by a transport failure or an interrupted stream
  once `/healthz` is ready (bounded). Pinned by restart_survival_test.go
  (drain keeps the run, re-attach gets the whole answer) and the plugin's
  identity/recovery tests. Boot recovery terminalizes a running job as
  `execution_lost_result` only on its OWN generation's release proof, which
  only a `job.quiescent` naming that job (or the release-all) writes — a
  sibling of the same capability finishing elsewhere never does (CO-65,
  pinned by core/control/gateway reattach_test.go).
- INV-gateway-9: Native session identity (advisory row data; the continuation
  state machine that once read it was deleted by the 2026-10-28 ruling): the
  gateway reads the ACTUAL native session only from the
  `x-opencode-session-id` header (installed OpenCode sends it for the actual
  child); `X-Session-Id` and `x-opencode-session` remain fork-ROOT affinity —
  they feed the session_id / session-lock derivation, never the continuation
  identity; the two must not be conflated. The value is admitted into the
  durable row as native_session (validated against
  `[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}`; anything else reads as absent),
  alongside the repository identity. The hint is ADVISORY for retry identity: adding it
  across a restart/retry changes no canonical request ID, overwrites no
  first-admitted payload, and mints no second job; changed canonical
  content/model still conflicts; same-session native retry/recovery is
  preserved. A missing or malformed native identity
  disables the continuation preference for the admission — it does not invent
  a model, replace session_id, or cancel normal dispatch (the runtime member
  is resolved at the queue's dispatch decision, INV-queue-13, not here);
  clients that do not send the native-session header take no continuation
  preference; their session identity continues to feed only the session
  lock. The parent/root identity
  (session lock, parent-job dependencies) stays separate from the actual
  child identity. Owner: core/control/gateway.
- INV-gateway-10: Ephemeral thinking is never replayed; tool history always
  is. At ingress admission — before the request body is bound into the
  identity digest and before the payload is persisted or forwarded — every
  assistant history message is rebuilt to exactly role/content/tool_calls
  (the closed rebuild: no reasoning field, under any provider spelling
  (reasoning_content, reasoning, ...), can survive it into a backend render),
  an assistant turn carrying neither content nor tool_calls is dropped, and
  structured tool_calls and the tool results that follow them ride through
  unchanged (the typed chatMessage carries tool_calls for exactly this
  reason). A `tool_calls` value that is present but not a JSON array is the
  named rejection `invalid_tool_calls` (fail closed at the untrusted
  boundary, never a silent drop). Non-assistant messages pass through
  verbatim and the normalization touches only the `messages` element;
  response-side reasoning streaming is untouched (the strip is admission-side
  only). Because the strip runs before the digest, a retry whose history
  differs only in its thinking channel is the SAME identity (INV-gateway-5's
  drift rule is unchanged for caller-owned payload). Owner:
  core/control/gateway.

## Wire / state

OpenAI-compatible chat surface (v1). The split (mg3 ground truth,
 — operator request 2026-10-28):

- POST /v1/chat/completions — the BLOCKING OpenAI-shaped surface. The request
  runs as a normal queued job (queue-first) and the COMPLETED turn is answered:
  stream=true replays it as the synthetic two-chunk SSE (a head chunk carrying
  the answer delta — content / reasoning_content / tool_calls re-indexed with
  their OpenAI `index` — and a tail chunk carrying finish_reason + usage, then
  [DONE]); otherwise a 200 chat.completion body (the pinned member set below;
  usage is the run's own counts, else mg3's estimated fallback ~1 token per
  4 chars). A NON-STREAM wait is bounded (600s, the MG3_GATEWAY_TIMEOUT
  default) and falls back to the async receipt so the caller can poll — never
  a hang; a STREAM wait heartbeats every tick and has no fixed ceiling
  (2026-11-02: a running 10-minute turn is not "still queued" — the ceiling
  cut it, the caller retried and the turn ran twice): it ends on the terminal,
  the caller's disconnect or the gateway's drain. Disconnect cancels the run
  (O25) and answers the receipt. A terminal run that reached
  its end WITHOUT a retained answer is the named 502 `generation_failed`, never
  a fabricated success. "Answer" is the execution plane's answer rule
  (docs/contracts/execution.md, Completion signal: a finish reason AND
  content, reasoning or tool calls); the projection never fabricates a
  `stop` for a stored body with no finish reason — it is the named
  `result_invalid` (2026-11-14). A reasoning-only `length` turn is an answer
  and is answered as stored (`finish_reason: "length"`). `stream` is a DELIVERY preference of the caller: the
  stored run is always a completed turn. The admitted payload carries
  stream=false; when a streaming caller is attached the EXECUTION plane asks
  the backend to stream and forwards every delta object live (content /
  reasoning_content / tool_calls fragments — the retired queue_stream's
  partial deltas), while the retained completion is synthesized from the
  same accumulation (tool_calls merged by index, finish reason, usage), so
  the stream and the stored turn cannot disagree. Without a streaming caller
  the body passes through verbatim.
- POST /v1/chat/completions/async — the receipt surface (what persona-m/persona-n/
  persona-mu callers use): a new admit answers 202 {"job_id","poll_url"}; a retry of
  one stable identity answers the durable receipt in any state (INV-gateway-3);
  a streaming request that finds a completed generation gets that replay as
  its one answer (SSE, no receipt before it), and every other request the
  receipt. Nothing on this route blocks or waits for the generation: a
  streaming request whose generation is not done gets the receipt at once
  and polls (2026-12-01; it held the response up to 300 s after the receipt,
  deaf to the caller's disconnect and to the drain, and appended the SSE to
  the JSON already sent).

Chat request (streaming or non-streaming). `x-opencode-session-id` is the
actual-native-session header (INV-gateway-9); `X-Session-Id` /
`x-opencode-session` are fork-root affinity. The wire contract (operator
ruling 2026-10-28):

- `model` (required) names a PERSONA — it must resolve to a registered persona
  name (e.g. `root`, `card-b-q4`). The optional body `persona` overrides
  `model` as the selector (the prepared-reply callers already send it).
  Unknown or absent selector -> 400 `bad_request` / `unknown_persona` with the
  valid persona names in the message. RESOLUTION carries mg3's wire-naming
  contract (the reference gateway's rules, +
  : a selector may spell the persona bare
  (`persona-p`), `mg3-`-prefixed (`mg3-persona-p` -> `persona-p`), or
  provider-qualified with either spelling on the slash tail
  (`openai/mg3-persona-p`), in any case — case-folded exact name first, then
  the `mg3-` strip/add convention). Long-working clients address personas
  by their `mg3-` wire form and were 400'd by an exact-name-only gate
  until this rule was restored (2026-10-30). The reference's retired model
  alias table and coder/persona-m substring heuristics are deliberately not
  ported: a name that resolves to no registered persona is rejected — never
  guessed onto a lane.
- optional `priority` integer 0-5 (the legacy key `queue_priority` is accepted
  too — one two-key lookup, `priority` primary) is honored as-is; out of range
  -> the INV-gateway-7 rejection. Declared 0 is the operator's P0 root lane:
  the queue's `root_lane_personas` allowlist gates it (a declared 0 from an
  unlisted persona is the named INV-gateway-7 rejection, never a downgrade).
  Absent -> the selected persona's
  `priority.default`. The H2O interactive coder lane's pinned
  `queue_priority: 1` (the operator rule "h2o is p1"; mg3's home
  an internal design note) therefore resolves to 1 from ANY address: there is
  no subject registry or credential to register (INV-config-7 was deleted by
  the same ruling — a leftover `subjects` block fails the config load by
  name) and the classification never keys on `remote_addr`;
  tests/contracts/gateway/h2o_p1_test.go pins that so the loopback-trust bug
  class cannot return.
- optional `reasoning` (on | off | auto) and `reasoning_effort` (none | off |
  low | medium | high | xhigh | max): the think switch and strength (the
  reference gateway's `normalize_effort` + the worker's `enable_thinking` /
  per-effort `thinking_budget_tokens`, re-homed at admission —
  core/control/gateway/reasoning.go). Neither reaches the stored payload
  raw: the backend sees `chat_template_kwargs.enable_thinking`, a
  template-valid `reasoning_effort` and the persona's
  `thinking_budget_tokens` when the caller set none. The strength the backend
  sees is folded onto the **target model's** vocabulary (operator 2026-12-05):
  a model declares `reasoning_efforts` in models.json (the closed set its
  backend accepts) and the caller's tier maps to the nearest level it defines —
  the model-q4 family's `["low","high","xhigh"]` keeps xhigh and folds medium→high,
  max→xhigh, never forwarding a word its chat template raises on. The model family
  family (`card-1-model-q`, `card-a-q6`, `card-b-q4`, `card-b-model-1`) declares
  `["low","medium","xhigh"]` (operator 2026-12-09, verified from the pack
  templates): xhigh is the template default and `high` is not a level — it
  folds up to xhigh, and model-q's Model-B template raises on a raw `high`. A
  model declaring none keeps the gateway's fallback map (low | medium | high;
  xhigh/max map to high) — correct only for a model whose template truly
  accepts high; every model-family lane now declares its real set instead.
  none/off disable thinking and forward no effort. Absent fields
  leave the body untouched (the model's default); a malformed value is the
  named 400 `invalid_reasoning` / `invalid_reasoning_effort`, never a silent
  drop (a raw value reaching the chat template was the 2026-11-02 `run_failed`
  500 class).
- optional `idempotency_uid` (64 hex when present): a retry with the same uid
  adopts the existing job/receipt instead of minting a new one — keyed on the
  uid ALONE. The uid rides `meta.idempotency_uid` (the reference wire
  location, `idempotency_uid_from_body`; a top-level
  `idempotency_uid` is accepted as the fallback spelling, and a present
  non-string meta uid is the named 400 `invalid_idempotency_uid`). A uid'd
  admission releases its prepared reservation ATOMICALLY in admission (the
  reference idempotent-admission contract, `_admit_prepared`: prepare ->
  release -> the released receipt — INV-queue-2 released exactly once), so
  the receipt answers queued/running/done/error/cancelled and the job is
  runnable: an unreleased reservation would strand it (the PREPARED surface's
  caller-owned release is a different protocol and is unaffected). A uid'd
  admission whose resolved PERSONA names a scoped identity family mints that
  family's stable id — `persona-p-async-v1-<sha256 of the canonical
  {"version":1,"authenticated_subject":"service:mg3-chat",
  "idempotency_uid":uid}>` (persona `persona-p`; the `persona-n` family uses prefix
  `persona-n-async-v1-` and subject `service:persona-n`) — exactly the
  derivation the callers' own `submission_identity` verifies byte-for-byte
  (the subject is a FIXED per-family contract constant, not a resurrected
  auth/subject system; the canonical rendering is compact JSON with member
  names sorted). A uid'd admission outside every family mints
  `async-v1-<sha256(uid)>`.
- optional `named_model`: an opaque pass-through to the job's NamedModel
  (INV-queue-14) — compared, never interpreted.
- optional `subject`: the caller's opaque label (the queue's `subject` column,
  carried through untouched — routing/display only, nothing keys on it). The
  admission lands it on the durable queue row and the `/v1/queue/rows` read
  reveals it; the queue viewer's queue pane shows it as the row's "who" (the
  caller — e.g. `panel:<participant>` from the panel's review lanes —
  not the model alias the persona names). Absent or empty = no label declared
  (the wall's designed-empty `—`).
- everything else in the request is ignored. No Authorization header handling
  of any kind: any ~~loopback~~ caller may call any route (AMENDED 2026-11-09
  (R1): LAN-trusted, WAN-blocked; the 9090 bind is all interfaces by design).

Body admission follows the reference (+
): every body-reading route (chat, prepared, lease)
reads under ONE 10 MiB bound (`MAX_REQUEST_BODY_BYTES` default — vision QC
clients legitimately exceed a 1 MiB cap with base64 image blocks in
`messages`; the prepared payload is the same chat payload), and the rejection
is TYPED so clients classify it: over the bound is 413
`request_body_too_large` on the chat AND prepared routes; the lease route
keeps its closed 400 shape (`bad_request`, "lease request body is
unreadable") for an over-bound body. On chat, a
malformed body or a valid non-object is 400 `invalid_json` (messages "malformed
JSON request body" / "request body must be a JSON object"). The reference's
double-encoded-object compatibility is kept: a JSON string whose contents are
a JSON object is unwrapped. An empty body decodes as `{}` and fails the
messages check like any other message-less request.

```json
{
  "model": "root",
  "messages": [{"role": "user", "content": "..."}],
  "stream": true,
  "priority": 1,
  "idempotency_uid": "<64 hex, optional>"
}
```

`messages` is normalized at admission (INV-gateway-10): assistant history
messages are rebuilt to exactly `role`/`content`/`tool_calls` — a reasoning
field never reaches a backend render and tool history always does.

Explicit profile demand (the optional `named_model` field; INV-queue-14 —
an opaque name, pass-through, no membership gate):

```json
{"model": "card-a-q6", "named_model": "card-a-vision",
 "messages": [{"role": "user", "content": "..."}]}
```

Ingress behavior for the selector / `named_model` (operator ruling 2026-10-28):

| request | behavior |
|---|---|
| selector (persona, else model) resolves to a registered persona (the `mg3-` wire-naming rule above) | admitted; routing only — never a profile demand, and never held on profile state |
| selector unknown or absent | 400 `bad_request`, upstream_code `unknown_persona`, the valid persona names in the message |
| `named_model` unknown | admitted — opaque pass-through (the registry-membership gate was dropped); the queue holds it for exactly that name, which no report can match |
| `named_model` registered, not loaded | admitted; the queue holds it in the `named_model_not_loaded` correctness hold for exactly that profile (INV-queue-14) |
| `named_model` registered, loaded | dispatches |

`named_model` absent = no explicit profile demand. The gateway's
profile-readiness source is the execution plane's REPORTED profile truth
(`wire.profile.state` — `FailClosedProfiles` is retired): nothing reported
reads as nothing loaded, and profile state is never invented. It affects
deliberate `named_model` demands only (the bottom two rows).

Non-streaming response: an OpenAI-shaped object. The **member set is pinned**
so a language binding can be validated against it (previously "OpenAI-shaped"
named the standard but pinned nothing):

```json
{"id": "chatcmpl-<id>",
 "object": "chat.completion",
 "created": 0,
 "model": "root",
 "choices": [{"index": 0,
              "message": {"role": "assistant", "content": "..."},
              "finish_reason": "stop"}],
 "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}}
```

`choices[].finish_reason` is one of `stop | length | tool_calls | content_filter`
— the OpenAI vocabulary. `usage` members are integers ≥ 0.

Streaming response: SSE `data:` chunks of a chat.completion.chunk, ending with
`data: [DONE]`:

```json
{"id": "chatcmpl-<id>",
 "object": "chat.completion.chunk",
 "created": 0,
 "model": "root",
 "choices": [{"index": 0,
              "delta": {"role": "assistant", "content": "..."},
              "finish_reason": null}]}
```

`delta` carries `role` on the first chunk only; `finish_reason` is non-null on
the final chunk only. A chunk carries exactly one `choices` entry.
`priority` (legacy `queue_priority`) is the ruling itself (INV-gateway-2).

Async idempotent receipt (HTTP 202; `status` and `priority` are the reference
receipt fields — `enqueue_response_payload` — the
long-working clients hard-require: submit_chat validates the status
vocabulary and the callers pin the echoed priority):

```json
{"job_id": "async-v1-<64hex>", "poll_url": "/v1/jobs/async-v1-<64hex>",
 "status": "queued", "priority": 3}
```

Job status read (HTTP 200). An unknown id is present-but-absent, not an
error. `result` rides a terminal run that retained one — the reference result
shape (`job_status_payload`) the rewrite clients parse
(`result.content` / `result.oai_raw` / `result.model` / `result.service` /
`result.timings.total_ms`), projected from the durable row's retained
completion body, executed-runtime key and telemetry record; provenance is
recorded facts only (empty when the row records none — never a fabricated
identity). `result.model` is the row's executed runtime — on a remote slot the
profile its admission observed serving, never the slot's declared anchor
. `result.service` is the runtime that served: the served model's own unit
(every local model names one, its card's resident included — CO-14), else the
model key (a runtime with no unit; a run on a remote slot always, since a
local unit sharing the key is a neighbour's), given only when the row records the device
that ran it (`executed_entry`, SE-9; a row completed before store v7 falls back
to its telemetry record's card); empty when neither records one. `error` (not shown) carries the durable error text of a failed
run:

```json
{"status": "done", "job_id": "async-v1-<64hex>", "priority": 1,
 "result": {"content": "...",
            "oai_raw": {"id": "chatcmpl-<id>", "object": "chat.completion",
                        "choices": [{"index": 0, "message": {"role": "assistant", "content": "..."},
                                     "finish_reason": "stop"}]},
            "model": "card-b-q4", "service": "mg3-llm-model-medium-27b.service",
            "timings": {"prompt_tokens": 210, "generated_tokens": 42, "total_ms": 3500.0}},
 "queue": {"position": 0, "slot_id": "card-<uuid>", "hold_reason": null},
 "execution": {"stage": "terminal", "purpose": "chat.interactive", "priority": 1}}
```

`queue.hold_reason` is drawn from the queue's hold vocabulary (receipt.json
x-version 3 = `core/control/queue/holds.go`); a hold is a per-dispatch-pass
fact the queue logs as `dispatch_hold`, not row state, so every status read
today carries null.

`priority` (top-level, every resolved read) is the reference
job_status_payload's priority echo (,
`int(st.get("priority") or 1)`): the clients' retry-adopt path reads it off
this body and compares it against the requested priority — the receipt echo
and this read must agree or the adopt path refuses the job.

An unknown id (HTTP 200):

```json
{"status": "not_found", "job_id": "async-v1-<64hex>"}
```

`not_found` means absent: an adopt-first client may admit.

Job cancel (`POST /v1/jobs/{id}/cancel`, no body; operator 2026-11-06, after
abandoned async jobs started an excluded runtime and shut Comfy down for answers nobody
read): a caller withdraws a job it no longer wants, by the id it was answered.
The route runs the client-gone clear path under the reason `caller_cancelled`:
a queued job is cancelled in place, every waiting claim for it at the arbiter
is withdrawn with it (the queue's withdrawal, CO-66c), and any offer in flight
is dropped at the actor, a prepared reservation takes its abandon mark, and a running job's
abort is requested from the execution plane, its row staying `running` until
the typed cancelled result lands (a render job's branch is the Render
surface's: its executor stops it). The cancel touches that job only, never the
rest of its session (2026-11-09: a session purge killed the next message sent
after an ESC). A caller whose wait runs out withdraws its job, unless it resumes the job by its
`idempotency_uid`: then the job stays queued and the caller's next ask adopts it (`Mg3Client.complete(resume=True)`,
2026-11-13). The answer is the job status read above (HTTP 200): the row's state
after the cancel, or an existing terminal unchanged, so a repeat is harmless.
A deliberate cancel is final: the generation turns terminal with its row and
never resumes, unlike a disconnect (O25). An unknown id is HTTP 404
`{"status": "not_found", "job_id": ...}`. An abort that could not reach the
execution plane is HTTP 503, `code` `cancel_failed`, `upstream_code`
`cancel_not_delivered`: the job runs on, and the caller may cancel again.
Every answer is one `job_cancel job= status_before= outcome=` line in
mg3-control's journal (2026-11-12, CO-18): `outcome` is the answered status,
`cancel_not_delivered` or `not_found`.

Receipt statuses: `prepared | queued | running | done | error | cancelled`,
each carrying the job id. `already_released` / `terminal` markers ride on
repeat admission; `already_released` rides queued/running/done AND the
terminal states (done|error|cancelled — which add the `terminal` marker), so
a terminal repeat is the typed terminal receipt (`already_released` +
`terminal`) every retry path stops on (INV-gateway-3), and its `status` is
the durable outcome's true state (`cancelled` / `error`, never a folded
"done").

Queue overview (HTTP 200):

```json
{"queue_depth": 2, "queued_depth": 2, "running_job_id": "async-v1-<64hex>",
 "running_priority": 1, "avg_job_secs": 45, "queue_lock": null,
 "execution_scheduler": {"continuation": null, "stages": {}}}
```

`queue_lock` is `null` when no card lock stands, and the standing lock's
`<ENGINE>-LOCK` word when one does — the operator's `mg3-lock` pin
(an internal design note; the field's one definition, docs/contracts/queue.md
"queue_lock"):

```json
{"queue_depth": 2, "queued_depth": 2, "running_job_id": "async-v1-<64hex>",
 "running_priority": 1, "avg_job_secs": 45, "queue_lock": "MODEL-Q-LOCK",
 "execution_scheduler": {"continuation": null, "stages": {}}}
```

The word is the arbiter's `CardLockSummary()` — every standing lock's `reason`
joined with `"; "` (one lock → its word, e.g. `"MODEL-Q-LOCK"`; several →
`"MODEL-Q-LOCK; MODEL-A-LOCK"`; none → `null`). It is display only (the wall
renders it beside the DRAIN countdown on the `cmdcore` stats line); it is set
and cleared by `/v1/card/lock` below, never by the overview.

`running_job_id`/`running_priority` come from the live running row (the earliest-started
when several lanes run; `""`/`0` when idle); `queue_depth` and `queued_depth` count the
queued and prepared rows, never a running one (a running job is `running_job_id`; the
example once read 3 against 2, and the rule is this sentence, 2026-11-13). An unreadable
queue store is HTTP 503 `status_unreported`,
`code` `queue_unreadable`, never an idle overview.

`execution_scheduler.continuation` renders `null`: the continuation engine
behind it was deleted by the 2026-10-28 operator ruling (the key stays, the
value is never an object).

Queue drain (HTTP 200) — `GET|POST|DELETE /v1/queue/drain`, the deploy drain
(INV-queue-24; `mgctl deploy` is its caller). `POST` with exactly
`{"until_unix": <seconds since the epoch>, "reason": "<who>"}` holds every queued
job below band 1 until the deadline and answers the standing drain; `GET` reads
it; `DELETE` ends it. A refused drain is HTTP 400, `code` `bad_request`,
`upstream_code` one of `invalid_drain_request`, `drain_reason_missing`,
`drain_until_not_future`, `drain_past_starvation_bound` (the deadline is past
the shortest window of a held band, min W(2..5) — P2's 15 min with the
defaults; the message names that window, the code
name is kept), and leaves nothing standing. The drain is not a field of the overview above (its mirrors are
strict); a held queued row reads `hold` `maintenance_hold` in the rows read.

An optional `"freeze_all": true` on POST is the default deploy's stronger
barrier. It drains pending queue offers before acknowledging, then prevents
new offers at every priority and new external GPU lease work. Queued rows
are retained; in-flight work can finish and release. The deadline may not
exceed 31 minutes, providing a bound if the client disappears. The receipt
includes `freeze_all: true`; this freeze is restored across control restart
until expiration or DELETE. `DELETE ?reason=<deploy reason>` clears only the
matching freeze for installer cleanup; an unqualified DELETE is an operator
release. A different requester cannot replace a standing freeze.

```json
{"drain": {"since_unix": 1730000000.0, "until_unix": 1730000600.0, "reason": "mgctl deploy abc1234"}}
{"drain": null, "released": true}
```

Card lock (HTTP 200) — `GET|POST|DELETE /v1/card/lock` (an internal design note;
the operator's `mg3-lock`/`mg3-unlock` are its callers). The one surface that
SETS and CLEARS the arbiter's standing card lock (arbiter.md D25) — the arbiter
ENFORCES it (the grant gate, `flipWarrants`, the restore suppression); this
route is the door, open like every route (operator ruling 2026-10-28 — no
auth). `card` is the EXACT governed card id (INV-arbiter-10: no aliasing),
`model_key` the registered model key the card is pinned to, `reason` the
operator's `<ENGINE>-LOCK` word (display only).

```json
GET    /v1/card/lock                     -> {"locks": [], "lock": null}
GET    /v1/card/lock?card=<cardID>       -> {"lock": {"card":"<cardID>","unit":"<model key>",
                                                     "reason":"MODEL-Q-LOCK","since_unix":1730000000.0}}
                                             {"lock": null}                      (no lock stands)
POST   /v1/card/lock
  {"card":"<cardID>","model_key":"<model key>","reason":"MODEL-Q-LOCK"}
  -> {"lock": {"card":"<cardID>","unit":"<model key>","reason":"MODEL-Q-LOCK",
               "since_unix":1730000000.0}}
DELETE /v1/card/lock?card=<cardID>       -> {"lock": null, "released": true}
                                             {"lock": null, "released": false}   (none stood: idempotent no-op)
```

Every 200 body is one `cardLockAnswer` (`cardlock.go`): `locks` (the all-cards
read, `omitempty`) and `released` (the DELETE's idempotent result, `omitempty`
— the drain's `released` semantics) may be absent, but `lock` has **no**
`omitempty`, so it is always present — `null` when the read names no lock (the
all-cards read always carries `"lock": null`; the per-card read with no lock is
`{"lock": null}`, not `{}`). A refused lock is HTTP 400, `code` `bad_request`,
`upstream_code` one of `missing_field` (a POST missing `card`, `model_key` or
`reason`, or a DELETE with no `card`), `unknown_card` (the card is not a
governed card) or `unknown_model` (the model key is not registered); a
malformed body is `invalid_card_lock_request` (one object, no unknown fields,
no trailing data — the drain body's one-object rule). Pinned by
`tests/contracts/gateway/cardlock_test.go` (the lifecycle walk + the named
codes) and the `card_lock` row of `open_routes_test.go`.

Queue rows read (HTTP 200) — `GET /v1/queue/rows`, the queue's display read
(`shared/spec/job-queue-rows.json`; the queue viewer is its reader). Its own route
because the overview above has strict mirrors in running services:

```json
{"rows": [{"job_id": "async-v1-<64hex>", "status": "queued|prepared|running",
           "priority": 1, "subject": "coder", "capability": "", "named_model": "card-1-model-q",
           "persona": "coding.q5", "queued_ts": 1730000000.5, "started_ts": 1730000004.25,
           "entry": "remote-device-a", "hold": "", "kind": "llm", "render_model": "", "media": "",
           "progress": null},
          {"job_id": "render-v1-<64hex>", "status": "running", "priority": 2,
           "subject": "albanian-ritual s3", "capability": "render.video", "named_model": "",
           "persona": "external", "queued_ts": 1730000001.0, "started_ts": 1730000002.0,
           "entry": "card-GPU-<uuid>", "hold": "", "kind": "render", "render_model": "model-render",
           "media": "video", "progress": {"phase": "sampling", "step": 12, "steps": 30,
           "rate": 1.8, "unit": "it/s", "updated_ts": 1730000030.0}}],
 "recent_generations": [{"job_id": "async-v1-<64hex>", "model": "card-1-model-q",
           "card": "GPU-<uuid>", "decode_tps": 47.6, "generated_tokens": 412,
           "finished_ts": 1730000000.0, "kind": "llm", "executor": "", "steps": 0, "rate": 0,
           "rate_unit": ""}]}
```

`rows` is every live row, running first, then queued in dispatch order, then
prepared; every row carries its `persona` (2026-11-17: a display says who waits as well as who runs).
Since 2026-11-17 (CORE-R2-a, "which one is being processed is not being marked")
a running row's `entry` is the chain entry that accepted it — the queue records
it at the accept as the row's `executed_entry` (the offer names the entry; the
terminal's job.result confirms it, and a result naming none keeps it), so a
remote slot's job, which holds no lease, is placed too. A queued row's `hold` is
the hold the last dispatch pass kept it in, in the queue's own vocabulary (the
hold table's reasons, `docs/contracts/queue.md`; the entry holds' causes
`lease_held` / `unreachable`, named only when every entry of the job's chain is
held for one, with `entry` the first such entry; `cooldown_held`, the refusal
cooldown's `dispatch_hold` key; since x-version 6 the INV-queue-19 gate's
`p1_demand_deferred` and `elastic_deferred`), empty when the job is simply next in order
(behind work on a busy entry, or the pass's pick) and on every running or
prepared row; `entry` is empty on a prepared row. Since 2026-12-10 (the flip
wedge's durable fix, docs/FINDINGS-card-a-flip-wedge-20261210.md) a queued row
carries `hold_detail`: the hold's substance in words beside `hold` — the
arbiter's refusal message for a `lease_held` hold (`flip: the card's resident
is being stopped`, `flip hold`, ...) — so a held row reads as WHY, not only as
a cause code. Empty on every hold that names its reason itself, on every
running row, and on every row with no hold; presentational only (the hold
ladder keys on `hold` alone). A queued row whose hold carries them also names
`hold_facts`: the refusing gate's scalar facts at the refusal second (the
capacity gate: live load, ceiling, occupant job ids — operator 2026-12-07: "if
it is capacity held you can tell exactly at that exact second in time what was
in fact on all three slots"); empty when no gate recorded facts. Since
x-version 7 the answer carries
`live_decode_tps` at the top level: each entry's live aggregate decode rate in
tokens/s across its concurrent slots while it serves (the trailing 10 s of the
chunk stream — the queue's own window tracker, the aggregate IS the sum of the
entry's concurrent slots). Only entries with a non-zero trailing-window rate
appear (absent = not streaming, which a wall reads as 0); the field is omitted
entirely when nothing streams. A display read: finished-generation data
(`recent_generations`) remains the finished truth. Since x-version 4
 every row carries `kind` (`llm` | `render`): a render
row's `persona` is its executor and its `named_model` is empty; it carries
its `render_model`, its `media` and, while it runs, `progress` (its
executor's last report: phase, step, steps, rate, unit, updated_ts; null on
every other row and before the first report); a render row's hold may also
read `executor_absent` (no slot of its executor waits for its cards) or
`host_ram_busy`. `recent_generations` is the newest ten measured generations, newest first
(the unknown record carries no measurement and never appears); each carries
`kind`, and a render generation (model `render:<model>`, no token figures)
its `executor`, `steps`, `rate` and `rate_unit`. Labels are opaque,
no payload or text crosses, and both arrays render empty rather than null. An
unreadable store is `503 status_unreported` (`queue_unreadable` or
`telemetry_unreadable`), never an empty list.

Queue metrics read (HTTP 200) — `GET /v1/queue/metrics`, the queue's metrics
(`shared/spec/job-queue-metrics.json`,
INV-queue-27; readers: the sentinel's `queue_idle` and `generic_persona`
sources and the queue viewer). Evidence for tuning the band windows; no
scheduling rule reads it (R7). `generic_personas` (x-version 2, 2026-11-25):
one row per (persona, subject) whose admission named a GENERIC persona, a
registry model key, since the control's start (`genericpersona.go`). Such a
request is served exactly as any other; the row is the report that its caller
must move to a dedicated persona (the first use of a pair is also logged
`generic_persona`):

```json
{"since": 1795600000.0, "idle_with_work_alarm_secs": 120,
 "entries": [{"entry": "card-GPU-<uuid>", "loaded": "card-b-model-1", "switches_1h": 1, "switches_24h": 9,
              "switch_secs_24h": 1260, "load_ms_median": {"card-b-model-1": 75600},
              "switch_secs_median_24h": 95, "idle_with_work_secs_24h": 0,
              "idle_with_work_now": {"since": 1795603000.0, "secs": 190, "job_id": "async-v1-<64hex>",
                                     "priority": 3, "hold": "none"}}],
 "bands": [{"band": 2, "window_secs": 900, "started_24h": 140, "wait_p50_secs": 4, "wait_p95_secs": 410,
            "wait_max_secs": 880, "over_window_24h": 0}],
 "render": {"slots_waiting": 0, "running": 0, "stalled_24h": 0}}
```

`entries` is every chain entry the registry declares plus any observed since the
start, sorted. `loaded` is what the execution plane reports loaded now. The
switch figures come from the queue's in-memory switch log since `since` (the
control start): a switch is a change of an entry's reported loaded runtime to a
runtime (a reload after the entry was emptied counts), and its full time runs
from the change away to the first accept of a job for the new runtime that
waited for it (on a local card from the accept the load is for until the load).
`load_ms_median` is the median `job_telemetry.switch_ms` per runtime of the
stored generations on that entry that loaded their backend. `idle_with_work_now`
is the entry's standing idle-with-work spell (null when none): the best waiting
job, its band and its hold in the queue's vocabulary (`none`: nothing names it),
weighed against `idle_with_work_alarm_secs` (config
`queue.idle_with_work_alarm_secs`). `bands` is always bands 1..5: the waits
(`started_ts − queued_ts`) of the jobs started in the last day that the store
still holds, nearest-rank percentiles, and how many exceeded `W(band)`. `render`
is the render lane's (Render surface below): executor slots waiting, render
jobs running, render jobs failed `render_stalled` in the last day. An
unreadable store is `503 status_unreported` `queue_unreadable`, never empty
figures.

Render surface (, §5 Packet C and Appendix A;
INV-queue-26; `shared/spec/job-render-job.json`, `job-render-next.json`,
`job-render-progress.json`, `job-render-finish.json`): render jobs (an
executor's render-backend work, External's) are queue rows. The executor registers each
job; mg3 decides when and on which of its declared cards it runs; the
executor's slots pull their assignments, report progress and the end. Routes
(`core/control/gateway/render_routes.go`, the lane in `render_lane.go`):

```text
POST /v1/render/jobs            201 {"job_id": "render-v1-<64hex>", "status": "queued"}
                                200 the same for an existing non-terminal ref (priority updated if queued)
                                400 render_* (C.3) · 409 render_ref_conflict | render_ref_finished
                                503 render_capacity
POST /v1/render/next            200 {"job_id", "external_ref", "card", "lease_id", "heartbeat_secs",
                                     "model", "media", "workflow"}
                                204 nothing within wait_secs
                                400 render_executor_unknown | render_cards_invalid | render_slot_invalid
                                    | render_wait_invalid
                                409 render_slot_busy | render_slot_replaced
POST /v1/render/jobs/{id}/progress  200 {"state": "running" | "cancel"}
                                400 render_progress_invalid · 404 not_found
                                409 render_lease_mismatch · 410 render_job_finished
POST /v1/render/jobs/{id}/finish    200 {"state": "done" | "error" | "cancelled"}
                                400 render_finish_invalid · 404 · 409 render_lease_mismatch
                                410 render_job_finished
POST /v1/jobs/{id}/cancel       existing route; render branch below
GET  /v1/jobs/{id}              existing route; a render row's status and result
```

Errors use the gateway envelope (`code` `bad_request` / `conflict` / `gone` /
`unavailable` / `not_found`, `upstream_code` as above). Every body is one
strict JSON object: an unknown field, a value of the wrong JSON type or a
trailing second value is 400 `render_body_invalid`.

Registration body: `{"executor", "external_ref", "priority", "model", "media",
"workflow", "subject", "cards", "min_vram_mb", "host_ram_bytes",
"expected_secs"}`. Checked in this order, each a 400 with this
`upstream_code`: `render_executor_unknown` (not in cards.json
`render.executors`); `render_ref_invalid` (`^[A-Za-z0-9._:-]{1,128}$`);
`render_priority_invalid` (an integer 1..5, required; a JSON string is not
one); `render_model_invalid` (`^[A-Za-z0-9._-]{1,64}$`);
`render_media_invalid` (`image|video`); `render_cards_invalid` (1..N distinct
cards of the executor's list); `render_resources_invalid` (`min_vram_mb`,
`host_ram_bytes`, `expected_secs` integers >= 0, absent = 0);
`render_label_invalid` (`workflow`, `subject`: optional display labels,
`^[ -~]{0,64}$`); then 503 `render_capacity` when the executor's
non-terminal rows reach its `capacity` (retryable). Identity: `job_id =
"render-v1-" + hex(sha256(executor + "\x00" + external_ref))`. Re-registering
the same ref answers a non-terminal row with 200 and never duplicates it; a
QUEUED row takes a changed `priority` (External's "highest priority" button)
and keeps its `queued_ts`; every other field must match or the answer is 409
`render_ref_conflict`; a terminal row answers 409 `render_ref_finished` (a
re-run uses a new ref). `expected_secs` is validated and not stored.

Slot poll: `{"executor", "slot" (^[A-Za-z0-9._-]{1,64}$), "cards" (a
non-empty subset of the executor's cards), "wait_secs" (1..60, default
25)}`. A slot with a running job is 409 `render_slot_busy`; a second poll from
a waiting slot replaces the first (the first answers 409
`render_slot_replaced`). The poll registers the slot and wakes the dispatch
pumps (the existing per-card lanes run render jobs too: the stream listener's
seam delegates the render channel to the lane). The queue offers a render job
to an entry when a waiting slot of its executor lists it (a slot whose poll
has ended takes no job), no render job runs
there, and no managed lease on it is active with a running job (a parked or
idle managed lease is free: the arbiter flips it by its own rules or answers
busy). The lane then takes the oldest such slot and claims the card from the
arbiter (docs/contracts/arbiter.md, the render lane's claims): the
executor's parked lease renewed for the job, or an acquire under the job's
stable owner `render:<job_id>` (one claim and one arrival however often it is
retried), ttl = the card's `heartbeat_timeout_secs`, the job's `min_vram_mb`
and `host_ram_bytes`. Granted: the slot's poll answers 200 with the
assignment and the row turns running with `executed_entry` = the card.
`insufficient_vram` / `resource_mismatch`: the walk tries the job's next card.
Any other refusal: the job stays queued (hold `lease_held`, or
`host_ram_busy`), the arbiter keeps the claim as waiting demand and the next
pass retries. No slot waiting: the job waits held `executor_absent`. Nothing
offered within `wait_secs`: 204. A render job never reaches the execution
plane.

Assignment: `heartbeat_secs` = the card's `heartbeat_timeout_secs / 6` (30 s
today), never below 1 (a timeout under 6 s rounded to 0: no interval for the
executor and no sweep, 2026-12-01): post progress at least that often in
every phase (loading and saving included), so one late beat never kills a job.

Progress: `{"lease_id", "phase" (loading|sampling|decoding|saving), "step",
"steps" (0 <= step <= steps), "rate" (finite >= 0), "unit" (it/s|s/it)}`,
all required. It stores the report (the rows read's `progress`), renews the
lease (ttl = the card's `heartbeat_timeout_secs`, phase active, the job
named) and answers `{"state": "running"}`, or `{"state": "cancel"}` after a
cancel request. A running render job with no progress for its card's
`heartbeat_timeout_secs` is failed `render_stalled:no progress for N s on
<card>` and its lease released (`render_stalled job= entry= secs=` in the
journal); a later progress or finish for it answers 410. A run whose finish
won the race against the sweep is its finish's to settle: the sweep ends only
a run the lane still records. After a control
restart the lane rebuilds its running jobs from the running render rows and
the arbiter's `render:` leases (a progress post with the matching lease id
re-attaches its job; one no lease explains adopts the `render:` lease its
first post names), renews each adopted lease under the new process at once
(the lease names the process that died; until the job's next beat the
arbiter read its owner as gone), and a job that does not report within the
heartbeat timeout of the start fails `render_stalled`. A rebuild that could
not read the rows is repeated at every sweep until it has succeeded once; it
is safe to repeat (a tracked run is left alone, a lease the lane holds is
never released). The rebuild and the sweeper belong to the serving boot:
`mg3-control --dry-run` composes the lane and neither rebuilds nor sweeps, so
it writes no lease. Waiting slots are not rebuilt: the executor's next poll
registers them.

A poll that ends (its deadline, its caller) while the lane is claiming a card
for it is answered by that offer whatever the claim's outcome (204 when the
claim was refused or the job went elsewhere); the slot never goes back in
line for a poll nobody holds.

Finish: `{"lease_id", "status" (done|error|cancelled), "code" (with error
only, required then, ^[a-z_]{1,64}$), "message" (<= 500 chars), "outputs"
(<= 100 strings of <= 256), "steps", "rate", "unit", "load_ms" (>= 0)}`.
`done` completes the job with the result `{"outputs", "steps", "rate",
"unit"}` and executed runtime `render:<model>`; `error` with code
`backend_failed` (the card or the render backend died) fails it `run_failed` (the
accept-then-fail entry breaker, INV-queue-25, counts the card); any other code
fails it `render_error:<code>: <message>`; `cancelled` cancels it. One
`job_telemetry` row is written (kind render, model = `render:<model>`, card =
the entry, `switch_ms` = `load_ms`, steps, rate, rate unit). Then the card is
handed over: when the job the queue would dispatch to that card now
(`Queue.NextFor`) is a render job of the same executor the lease parks for the
card's `managed_idle_flip_secs` (the next job renews it; a park nobody takes
is released at its deadline, by a sweep at that moment; a park whose lease an
offer is renewing for its job is that job's and the sweep leaves it); anything
else or nothing releases it at once. A finish whose telemetry row cannot be
written still answers the finish and frees the card (`render_telemetry_unwritten`
in the journal names the lost sample).

When a successful finish leaves a successor, `Queue.NextFor` ranks the handoff
against the model that actually ran on this card. With ready warm P1 render
work, the oldest competing P1 model gets a turn after 15 minutes from enqueue
(or W(1) if configured higher). P1 LLM precedence is unchanged. A park reports
the completed model until a new assignment takes the card; failed and cancelled
jobs release. `render_dispatched` records `model` and `reused_lease`.

Cancel (`POST /v1/jobs/{id}/cancel`): a queued render job is cancelled in
place (its claims at the arbiter withdrawn); a running one is asked of its
executor (delivery succeeds: the answer reads `running`), whose next
progress answers `cancel`; the job ends when the executor finishes it
`cancelled`, or at the stall bound.

While the lane runs or parks a render job on a card, that card's loaded
runtime as the queue reads it is `render:<model>` (the profile truth's
`EntryProfile`), so render and LLM batches alternate by the band windows like
any two runtimes, and the LLM channel reads the card busy while a render job
runs there. The metrics read's `render` block is the lane's (slots waiting,
jobs running, `render_stalled` failures in 24 h). The retired lease dialect
below stays for unregistered work until Packet F.

The retired lease dialect (HTTP 200) — `POST /api/gpu/lease` with a body that
carries a `resource` block (or a flat `resource_key`) and no `card`: the
retired arbiter's dialect, served as-new for its deployed client
(`legacy_lease.go`; LAN-trusted (R1) like the surface it replaces). The
gateway owns the projection onto the old response shapes; the meaning is the
arbiter contract's (docs/contracts/arbiter.md "The retired dialect"). Since
2026-11-11: the refusal `state` is the retired arbiter's own vocabulary
through the one mapping both dialects share (`arbiter.WireState`), never an
internal bucket; a `host_ram_busy` refusal's `held_by` / `held_priority` name
the live exclusion-class lease that holds the host, on whichever card it sits;
and a `release` may carry `"next": {"lease_id", "priority", "job": {"id"}}`
(the job id a JSON string or number), answered with `next_recorded` and, when
false, `next_error`. A release never fails because of its `next`. Since
2026-11-14 (INV-arbiter-13) an `acquire` in either dialect may carry
`"host_ram_bytes": <decimal bytes>`, the borrower's declared peak host-RAM need
(anon peak plus margin): the gateway passes it to the arbiter unchanged, which
admits the lease by its host-RAM ledger; absent or 0 is undeclared (the blanket
exclusion of INV-arbiter-12); a negative value is `bad_request` (the spec
dialect's decode refuses it, and refuses it beside a `unit`). Since 2026-11-25
a `status` read of a card a render-lane lease holds (running or parked, Render
surface) names that lease's executor as its `client` (`RenderLane.LeaseExecutor`):
the executor's clock-band watcher proves its own lease by it, and a lane claim's
row records no role. Pinned by `core/control/gateway/legacy_lease_test.go` and
`TestLegacyStatusNamesTheLaneLeasesExecutor`.

GPU status read (HTTP 200) — `GET /api/gpu/status`, the read-only lease/
readiness status and the switch's idle-boundary source (an internal design note
§2(c); the route is open):

```json
{"ok": true,
 "leases": [{"lease_id": "<lease identity>", "card": "<card id>",
             "role": "<recorded role>", "priority": 1,
             "active_job_id": "async-v1-<64hex>", "owner_proven": true,
             "phase": "active|parked", "idle_secs": 0}],
 "external_claims": [{"card": "<card id>", "holder": "<lease identity>",
                      "state": "holding|waiting", "priority": 2,
                      "since": 1762900000.5}],
 "host_refused_claims": [{"card": "<card id>", "unit": "<runtime unit>",
                          "priority": 2, "why": "host_ram_fit",
                          "since": 1762900000.5, "stood_secs": 42.0}],
 "profiles": {"reported": true, "ready": true,
   "entries": [{"entry": "<chain entry id>", "profile": "<loaded profile>"}],
   "models": [{"model_key": "<registered model key>", "resident": true}]}}
```

`profiles.entries[].profile` is the identity the execution plane POSITIVELY
verified loaded on that entry (`core/execution/plane/profile.go`): a local
card's runtime key, a profiled remote slot's registered profile NAME (the name
whose pinned model the endpoint serves), never an artifact. A name is an
identity, not a device size: `remote-device-b` now reads `"profile": "model-d"` (the
2026-11-24 model-d-residency anchor; the model-retired `card-b-q4` slot profile that
shared its key with the local card-2's runtime on purpose was retired with the
key collision, docs/contracts/device-b.md §3 "Identity ≠ artifact across hosts")
while it serves the model-d 4B artifact (checked 2026-11-17, CORE-R2-d: the slot
then served its `card-b-q4` anchor profile pinning `model-medium-distill…Q4_K_M`;
the name-vs-artifact split is unchanged). A config fact, not a reporting
defect: what the device serves is the profile's pin in that block. The
RESULT side names the same profile since 2026-11-25: a
model-d-loaded device-b run's `result.model`/`result.service` read `model-d` (until then
they carried the declared-anchor label — the 2026-11-24 persona-n incident's
witness: `model=card-b-q4` labeled while the served body was the model-d GGUF).

`phase`/`idle_secs` (2026-11-02): "parked" means the holder's job has ENDED
and it holds the card for its warm idle hold — `active_job_id` then names the
LAST job and `idle_secs` the park's age; a proven owner over a terminal job is
a park, never a stuck lease. `external_claims` (2026-11-12, SE-11) names what
outside the queue holds or awaits a card, from the arbiter's own rows
(`arbiter.ExternalClaims` — a row naming no unit): `holding` is an open lease
(also under `leases`), `waiting` a standing claim that holds no lease yet;
`since` (Unix seconds) is the arbiter's anchor — a holder's first take, a
waiter's arrival. `host_refused_claims` (2026-11-17, CORE-R2-b) is every
MANAGED claim standing refused on the host lock (`arbiter.HostRefusedClaims`:
a live, unwithdrawn waiting claim naming a unit whose last decision was
`host_lock`, the decision its `managed_claim` line is written from): `why` is
the refusing fact's kind as that line names it (`host_ram_fit`,
`external_lease_live`, `excluded_card=…`), `since` the claim's arrival and
`stood_secs` its age. Such a claim holds no lease and is no external claim; a
polite background consumer of host RAM reads it to yield. The shape is closed
(arrays render empty, never null). A reader that cannot read exactly this shape must fail closed — the switch's gate refuses
`not_idle:mg3:leases-unverified` and never fabricates "no leases". The
system sentinel's `gpu_occupants` source (2026-11-12, CO-25) is the second
reader: a declared external's process on a card is explained only by a lease
listed here, and an answer without `leases` fails that pass by name.

Remote-slot wake (`POST /v1/runtime/{slot}/wake`, HTTP 200) — the wake demand
for remote slot `<name>` (registry key `remote-<name>`; the deployed wake URL
`/v1/runtime/device-a/wake` resolves `remote-device-a`). The body is exactly `{}`; the
route is OPEN like every other route (operator ruling 2026-10-28 — the old
subject set is gone). Delivery to the execution
plane's wake seam (the named slot actor's authenticated `Wake`, INV-execution-10
— the gateway itself contacts no backend port, INV-gateway-1; the seam is
wired, `a prior kernel revision`); the presented credential is
the runtime-state wake token (`MG3_WAKE_TOKEN` env, else the state-dir
wake-token file — never compiled in; an absent source fails closed at the
actor's seam, `a prior kernel revision`) and the gateway invents no
readiness (readiness truth is `profile.state`).

The receipt speaks the THE ORIGINAL vocabulary (mg3 
`gateway_wakeup` + the Device-A slot actor's `request_wakeup`; decoded
2026-10-29 wiring-audit — the pre-change `{"state":"pending",...}` shape could
never satisfy the caller's exit condition): the states are the closed
`{pending, ready, blocked}`, `profile` is named ONLY on ready, `code` names a
refusal or a wait reason, `slot` echoes the resolved slot. The deployed caller
(the agent plane/opencode/device-a.js) exits on exactly
`200 {"state":"ready","profile":<launcher profile>}` and loops on every
`{"state":"pending",...}` receipt:

| outcome | status | receipt |
|---|---|---|
| ready: the reported profile surface is ready and the entry serves a launcher profile | 200 | `{"state":"ready","profile":"<launcher>","slot":"remote-<name>"}` |
| wait: the endpoint is dark — the stream listener's entry hold lists the entry unreachable (the plane's last `profile.state`; the profile surface keeps the preserved loaded identity meanwhile, so it alone never reads ready) | 200 | `{"state":"pending","code":"unreachable","slot":...}` |
| wait: no report / plane not ready / nothing registered loaded | 200 | `{"state":"pending","code":"profile_not_loaded","slot":...}` |
| seam unwired (composition) | 503 | `{"state":"pending","code":"wake_seam_unwired","slot":...}` |
| seam refused | 503 | `{"state":"pending","code":"wake_refused","slot":...}` |
| unregistered slot name | 404 | `{"state":"blocked","code":"unknown_slot"}` |
| body other than `{}` (incl. a trailing second value) | 400 | `{"state":"blocked","code":"wake_body_invalid"}` |

The ready `profile` is the LAUNCHER PROFILE name the caller checks verbatim —
resolved from the reported loaded identity through the config registry and
never invented: the vocabulary is the registered launcher profile NAME SET
(config/launchers.json's keys, `Registry.LauncherProfileNames` — INV-config-5:
values are data, never compiled into Go), the direct form (the reported
identity already is a launcher profile name) passes through, and the
profile-free form (the entry's registered runtime key) resolves by SHARED
ARTIFACT PATH (the registry's alias idiom — the same artifact registered
under both the runtime key and the launcher profile name). No match reads
`pending`/`profile_not_loaded` — never a guessed name.

### Device-A lifecycle route family (`/v1/runtime/device-a/*`)

Three exact routes on the 9090 door (; the slot
is FIXED to device-a — a generic `{slot}` variant is not requested and would widen
the surface beyond the ask). All three are OPEN like every other route
(operator ruling 2026-10-28 — no auth), carry the same `{}` body contract as
the wake route, and answer the same receipt shape. The 9102 supervision
surface (`host supervision`) is untouched: this family is the 9090 door's
own.

- `POST /v1/runtime/device-a/stop` — the device-side graceful stop demand for
  `remote-device-a`, behind the queue's drain/idle guard (INV-execution-19's
  transaction-precondition family): an entry that is not idle — its occupancy
  is not empty (the listener's busy marks INCLUDE a queued outstanding offer —
  `markEntryBusy` lands pre-send at `offer()`, so an offer in flight between the
  HTTP idle observation and the stop's consumption fences the guard: review
  2026-12-11 blocker 1), or a running queue row names it, or its endpoint is dark —
  answers the NAMED refusal and never reaches the seam. An idle entry's demand
  crosses the one control<->execution channel as the disclosed `runtime.stop`
  event (`SendRuntimeStop` seam — the same outbox discipline as `SendWake`). The
  execution plane's named entry's actor performs the transition on its serial
  fence (INV-execution-22) and reports the CORRELATED result as `lifecycle.result`
  (`wire.LifecycleResult`); the route reads it (bounded, `deviceLifecycleResultBound`)
  so the caller reads `stopped` (the device drain proof) or `blocked`/
  `switch_not_idle` (the actor's fence refused at consumption — an offer landed
  between the guard and the actor), never only a submission receipt. A silent
  plane reads `stopping` (the submission receipt — never a fake stopped); an
  unwired seam reads `pending`/`stop_seam_unwired`. The drain proof is the
  execution plane's transition result, never the gateway's.
- `POST /v1/runtime/device-a/start` — the wake seam's own relaunch: the registered
  FROZEN startup, NO model or profile selection (the row's own words). The
  demand is the disclosed `runtime.start` event (`SendRuntimeStart` seam); a
  body naming a model is refused 400 before any seam call.
- `POST /v1/runtime/device-a/status` — the reported profile surface: a PURE read
  of the readiness provider's reported profile for `remote-device-a` through the
  wake receipt's READY mechanism (`launcherProfileFor`). No seam call: the
  route never invents a transition.

| outcome | status | receipt |
|---|---|---|
| stop: idle entry, correlated drain proof (`lifecycle.result` ok) | 200 | `{"state":"stopped","slot":"remote-device-a"}` |
| stop: idle entry, plane silent inside the bound (submission receipt) | 200 | `{"state":"stopping","slot":"remote-device-a"}` |
| stop: entry not idle (drain/idle guard — occupancy/offer/row/dark) | 200 | `{"state":"blocked","code":"switch_not_idle","slot":"remote-device-a"}` |
| stop: delivered but the actor's fence refused at consumption (correlated refusal) | 200 | `{"state":"blocked","code":"switch_not_idle"/"lifecycle_busy"/"transition_failed","slot":"remote-device-a"}` |
| stop/start: seam unwired or refused (fail closed — never a fake stopped/started) | 503 | `{"state":"pending","code":"stop_seam_unwired"/"start_seam_unwired","slot":...}` |
| start: demand delivered | 200 | `{"state":"starting","slot":"remote-device-a"}` |
| start: body naming a model (a start never selects a model) | 400 | `{"state":"blocked","code":"wake_body_invalid"}` |
| status: reported ready and the entry serves a launcher profile | 200 | `{"state":"ready","profile":"<launcher>","slot":"remote-device-a"}` |
| status: not reported / nothing loaded | 200 | `{"state":"blocked","code":"profile_not_loaded","slot":"remote-device-a"}` |
| any of the three: body other than `{}` | 400 | `{"state":"blocked","code":"wake_body_invalid"}` |

The execution side's evidence is the typed lifecycle line (`runtime_stop
outcome=queued|refused reason=… detail=…`, the `wake_recover …` idiom) plus the
correlated `lifecycle.result` frame (`wire.LifecycleResult`, INV-execution-22):
every demand answers one greppable line — a refused demand (unknown slot, no
device control channel, no actor, failed transition) is named, never silently
dropped — and the device transition's proof or refusal rides the stream back so
the stop route reads `stopped` or `blocked`/`switch_not_idle` instead of only the
submission receipt.

### Config-driven resident restart route (`/v1/runtime/restart`)

ONE route on the 9090 door (the restart design note): the operator's own
sanctioned door for a config-driven resident restart. OPEN like every other
route (operator ruling 2026-10-28 — no auth).

- `POST /v1/runtime/restart` — body `{entry, unit, epoch}`: the entry (card or
  remote slot id) and the unit naming the card's CONFIGURED resident (the
  registry's identity, INV-config-5), the epoch an idempotency marker. The
  route validates the grammar (a malformed body, a unit no model names, an
  ungoverned entry — all named refusals, never a seam call), resolves the
  unit's model from the registry (`modelForUnit`), mints the arbiter's restart
  window at the demand arrival (the ONE mint site — the verb is not gated by
  the arbiter, the ruling; INV-arbiter-15), and forwards the demand to the
  execution plane's `Manager.Restart` verb as the disclosed `runtime.restart`
  event (`SendRuntimeRestart` seam — the lifecycle family's outbox
  discipline, no spec mirror). The correlated `restart.result` frame
  (`wire.RestartResult`, the same {entry, unit, epoch} plus ok/reason/detail)
  is read bounded (`restartResultBound`, 210 s — the verb's drain bound plus
  margin) so the caller reads `restored` (the unit is back) or `blocked` with
  the verb's named refusal (`restart_resident_mismatch` /
  `restart_unit_active` / `restart_unit_failed` / `switch_not_idle`), never
  only a submission receipt. A silent plane reads `restarting` (the
  submission receipt — never a fake restored); an unwired seam reads
  `restart_seam_unwired`; a refusing seam reads `restart_refused` (fail
  closed — the route never answers a fake restored). The arbiter's window is
  cleared by the correlated result (`NoteRestartResult`), the TTL backstop, or
  a positive peer-model report (INV-arbiter-15); the interactive hold STANDS
  across the restart (the row's defect: the released hold let a queued
  different-model job flip the card seven times in 25 minutes).

| outcome | status | receipt |
|---|---|---|
| valid demand, correlated result ok | 200 | `{"state":"restored","entry":"<uuid>","unit":"<unit>","epoch":<n>}` |
| valid demand, plane silent inside the bound (submission receipt) | 200 | `{"state":"restarting","entry":"<uuid>","unit":"<unit>","epoch":<n>}` |
| valid demand, correlated refusal | 200 | `{"state":"blocked","code":"restart_resident_mismatch"/"restart_unit_active"/"restart_unit_failed"/"switch_not_idle",...}` |
| malformed body | 400 | `{"state":"blocked","code":"invalid_runtime_restart"}` |
| unit no model names | 404 | `{"state":"blocked","code":"unknown_unit"}` |
| ungoverned entry | 404 | `{"state":"blocked","code":"unknown_card"}` |
| seam unwired or refused (fail closed — never a fake restored) | 503 | `{"state":"pending","code":"restart_seam_unwired"/"restart_refused"}` |

The route-registry parity (the declared route set) is pinned by the
`routePolicies` table + `Handler()` walk (`authz.go`, INV-gateway-1). Owner:
`core/control/gateway/restart.go` (the route), `core/control/arbiter/restart.go`
(the window), `core/execution/lifecycle/restart.go` (the verb).

RECEIVE-SIDE REQUIREMENT (a live-window finding): the demand crosses the
control<->execution stream as `runtime.restart`, so the EXECUTION side's
inbound decoder (`core/wire/streamclient.go` `decodeInbound`) MUST consume
`EventRuntimeRestart` — the restart was the first stream-routed lifecycle
demand (the device-a stop/start family rides the device-control channel, not
the stream), and the first cut left it out of the consumed set, so the frame
hit the default branch, was counted unrouted, and `Manager.Restart` never ran
while the arbiter's window stood (the route answered `restarting`, never
`restored`). A control->execution lifecycle demand that the router's
`handleEvent` routes MUST appear in `decodeInbound`'s consumed set; the receive
path is pinned by `core/wire/streamclient_restart_test.go` (drives the real
`readLoop`, mutation-proven: dropping the kind fails it).


- `leases` is the arbiter's OPEN lease set (the read-only enumeration in
  `core/control/arbiter/status.go`): every persisted lease row that is not
  a released one. A released row persists only as the flip-hold anchor
  (INV-arbiter-5) and is not a held lease; an expired-but-unreleased row IS
  listed — expiry is not proof the job stopped (INV-arbiter-9 bounds the
  grant; the row is authority until release or reap).
- `owner_proven` is the INV-arbiter-1 live-owner proof per row (the recorded
  PID + start-ticks verified live this read). `false` is UNPROVEN, never
  "dead": an unproven row is flagged and still listed (an unreaped row with an
  unverified owner is exactly where idleness cannot be proven), and liveness
  is never invented.
- `priority` is the row's recorded admitted priority, unchanged (INV-queue-4);
  `role` is the row's recorded role/unit hint verbatim.
- A failed lease-store read answers 503 `status_unreported` on the stable
  error envelope below — the surface never answers a fabricated empty list.
- `profiles` is the reported profile truth (the `profile.state` event above,
  the same source as `?deep=1`'s `execution_ready`): `reported: false` means
  no positively-verified report exists at all (boot, departed peer, source not
  wired) and `ready`/`entries` are then NOT measurements; `entries` is the
  reported profile set per chain entry (positively-reported entries only —
  omission, never an empty value); `models` names the model keys the personas
  need (every `Persona.Model` binding of every registered persona) and whether
  each is RESIDENT (positively reported loaded on at least
  one chain entry). `models[].resident` is the warm-read the flip gate
  consumes (an internal design note §2(b)): the gate refuses
  `models_not_warm:<model_key>` per offending key when `reported` is true
  (a `resident: false` row, or a warm-required key absent from `models`) and
  the plane-level `models_not_warm:execution-plane` when `reported` is false
  — per-model naming shipped 2026-10-26 through this pinned read (D-flip-3's
  deferral closed; the shape is pinned and unchanged).

Prepared-reply surface (`POST /v1/prepared/{prepare,replace,release,abandon,
wait}`) — the prepared-reply wire the old stack's worker surface owned, served
on the one gateway for the new clients (Rhea's prepared replies and the review
transport's round-trip, over `mg3_shared.wire.client`). The queue owns the
prepared state machine (docs/contracts/queue.md INV-queue-2: prepared →
queued → running → done | error | cancelled, plus the marked abandon); this
surface validates the wire and projects the queue's decisions onto closed
typed rows (`core/wire/prepared.go` is the one Go owner of the shapes,
`core/control/gateway/prepared.go` the one projector).

Request bodies are CLOSED (exactly the keys shown, `additionalProperties:
false` discipline — the AcquireRequest precedent; an unknown key, a non-object
body or a trailing second value is 400 `invalid_prepared_request`; a body over
the 10 MiB bound is 413 `request_body_too_large`, as on chat). `job_id`
is the caller's stable event-scoped identity in the JobId grammar
(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`; anything else is 400
`invalid_prepared_job_id`); `payload` is the preserved worker payload (a JSON
object, stored verbatim — anything else is 400 `invalid_prepared_payload`).
The payload's admitted facts mirror the chat contract (operator ruling
2026-10-28): the `persona` key overrides `model` as the SELECTOR and must
resolve to a registered persona (unknown or absent -> the 400 selector gate
with the valid names in the message); `session_id` / `job_class` /
`named_model` ride through; the declared priority is `priority`, else the
legacy `queue_priority` (the shared two-key lookup), honored as-is, absent ->
the persona default. Ids (no auth, no scope checks): any caller may address
any prepared id; `prepare` is the one verb allowed to MINT — an id bound to no
durable row is reserved by the caller, and an existing row is adopted or
renewed (INV-queue-1), never re-minted.

```json
{"payload": {"persona": "root", "messages": [...]}, "job_id": "rhea-reply-<uuid>"}
```

Every prepared STATE answer is its closed row at HTTP 200 — the row vocabulary
is what callers branch on (a state refusal like `job is not prepared` is a
row, never a transport failure). Required row keys: `status`, `job_id`.
`status` is one of `prepared | queued | running | done | error | cancelled |
abandoned | not_found`; the optional keys below are emitted only by the
outcomes that carry them (the old durable rows, byte-faithful):

| outcome | row keys |
|---|---|
| prepare reserved | `status=prepared job_id priority` |
| prepare renewed (a repeat of a live reservation) | `+ renewed` |
| prepare of a released job | `status=<current> job_id priority already_released` |
| prepare of a terminal job | `status=<current> job_id already_released terminal` |
| replace landed | `status=prepared job_id replaced` |
| replace refused (released) | `status=<current> job_id replaced already_released` |
| release landed | `status=queued job_id priority queue_position queue_depth` |
| release repeat | `+ already_released current_status` |
| release of a terminal job | `status=<current> job_id already_released terminal` |
| abandon landed | `status=abandoned job_id reason already_abandoned` |
| abandon repeat (idempotent) | `status=abandoned job_id reason already_abandoned` |
| abandon refused (released) | `status=<current> job_id abandoned already_released` |
| not prepared (the named rejection) | `status=error job_id message` (`job is not prepared (status=<current>|unknown)`) |
| wait terminal | `status job_id priority queue_position queue_depth queued_ts started_ts finished_ts result\|error cancelled queue` |
| wait timeout (the named outcome) | `status=error job_id message error timeout_secs queue` (`message` = `timeout waiting for job <id>`) |
| durable store failure | `status=error job_id code=durable_persistence_failed message` (fixed copy; never raw error text) |

`queue` is the closed queue-metadata node `{position, depth, avg_job_secs}`
(the queue's own projections; the old ETA learner's `poll_after_secs` hints
are absent by omission, never invented). `reason` records the abandon reason
(truncated at 180 chars, the old bound) under the durable mark
`prepared_abandoned:<reason>` — a dropped reservation is a marked terminal
error, never a silent delete.

`wait` is the bounded wait on one job id until it reaches a terminal state
(`done | error | cancelled`) — the blocking/polling wait the old client's
`wait` provided. `timeout_secs` is optional (default and maximum 300s, the
old `max_wait_secs`; a larger request is clamped, a negative or non-finite
value is 400 `invalid_prepared_timeout`) so the route never hangs unbounded,
and the timeout answer is the named outcome above carrying the last queue
projection verbatim. An id that is owned but has no row answers the
present-but-absent `not_found` read (the job-status vocabulary: an adopt-first
client may admit).

Repeat semantics (INV-gateway-3 across the surface): a retry never mints a
second job, a release happens exactly once (a second release is a no-op
receipt), a replacement never re-runs a released job, and an abandon never
touches one. Admission refusals of `prepare` (unknown persona, a declared
priority outside 0-5, a declared 0 outside `root_lane_personas`, a full queue)
answer the stable admission envelope
below, mirroring the chat path.

Stable public error (the precise rejection rides `upstream_code`, never the
stable `code`), in the decided dual-emit envelope: the reference shape
(`{"error": {...}}` — the mg3 error contract) is
served under `error`, with the same members also carried flat for mg3's own
Python wire stack (`mg3_shared.wire.client` `_error_from` demonstrably reads
the top-level keys on these routes). One body serves both parsers; the flat
half is the deletable one once that parser unwraps `error`:

```json
{"code": "admission_failed", "upstream_code": "scoped_job_identity_conflict",
 "message": "public-stable; precise code on upstream_code",
 "error": {"code": "admission_failed", "upstream_code": "scoped_job_identity_conflict",
           "message": "public-stable; precise code on upstream_code"}}
```

Repeat admission of a live state returns the durable receipt: a `prepared`
receipt reports `prepared` with no markers (a reservation is not released);
`queued`/`running`/`done` return the current state with the `already_released`
marker; terminal states add the `terminal` marker. Since the uid alone is the
identity (2026-10-28), a retry under one uid adopts whatever its payload
carries — there is no payload-drift conflict on this surface. Coded
rejections ride `upstream_code` (INV-gateway-7):

| upstream_code | meaning | client action |
|---|---|---|
| `scoped_job_state_exists` | a non-idempotent enqueue answered a non-`queued` state | adoptable: read the durable receipt |
| `scoped_job_identity_conflict` | presented successor id ≠ the deterministic derivation (the resume route only) | caller bug; non-retryable |
| `durable_persistence_failed` | nothing was persisted | retryable; the retry adopts first |
| `session_required` | an `llm.coding` persona was admitted with no session identity (INV-queue-28) | caller bug; non-retryable — sessionless jobs name the `general` persona |

D15 stream event shape additions (summary; the typed vocabulary lives in
`core/wire/dispatch.go`, the one wire writer):

- `job.dispatched` (Dispatched) carries `entry`: the card-chain entry the
  offer targets — an opaque id (a `card-<uuid>` or `remote-<name>`,
  INV-queue-15) — plus `persona` (the D19 vocabulary). A plain un-targeted
  offer omits `entry`. `starved: true` (omitted when false) marks an offer
  whose job is due — it has waited its band's wait window W(band) on its slot
  (CO-63d, 2026-11-13; since 2026-11-25, the queue's
  `isDue`, INV-queue-6; the JSON name is kept): the slot's park holds
  yield to it (docs/contracts/execution.md INV-execution-20). An execution
  from before it ignores the field. `named_model` (omitted when empty) is the
  job's named model (INV-queue-14), carried so the entry holds the run to
  exactly that identity (INV-execution-8's served-identity clause,
  2026-11-25); an execution from before it ignores it. The offer's wait for its `job.offer_ack` is BOUNDED
  (offerAckTimeout — defect 2, 2026-10-28: one silent ack used to wedge a
  dispatch lane permanently): past the bound the offer answers busy,
  its pending frame is dropped, and the still-queued job re-offers fresh
  under the queue's INV-queue-8 discipline. The bound can lapse under a
  live, slow actor (a model swap at admission may outlast it). The dropped
  frame's entry is kept, by job, for its answer: a late accept is adopted on
  that entry (the row's `executed_entry`, the entry's busy mark), so the
  card reads busy for the run. Until 2026-12-02 the adoption knew no entry
  and the card read free for the whole run: every queued job was offered to
  it and answered busy. An entry's mark is cleared only by the job that
  holds it, so the busy answer to a job offered there in between leaves the
  adopted job's mark.
  A job has at most ONE outstanding `job.dispatched` (N-4, 2026-11-13; the
  execution plane runs every dispatched frame it reads): a frame whose stream
  died before its answer stays outstanding and the reconnect retransmits it;
  until it is answered no frame for the job goes to any entry (that offer
  answers busy, sending nothing), except that a re-offer to its own entry
  re-attaches to it without re-sending. Its answer resolves it exactly once:
  to the offer waiting on it or, with none waiting, at the listener — an
  accept marks the entry busy, records the ownership and writes the row
  `running` (a late accept's path); `busy`/`refused` frees the job for a fresh
  offer after its refusal cooldown. Owner: core/control/gateway.
- `job.offer_ack` (OfferAck) carries `offer_seq`, the envelope `seq` of the
  `job.dispatched` frame it answers (N-4b, 2026-11-13); the execution hello
  announces `frame_acks: true`. From such a peer an answer resolves only the
  outstanding frame it names: one naming another frame of the job (a frame
  the offer bound dropped) is `offer_ack_stale` — it never resolves the fresh
  offer; a stale accept is adopted as a late accept (the actor runs the job)
  while the fresh frame waits for its own answer. An answer without
  `offer_seq` from such a peer is refused (`offer_ack_refused
  branch=unframed`, counted in `UnroutedFrames`). A peer whose hello does not
  announce it (an execution from before N-4b) is answered by job as before,
  logged once per connection (`stream_frame_acks peer=legacy`), so either end
  deploys alone; the stale-frame guard holds only once both run N-4b.
- A frame is named by the control's epoch and its seq (N-4c, 2026-11-13):
  the seq restarts with mg3-control. The listener's hello carries `epoch`,
  mg3-control's process identity (`pid:<pid>:start:<kernel start ticks>`,
  measured at boot; unmeasurable fails the boot); the execution hello
  announces `epoch_acks: true` and every answer echoes `offer_epoch`, the
  epoch of the connection its frame came on. From such a peer an answer
  naming another epoch (sent for a previous control's frame and replayed
  after the restart) is `offer_ack_stale` by the rule above, whatever its
  seq. A `frame_acks`-only peer (an execution from before N-4c) is matched
  by seq, logged once per connection (`stream_epoch_acks peer=legacy`).
- `job.result` (Result) carries `status` (`done|cancelled`; absent = done)
  and the optional `timings` telemetry record (INV-execution-13; missing is
  valid and recorded as unknown, malformed is rejected at the wire boundary)
  beside the retained payload.
- `job.quiescent` (Quiescent, execution → control) carries `job_id` (FINISH_PLAN
  CO-65): the listener writes the durable release proof (`released`) for
  exactly that job's generation and frees its entry, finding the generation by
  its durable binding when a previous control process dispatched it. The empty
  frame `{}` is the drained plane's release-all. A capability-only frame (an
  execution from before CO-65) names no job that is over: it releases nothing
  and is counted in `UnroutedFrames`. Deploy order is free: a control from
  before CO-65 ignores `job_id` and keeps its capability-wide release until it
  is replaced. Boot recovery's `execution_lost_result` reads only this
  per-job proof, so a job still running on another entry is re-adopted.
- `job.cancel_ack` (CancelAck `{job_id, state: "cancelling"}`) exists: the
  typed cancellation acknowledgement (INV-execution-3's cancelling ack).
- `profile.state` (ProfileState, execution → control) is the state-truth
  event: `ready` (the plane's own readiness — zero children is ready;
  backends load on demand) and `profiles`, a map of chain-entry id
  (`card-GPU-…` / `remote-<name>`) → the registered profile positively
  verified loaded there right now (an unloaded entry is reported by omission,
  never an empty value; identities are opaque data — compared, never
  interpreted), and `unreachable`, the remote entries that gave no answer to
  the plane's last probe (CO-9). The listener routes it to the
  reported-profile truth and a departed peer clears that truth (PeerDown).
- An offer and a terminal event take the stable entry mutex before listener
  bookkeeping locks. This serializes claim revalidation and offer marking
  with terminal processing. Frame writes and acknowledgement waits release
  the entry mutex first.
- Entry holds (CO-9, 2026-11-13; `entryhold.go`, the listener's
  `queue.EntryHold`): an offer whose answer is already known is not sent. A
  busy `job.offer_ack` with `cause: "lease_held"` holds its entry for that
  job's priority and weaker (a strictly stronger job is still offered) until
  the arbiter reports a hold on that card ended (`Arbiter.SetHoldEnded`,
  bound to `HoldEnded` in the composition: a lease released or reaped, a
  waiting claim withdrawn or lapsed) or the ack's `retry_after_secs` lapses;
  an end that lands between the offer and its answer voids the hold, and an
  ack with no hint holds nothing. An entry `profile.state` lists
  `unreachable` is held for every job until a report drops it or the peer
  departs. A `lease_held` reply with the arbiter reason code
  `higher_priority_waiter` instead holds only the offered job on that entry
  until the same wake or retry deadline. The tie-break can admit other jobs
  in the same band. A lifted hold wakes the pumps. Evidence: `entry_hold`,
  `job_entry_hold`,
  `entry_hold_lifted`, `entry_hold_void`; `offer_nacked` names the `cause`
  and, since 2026-12-10, the arbiter's own words (`reason=%q` — the
  refusal message rides the busy ack's `reason` so the hold reads as WHY,
  not only as a cause code, docs/FINDINGS-card-a-flip-wedge-20261210.md).
- The listener emits `stream.ack` for every frame it accepts (the rule-3
  frame ack; every outbound frame also piggybacks the processed high-water),
  and the client's retransmit log is ack-exact (pruned on ack).
- `stream.ping` (`core/wire/stream.go` rule 7; FINISH_PLAN AU-6, ruling R2
  2026-11-09) is a transport kind like `stream.ack`: payload `{}`, one seq of
  its direction, the sender's piggybacked ack. The receiver advances its ack
  coordinate and applies the ack, nothing else: no dedup entry, never routed,
  never retained or retransmitted, never answered by a `stream.ack`.
- Stream liveness (rule 7, `core/wire/streamliveness.go`): each hello
  carries `liveness: true`; on a connection whose peer announced it, each end
  sends `stream.ping` every `wire.PingInterval` (20 s) and bounds every read
  by `wire.IdleBound` (90 s, 4.5 missed pings), re-armed before each read so
  any inbound frame resets it. A peer whose hello does not announce it (a
  binary from before AU-6's second step) is neither pinged nor bounded, so
  either end deploys or rolls back alone. Expiry is a dead stream (rule 5:
  nothing released or minted); recovery is reconnect + retransmit. The
  listener bounds every frame write by `IdleBound` and ends the stream on a
  failed write. A fixed read deadline was rejected (R2): it would cut a
  healthy long-silent thinking turn. The offer's `offerAckTimeout` stays 90 s:
  a silent peer now ends the offer through the dead stream within
  `IdleBound`, so it bounds only a live, slow actor.

Healthz (`core/cmd/mg3-control`; INV-installer-6 surface):

- `GET /healthz` passes from **config files alone** — config loaded, stream
  listening, store open. No backend, peer or GPU state is consulted.
- `?deep=1` additionally requires the execution plane's reported readiness
  (`profile.state` `ready` over the D15 stream); a silent or unready execution
  plane fails the deep check, never the basic one.
- On a last-good boot (INV-config-16) both bodies add `config_source:
  "last-good"` and `config_error` (the live config's load failure); the
  status codes do not change.

## Provenance

Derived from the original's (`the pre-rewrite source/`) an internal design note §1 (architecture, receipt
statuses, stable-wire rule, consumer registry), §4 (admission contract, subjects,
persona→family mapping, receipt scopes, retry semantics), and
an internal design note (single ingress, OpenAI-compatible surface).


Batch-release admission clarification (F4/F6): interactive grace requires native
or fork session provenance, not chat-persona membership alone. Sessionless
requests are batch. Hintless lease acquires omit the optional `batch` key;
explicit hints retain their existing shape and validation.
