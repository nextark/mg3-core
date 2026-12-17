# Contract: Config Registry (`core/config`)

The card registry owns `external_boundary_grace_secs` (default 120 seconds)
and the optional `resident_start_vram_mb` cold-launch requirement. The
latter is measured in MiB and applies only to the card's resident.

## Purpose

The config registry owns ALL physical and routing identity as data, so models,
cards, personas, priorities, and consumer mix change by reconfiguration, not
recoding. Four versioned, schema-validated registry files exist: models.json
(physical artifact facts, host-RAM exclusion class, and the INV-config-9
unit specs), cards.json (GPU identities, VRAM floors, resident lanes,
per-card arbiter bounds, the queue's per-band wait windows and the queue /
execution policy-knob blocks — INV-config-2/11/13/15), personas.json (persona
→ model/capability/card chain/sampling and the `priority.default` ladder),
and cards.json carries the remote-slot registry alongside the GPU cards.
Launchers.json (the Device-A launcher/sampler argv registry, INV-system-5 — text:
`host supervision/invariants.go` INVSystem5) is
config data too but its invariant, neutral-sampler load rules and one named
reader of its ARGS live with host supervision (ParseLaunchers) — this
registry does not own them. research_policy.json (the research plane's source
policy: provider orders per kind of query (the keyless search APIs first, the web engines after,
2026-11-17), the domain classes results are
scored by, the operator's source families; AU-10, 2026-11-12) is config data
owned by the producer plane/research (`service.load_policy`, which refuses an
unset, unreadable, malformed or incomplete file by name); the site names it in
`installer/site.env` `MG3_SPACE1_RESEARCH_POLICY`, and this registry does not
read it. The registered profile NAME SET (the opaque
identity keys — the wake route's launcher-profile vocabulary) is read here
(Registry.LauncherProfileNames, core/config/launchers.go; added 2026-10-30
with the INV-config-5 accessor): entry names are identity data, not fields
with readers (INV-config-6), so the two readers share no knob. There is
exactly one concept here: the PERSONA (the registry's persona runtime entry);
the older concept name is retired (operator decision, 2026-10-25). Code
references personas and capabilities only, never model names or card numbers.

## Invariants

- INV-config-1: models.json holds physical artifact facts only (path,
  quantization, context, KV type, MTP, vision capability, size), plus the
  `host_ram_exclusion` class flag (false by default) and the local model's
  `unit` spec (INV-config-9); an entry without a unit is served elsewhere (a
  remote slot) and never started by mg3-execution; it carries no routing.
  Engine-specific builds of the same upstream weights remain separate model
  entries when their artifact format, KV precision, context or service differs;
  each has its own path, served id and managed unit, while the card arbiter
  selects at most one profile for a physical GPU at a time.
  A host-RAM-excluded entry with a unit may declare `holds_cards`, the other
  card ids it holds while it runs (INV-arbiter-12, 2026-11-14): load refuses
  it on any other entry, empty, with an unknown or repeated card, with a card
  that serves the entry, or on an entry no card serves.
  Every entry with a unit declares `host_ram_bytes`, its peak host-RAM anon need
  in bytes (INV-arbiter-13, 2026-11-14), positive, with its provenance in
  `_comment`; load refuses a unit entry without it by name, and a non-zero
  figure on an entry with no unit. A llama-server runtime's figure is at least
  its env file's `--cache-ram` cap (`hostram_cache_test.go`). (The an excluded runtime
  profiles' preflight-floor pin left with the runtime's retirement of
  2026-12-07; the retirement's negative-binding contract is
  `tests/contracts/config_profile_s_test.go`.)
  A model may declare `max_concurrent_jobs`, the number of independent
  generations its resident runtime admits CONCURRENTLY on one card (INV-
  execution-1 as amended, 2026-12-05): a general, config-driven capacity any
  model can declare, never a per-model constant in code. Absent or 0 reads the
  SERIAL FLOOR (capacity 1, the actor's existing behavior); a negative value
  fails the load by name (`validateModels`). The slot actor reads it through
  `Model.MaxConcurrentJobs()` at admission (the `slot.Options.Capacity` seam);
  the queue gates dispatch on it (`entryHasRoom`). A model may declare
  `kv_budget_tokens`, the TOTAL concurrent-context budget in tokens (operator
  2026-12-05: the lane's KV is a shared physical budget): the sum of every
  live session's committed context the queue's budget gate admits on one card.
  It is a DECLARED physical fact, never derived from context × capacity
  (those coincide when every occupant charges the full context); absent or 0
  reads NO budget (the capacity gate is the whole gate); a negative value
  fails the load by name (`validateModels`). The queue charges each occupant
  its persona's `max_context` ceiling and refuses a job whose committed total
  would exceed the budget (`entryHasRoom`'s budget clause, `queue.EntryJobs`).
  A model may declare `default_route_context`, the context ceiling a route to
  the runtime gets when the persona declares no `max_context` of its own
  (operator 2026-12-06, the 512K coder-only ceiling): a runtime whose top
  context is reserved for one canonical coder declares it, so every OTHER
  route — the vision/External personas and any future persona that omits
  `max_context` — is capped at it instead of inheriting the model's full
  context. The canonical coder keeps its ceiling by declaring `max_context`;
  it is never capped by this. Absent or 0 reads NO runtime-level cap (the
  model's own context is the ceiling, the old behavior); a negative value
  fails the load by name (`validateModels`). The queue applies it as the
  effective persona ceiling for context fit (`registryContexts`) and KV
  budget reservation (`personaContext`) alike, so a short vision job cannot
  blow the shared KV budget by inheriting the full context.
  A persona may declare `max_concurrent_jobs_by_model`, an optional object
  keyed by registered model ID with positive integer limits. Each value
  applies across all entries serving that model. Omitting a model leaves its
  persona limit unset. The model's own capacity applies in either case.
  A model may declare `reasoning_efforts`, the closed set of reasoning-effort
  words its backend's chat template actually accepts (operator 2026-12-09):
  the gateway folds a caller's effort tier onto the nearest level the set
  defines and never forwards a word the template raises on. The set is a
  PHYSICAL FACT of the pack, verified from the pack's own chat template —
  never assumed from the model family's name. The model family's packs
  (model-q, model-1, q6, card-b-q4) accept `["low","medium","xhigh"]` with xhigh
  the template default; `high` is not a level there (the llama.cpp lanes fold
  it up to xhigh, the Model-B template raises on it). The Model-Q4 family declares
  `["low","high","xhigh"]`. A model declaring nothing falls back to the
  gateway's default map (low|medium|high, xhigh/max→high), which is correct
  ONLY for a model whose template truly accepts high — every new model entry
  MUST declare its real set (the OpenCode coder-persona picker entries mirror
  it; an inert or wrong variant is a defect). Unknown words, duplicates fail
  the load by name (`validateReasoningEfforts`).
  Owner: core/config.
- INV-config-2: cards.json holds GPU identities (UUID/BDF, operator-pinned),
  per-card VRAM floor, the resident lane per card, the per-card arbiter bounds
  (flip-hold, heartbeat-timeout, refusal-freshness, lease TTL min/max, and —
  2026-11-26, docs/BATCH_RELEASE_PLAN.md R3 — `batch_gap_secs`, the batch
  more-gap window: a `more: true` release keeps the model loaded for at most
  this many seconds against a strictly weaker waiter; absent or non-positive
  falls back to the compiled default 540 s, `core/config` `Card.BatchGapSecs`
  / `core/control/arbiter` `cardBatchGap`; the deployed value 540 on both
  cards is the journal's p90 507 s between consecutive same-model grants of a
  backlog persona, rounded), `root_lane_hold_secs` (2026-12-14, the P0 root
  lane, docs/GRACE.md §3.1 / INV-arbiter-14: the operator's post-turn
  keep-warm window — absent or non-positive falls back to the compiled default
  180 s, `core/config` `Card.RootLaneHoldSecs` / `core/control/arbiter`
  `cardRootLaneHold`), and
  the queue's per-band wait windows `queue.band_wait_secs` (2026-11-25,
  docs/QUEUE_PLAN.md R2: an object with exactly the keys "1".."5", each an
  integer 60..86400 seconds, PLUS the OPTIONAL key "0" — the P0 root lane's
  window, absent = 0 = never due, declared = 0..86400 like the rest; P0 is
  special-cased never due regardless, INV-queue-3 as amended; absent = 300/900/1800/3600/7200; a missing or
  extra key, a non-integer or an out-of-range value fails the load naming
  the field, e.g. `queue.band_wait_secs.3`; there is no disabled value; the
  retired `starvation_limit_secs` fails the load "retired: use
  queue.band_wait_secs") — the only wait bound in the whole registry, one
  table with one named reader, `Registry.BandWaitSecs(band)` (INV-queue-6;
  `BandWaits()` is the whole `[6]int` table for display lines); the `queue` object
  also carries the root-lane allowlist `root_lane_personas` (2026-12-14, the
  P0 root lane: the personas whose requests may DECLARE priority 0; a string
  array, absent = nobody — the lane is closed; `Registry.IsRootLanePersona`,
  INV-config-6) and the job wall-clock bound (INV-config-13); the optional `host`
  block carries the host-RAM ledger's one reserve, `ram_reserve_bytes`
  (INV-arbiter-13, 2026-11-14; closed key set, positive; absent = no reserve,
  so the ledger admits nothing it must fit); the optional `render` block
  names the render executors (docs/QUEUE_PLAN.md R8, C.1; INV-queue-26):
  `render.executors.<name>` with a name `^[a-z][a-z0-9-]{0,31}$`, `cards`
  (1..N distinct keys of the card registry, each declaring
  `heartbeat_timeout_secs`, the render lane's beat and stall bound) and
  `capacity` (1..10000 non-terminal render rows); closed key sets, a refusal
  names its field (`render.executors.external.cards[1]`); absent = no executor,
  every registration refused; its one reader is `Registry.RenderExecutor`;
  adding a card is an
  edit, validate, and install — no code. Owner: core/config.
- INV-config-3: personas.json maps persona → model binding (INV-config-10),
  capability requirements, the persona card chain (INV-config-12), and
  sampling profile; consumers name personas, code names capabilities. Owner:
  core/config.
- INV-config-4: An unknown model, card, or persona fails validation at install
  and at reload with the exact gap named (missing entry, or a reference to an
  entry that does not exist). Owner: core/config.
- INV-config-5: Scheduler code references a persona or a capability only; it
  never names a model or a card number. A build that violates this fails CI.
  Owner: core/config.
- INV-config-6: Every config field has exactly one named reader in code; a knob
  with no reader fails CI. Owner: core/config.
- INV-config-7: DELETED by operator ruling 2026-10-28 (an internal design note
  "admission-simplification packet"): there is NO authentication. The Subject
  type, the `subjects` registry and the uid mandates are gone; a leftover
  `subjects` block in any registry file is rejected BY NAME at load. Owner:
  core/config.
- INV-config-8: cards.json's `slots` object is the remote-slot registry:
  entries keyed `remote-<name>` carrying the endpoint and an enabled flag —
  identity and endpoint data only, no routing (the chain order is
  personas.json). The endpoint is declared in EXACTLY ONE form per slot:
  (a) the host/port form — `host` + `port`, with the endpoint reconstructed as
  http://host:port/v1/chat/completions (an `endpoint` field, when present, must
  equal that reconstruction: a consistency echo, never a second declaration), or
  (b) the full-URL form — `endpoint` = an absolute http(s) URL (https included,
  validated with net/url, never a regex), with `host`/`port` NOT declared (their
  readers read not-set, zero/empty — never derived from the URL). Declaring both
  forms (an `endpoint` that is not the host/port reconstruction alongside
  `host`/`port`) fails validation with the exact gap named; declaring neither
  fails with the existing host-required error. A persona
  card_chain entry may reference a remote-slot key; an unknown chain
  target is an undefined card OR remote slot. Remote tiers are active only
  while their entry's enabled flag is set. Optional entry fields (all
  defaulted, absent = default): `model` (the slot's runtime binding key — the
  persona-binding id the slot's actor admits on; absent = the actor serves no
  binding and answers every offer busy, never invented), `advertised` (the
  exact model id the readiness probe must see in the endpoint's /v1/models —
  the probe identity, split from the binding key because a remote endpoint
  advertises its own served id; absent = IDENTITY default, the probe identity
  equals `model`, and only when both are absent does any live backend pass),
  `wake` (an HTTP URL the execution actor may POST to
  request a backend load on the remote side; absent = no external wake, the
  actor's on-demand recovery is internal), `idle_grace_seconds`
  (default 0 = the loaded-backend idle-grace window never applies to this
  slot; renamed 2026-10-28 from `cold_start_grace_secs` — the deployed 300/600
  values ARE mg3's idle_grace_seconds — and the old spelling is rejected
  by name through the closed entry key set, the roles.json precedent),
  `switch_backoff_secs` (default 60, the latched-switch-failure
  backoff), `drain` ("none" | "probe", default "none": probe requires a
  post-drain endpoint probe), and `profiles` (OPTIONAL: the registered
  remote-model profile set the entry may serve — see INV-config-14). The
  readiness probe has exactly one identity source per slot: a slot declaring
  `profiles` is probed on the LOADED PROFILE's `model` value (each profile's
  served artifact path — what the remote server's /v1/models advertises), and
  `advertised` must not be declared alongside `profiles` (two sources for one
  probe identity fail naming the gap); `advertised` keeps its identity-default
  role for profile-free slots. ANCHOR RULE (added 2026-10-29, P5 review): a
  slot declaring `profiles` must also declare `model`, and that binding key
  must name one of its registered profile names — it IS the entry's anchor
  profile (INV-execution-12 rule 4's idle-return target); an absent or
  unregistered anchor is refused by name at load (INV-config-4). Owner:
  core/config.
- INV-config-9: Every local model names its runner in its own `unit` spec
  (`config.ParseManagedUnits`, the one named reader): a plain
  mg3-*.service name (the appctl helper's grammar), a loopback host, a
  port in range 1..65535 and unique across all models.json entries (two
  entries sharing a port fail validation with the exact collision named),
  `advertised` (the id its /v1/models serves — the readiness identity), and
  the optional `api_key_file` and `session_field`. The unit object's key set
  is CLOSED, with reserved `_`-prefixed keys skipped as registry metadata
  (metadata.go), so an unknown or typo'd field fails the load naming it (the
  shared/spec ManagedUnitSpec `additionalProperties: false` rule enforced at
  the one named reader). A model never runs as a child of mg3-execution
  (operator ruling 2026-11-03): the child `launch` spec is retired and a model
  entry that names it fails the load by name (model.json x-version 3,
  2026-11-12 CO-14). A unit's flags live only in its `config/llm/<stem>.env`,
  so the record cannot drift from what runs. The residents included: a card
  names only `resident_model_key` and `swappable_model_keys`, and its
  resident unit is DERIVED at load from the resident model's `unit`
  (`Card.ResidentUnit()`); the card field `resident_unit` is retired and a
  card that names it fails the load by name (`cards.resident_unit`;
  card.json x-version 6). `api_key_file` (amendment 2026-10-27) is the
  retired stack's `--api-key-file <cred>` parity: the unit requires the key
  and mg3's own probe/completion clients authenticate with the header the
  retired consumers send (`Authorization: Bearer <key>`,
  the original `core/utils/backend_auth.py`) from the same file (one key per line, `#`
  comments, first usable line — config.ReadAPIKey). The file shape is
  validated at load when present (metadata only: a non-regular or
  world-accessible file fails the load naming it; an absent or unreadable
  file defers its named failure to the client read); at request time a wrong
  key is the named class `backend_auth_failed:<model>`, surfaced (never
  swallowed into "not ready" or "no result"). The Model-Q4-35B-A3B trial's
  `vision: true` advertises `llm.vision`; its SGLang unit must enable
  multimodal processing for image requests to reach the checkpoint's retained
  vision encoder. Its `size_bytes` is the sum of the target shard files including
  headers, and its `host_ram_bytes` includes the engine's host PLE table and HiCache
  pool within the cgroup limit. The RTX card-1 Model-Q4 unit name is
  `mg3-llm-card-1-model-q4.service` (Model-B, INT8 KV); its model key is
  `card-1-model-q4-35b`, a loaded profile shown by Queue-viewer. The unit was renamed 2026-12-09
   (operator: drop the `-512K` suffix — the 512K context is a property of the model key, not
   the unit name) and the model key itself was renamed 2026-12-14 (operator: "let us FINALLY
   rename the 512K away from the card-1-model-q4 unit") — `card-1-model-q4-35b`, the last `-512K`
   registry surface gone. Per the 2026-11-24 key-rename precedent the wire identity is
   UNCHANGED: `unit.advertised` stays the engine `--alias` `card-1-model-q4-35b-512K` (the
   readiness probe's identity, core/config/unit.go — not a display name) and the engine config
   `config/llm/card-1-model-q4-35b-512K.json` keeps its name, so the rename is the registry key +
   persona only and an execution reload picks it up with no unit edit and no root step; the
   queue viewer displays the registry KEY via the execution plane's profile report. A
  second RTX card-1 Model-Q4 unit, `mg3-llm-card-1-model-q4-35b-loop.service`
  / model key `card-1-model-q4-35b-loop`, is the looped (recurrent) reviewer/planning lane added
  2026-12-09 (operator: "Single 768 since it is mainly reviewer"): the same NVFP4 pack served
  by the PR #1845 loop build, 768K context, `max_concurrent_jobs: 1`, port 19108. It swaps with
  the 512K unit on the card (never concurrent). (The SGLang trial `mg3-llm-card-1-model-q4-35b-bf16.service`
  / model key `card-1-model-q4-35b-bf16` was REMOVED 2026-12-05 — operator: remove the
  two models; the Model-B runtime stays.) The Model-B Model-Q4 high-effort coding
  profile uses temperature 1.0, top-p 0.95 and top-k 20 with exact MTP draft
  acceptance. It keeps its conversation cache in RAM during residency (the D2
  trial config: eight parked slots sharing a 4 GiB budget with a 16 GiB SSD
  conversation cache, `ple-io direct`, and — operator 2026-12-05 —
  `max_concurrent_jobs: 3` with a `kv_budget_tokens: 768000` total-context
  budget for the 512K+256K / 3×256K lane split, the budget gate refusing any
  job whose committed total would exceed it — INV-execution-1 as amended).
  A model may also carry `ready_wait_secs` (CORE_REQUESTS 2026-12-12 row 69):
  its declared demand-start readiness ceiling in seconds — the heavier model's
  cold-load budget (the card-2 model-s peer's measured 224.3 s cold load exceeds
  the 180 s `backendReadyWait` constant, so it declares 300). One named reader
  (`Model.ReadyWaitSecs()`, INV-config-6); absent or 0 reads the plane's
  `backendReadyWait` fallback. Validated >= 0 when present (a negative value
  fails the load naming `models.<id>.ready_wait_secs`). Owner: core/config.
- INV-config-10: A persona carries the model it runs on (`model`, a model_key)
  — required, resolved to a registered model at install, never defaulted; a
  persona whose model is undefined fails validation naming the gap
  (INV-config-4). The capability list stays the requirement statement, the
  binding is the deployment decision. The binding may differ from a card's
  resident_model_key (that is the flip request the arbiter decides); no
  cross-file equality is required. The persona runtime entry may also carry
  validated optional properties — `runtime_pinned` (the exact card + port
  binding), `port`, `owned_response_wait`, `thinking_budget_tokens`,
  `raw_lane`, `memory_index`, `timeout_secs`, and (operator 2026-12-05)
  `max_context`, the persona's HARD context ceiling in tokens (two personas on
  one model carry different ceilings — a 512K lane and a 256K lane over the
  same engine — so the cap is a persona fact, never a model one; the queue's
  fit gate reads it INSTEAD of the model's own context when set, refusing any
  session needing more), and (2026-12-11, Model-Q4 KV spec Packet B)
  `persona_cache` — the opt-in cache identity mode, `job` (the default; ABSENT
  reads `job`, never "") or `persona_prefix` (the managed boundary derives the
  session identity from the stable prefix key — the admitted caller, the
  canonical persona, the effective artifact/profile and the adapter — instead
  of the job id; explicit caller sessions are never touched). A declared value
  outside the two words fails by name; the reader is `Persona.CacheMode()`
  (docs/contracts/execution.md's managed-session section) — each a config field with
  exactly one named reader (INV-config-6); zero/absent means not set, never a
  silent policy default. A `runtime_pinned` persona ignores caller-supplied
  purpose/job-class labels at ingress (labels are routing + display only).
  (Operator 2026-12-07) a persona may also carry the reasoning-shaping
  defaults `default_reasoning` (on/off/auto), `default_reasoning_effort`
  (low/medium/high/xhigh/max) and `default_max_tokens` (a non-negative token
  count): the gateway's reasoning policy applies them ONLY when the caller left
  that field unset, so a caller's own `reasoning`/`reasoning_effort`/`max_tokens`
  always overrides ("override needs to be possible via call"), and a persona
  that declares none leaves a silent payload byte-identical (INV-config-6). A
  set value outside the accepted vocabulary or a negative count fails validation
  by name. Owner: core/config (schema + validation), core/control/gateway (the
  shaping policy that applies them).
- INV-config-11: DELETED by operator ruling 2026-10-28: the `queue.continuation`
  policy block is gone (INV-queue-13 died with it). AMENDED 2026-10-28 (P4b
  policy knobs): the `queue` block carries `band_wait_secs` (INV-queue-6;
  `starvation_limit_secs` until 2026-11-25), `job_wall_clock_seconds`
  (INV-config-13),
  `observation_hold_secs` (INV-execution-16's pending-observation hold;
  default 1, range 0..300 — 0 re-observes at the next tick),
  `source_breaker_consecutive` (INV-queue-18; default 5, range 1..100) and
  `source_breaker_hold_seconds` (INV-queue-18; default 86400, range
  -604800..604800 — zero or less = explicit-release-only),
  `entry_breaker_consecutive` (INV-queue-25; default 3, range 1..100) and
  `entry_breaker_hold_seconds` (INV-queue-25; default 300, range 1..86400 —
  strictly positive: a demotion always ends) and, since 2026-11-25,
  `idle_with_work_alarm_secs` (INV-queue-27, docs/QUEUE_PLAN.md R9; default
  120, range 30..3600 — above every bounded hold that can keep a job off a
  free entry) and, since 2026-11-26, `interactive_personas`
  (docs/BATCH_RELEASE_PLAN.md item 1, O33: the array of persona names whose
  requests count as INTERACTIVE — his chat UI; absent = nothing listed, so
  only a native or fork session makes a request interactive, the R2 fail-safe
  direction; an empty-string element or a name with surrounding space fails
  the load naming the field. The list loads beside any persona set: that
  every deployed name is a registered persona is held by
  `tests/contracts/config_persona_test.go`, since a name that matches no
  persona makes no error and leaves that persona batch). And, since
  2026-12-12, `launch_retry_limit` (INV-queue-30, CORE_REQUESTS row 70: the
  bounded per-job launch re-queue count — a launch-budget expiry of an admitted
  job re-queues up to this many times before the bounded retry's expiry
  terminalizes; default 3, range 1..100, matching `entry_breaker_consecutive` so
  a third consecutive expiry also demotes the entry). Each
  field is validated
  at load (fail closed: a non-integer, non-finite or out-of-range value fails
  the load naming the field) with exactly one named reader (INV-config-6:
  Registry.ObservationHoldSeconds / SourceBreakerConsecutive /
  SourceBreakerHoldSeconds / EntryBreakerConsecutive /
  EntryBreakerHoldSeconds / IdleWithWorkAlarmSecs / LaunchRetryLimit /
  InteractivePersonas — the gateway's admission computes the job's
  classification and the queue's schema-v10 `interactive` column stores it).
  Owner: core/config.
- INV-config-12: A persona's `card_chain` is an ordered, non-empty list of
  eligible execution targets (registered local cards or remote slots; e.g. a
  cloud paygo endpoint last). One entry = single-card persona. Order is
  preference and is never reordered at runtime. Every entry resolves to a
  registered card or slot; unknown or duplicate entries fail validation at
  install naming the gap. The chain supersedes the former preferred-cards
  route concept (pinned card / preferred-with-fallback) — exactly one field
  describes eligibility. An entry may be written `<target>@<model>` (the
  per-device pin, 2026-10-31 ruling): on that entry the persona runs that
  model whatever its own `model` binding. The pin must name a registered model,
  and a pin on a local card must be in the card's serve set (resident or
  swappable peer); either gap fails validation naming it. WIRED 2026-11-11
  (`Registry.ModelForPersonaOn`, INV-execution-8 pin clause): a bare entry of
  a `current` persona still runs whatever the device holds. Owner:
  core/config.
- INV-config-14: a remote profile (INV-config-8 `profiles`) carries a pinned
  whole-file sha256 for every artifact it DECLARES — the model artifact
  (`model` path + `sha256`) and each declared `binary`/`mmproj` pair
  (`path` + `sha256`; the pairs are optional — a text profile omits `mmproj`,
  a profile served by the device's stock binary omits `binary`). AMENDED
  2026-10-30 (remote-device-a bring-up; the carve-out is now declared, not
  silent): digests are mandatory for device packs (device-b — the device-b sibling
  documents the device-pack contract in docs/contracts/device-b.md and verifies
  those pins at install/transfer); ABSENT = unpinned-but-legal for legacy
  remote registries such as remote-device-a, whose artifacts are device-side files
  with no reachable bytes to hash at registration (the original's own remote
  registry, mg3 backend/runtime_serving/config/llm/device-a-text.json,
  registered `{model, context_tokens}` without digests — a validator demanding
  pins there would reject the original's own config). A present digest is still
  pinned and validated exactly as before; a declared `binary`/`mmproj` pair
  still requires its complete path+sha256 shape (a declared pair exists to
  pin — an unpinned pair is not a shape). Digests are 64 lowercase hex digits
  and artifact paths are non-empty device-side paths. An entry with an empty,
  malformed or duplicated declared digest — a digest declared twice in one
  entry, or one digest pinning two artifacts of the same entry — fails
  validation at install and at reload with the exact gap named (INV-config-4
  discipline). The registry holds pins only: artifact bytes live on the remote
  device and are verified at install/transfer by the installer's device pack
  (the whole-file digest against this pin), never by core/config. Profile
  names are opaque registered `named_model` identities — non-empty, stored
  verbatim, compared exactly (INV-queue-14's exact-name hold; never
  interpreted or special-cased, INV-config-5) — and a profile name resolves
  through Registry.NamedModel (the "registered model/profile" admission
  membership); an unknown name is refused by name at its caller. Owner:
  core/config.
- INV-config-13: The cards.json `queue` block carries the job wall-clock
  bound `job_wall_clock_seconds` (default 3600; 0 disables; range
  0..86400) — a DISTINCT concept from the band wait windows (which bound
  queue wait, INV-queue-6) and the prepared-lease window (INV-queue-2): this
  value bounds one job's run at the slot boundary (INV-execution-14). It is
  validated at load — a non-integer, non-finite, negative or out-of-range
  value fails the load naming the field (fail closed; a wrong bound never
  silently disables or inflates the deadline) — and has exactly one named
  reader (Registry.JobWallClockSeconds, INV-config-6). Changing the bound is
  a config edit, never a recompile. Owner: core/config.
- INV-config-15: the cards.json `execution` block (P4b policy knobs) carries
  the execution-plane policy values whose seams already exist —
  `demand_preemption_seconds` (INV-execution-18's named-demand preemption
  bound; default 75, range 0..3600 — 0 DISABLES preemption and is read
  through as 0, never folded into the default) and `cancel_abort_budget_seconds`
  (D2's cooperative-cancel confirmation budget; default 30, range 0..3600 —
  0 disables the abort acceptance) — validated at load (fail closed, the
  field named) with exactly one named reader (INV-config-6:
  Registry.DemandPreemptionSeconds / Registry.CancelAbortBudgetSeconds). The
  block follows the queue/slots adoption rule (whichever file carries it);
  the deployed cards.json carries no execution block (absent = the
  documented defaults). The consuming seam wiring has LANDED
  (core/execution/plane/knobs.go + lifecycle.DemandPreemptionFrom — the
  named readers' values are wired VERBATIM into the slot/lifecycle seams: a
  present 0 reaches the seam as the DISABLED value, never folded into a
  default at a consumer, the one meaning this invariant documents); adding
  the block to the deployed cards.json is a config edit for when a non-default
  value is wanted (core/cmd/mg3-control's wiring test reads
  `config.ReservedFileKey`, so the key is known). Changing either is
  a config edit, never a recompile. Mirrored structurally in
  shared/spec/card.json (`ExecutionBlock`) and shared/py/contract/config.py;
  the conformance samples lock the shape. Owner: core/config.
- INV-config-16: a live config that fails to load never takes a plane down
  when a last-good set exists (operator 2026-11-24, after a duplicate
  card_chain entry crash-looped mg3-control). mg3-control publishes the set
  it loaded AND composed as an immutable, content-hashed snapshot under
  `<state-dir>/config-lastgood/<hash>` with `current` swapped atomically (the
  copy is re-loaded before publishing, so an edit racing the copy can never
  become last-good); it is the one writer. Both planes boot via
  `config.LoadOrLastGood`: the live dir first, else the resolved `current`
  snapshot, and every file they read (models.json for execution's plane,
  launchers.json) comes from that same directory. On fallback each plane
  logs `CONFIG ERROR — running on last-good` with the live error, and
  mg3-control's `/healthz` (shallow and deep) carries `config_source:
  "last-good"` + `config_error` while staying healthy. Boot fails only when
  the live set fails and no loadable snapshot exists. `--dry-run` checks the
  live files only (the pre-flight gate). Owner: core/config.
- INV-config-17: the registry is read ONCE per plane at boot — there is no
  live-reload path. Both planes load via `config.LoadOrLastGood` in their
  `main` (mg3-control `main.go`, mg3-execution `main.go`) and build their
  boot-time structures from that one snapshot: mg3-control resolves personas
  to models at admission, and mg3-execution builds each card entry's SERVE SET
  (`config.Card.ServeSet()` = resident + swappable peers, wired once in
  `core/execution/plane/plane.go` Build) plus the persona→runtime selector. A
  registry change that ADDS or REMOVES a model, a persona, or a card's
  swappable peer therefore takes effect only after BOTH planes are restarted —
  restarting one alone leaves the other serving the stale set. The live failure
  (2026-12-08, the card-2 model-s peer): the model-s registry change was committed
  and `mg3-control` restarted (it began routing the new persona), but
  `mg3-execution` was left running on its boot-time registry, so its card-2 serve
  set still lacked `card-2-model-s-model-q4` and the slot actor refused every model-s
  offer at the model-selection gate (`core/execution/slot/admission.go`
  `selector.Select` → serve-set check) BEFORE the arbiter's priority rules ever
  ran — the demand sat in a `cooldown_held`/refusal loop with an empty refusal
  cause, looking like a priority/cool-off bug when it was a stale-serve-set
  bug. Restarting `mg3-execution` rebuilt the serve set and the pending demand
  was granted at once. Rule: after ANY registry edit that changes the model /
  persona / swappable-peer sets, restart BOTH `mg3-control` and `mg3-execution`
  (sanctioned: `mg3-mgctl restart <unit>`), or the change is half-live. A unit
  add/remove does NOT require this (units are adopted, not in the registry), but
  a `models.json`/`cards.json`/`personas.json` set change does. Owner: core/config.

External LLM personas use the card-1 Model-Q4 runtime as the primary entry and
card-2 Model-S Model-Q4 as the single fallback (operator 2026-12-12). This
includes text, vision, and the retained `excluded-runtime-external` persona. The
External caller validates the identities reported by both runtimes.

## Wire / state

models.json (physical inventory — facts about artifacts, no routing):

```json
{
  "<model_key>": {
    "path": "/opt/models/<file>.gguf",
    "quantization": "Q8_K",
    "context": 196608,
    "kv_type": "Q8",
    "mtp": true,
    "vision": false,
    "size_bytes": 4294967296,
    "host_ram_exclusion": false,
    "unit": {
      "name": "mg3-llm-<stem>.service",
      "host": "127.0.0.1",
      "port": 9094,
      "advertised": "<the id its /v1/models serves>"
    }
  }
}
```

cards.json (GPU identities, VRAM floors, resident lane, remote-slot registry):

```json
{
  "card-<uuid>": {
    "uuid": "<uuid>",
    "bdf": "72:00.0",
    "vram_floor_mb": 4096,
    "resident_lane": "card-b-q4",
    "resident_model_key": "<model_key>",
    "flip_hold_secs": 600,
    "heartbeat_timeout_secs": 180,
    "refusal_fresh_secs": 300,
    "min_ttl_secs": 60,
    "max_ttl_secs": 7200,
    "root_lane_hold_secs": 180
  },
  "queue": {
    "band_wait_secs": {"0": 0, "1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200},
    "root_lane_personas": ["root"],
    "job_wall_clock_seconds": 3600,
    "observation_hold_secs": 1,
    "source_breaker_consecutive": 5,
    "source_breaker_hold_seconds": 86400,
    "idle_with_work_alarm_secs": 120
  },
  "execution": {
    "demand_preemption_seconds": 75,
    "cancel_abort_budget_seconds": 30
  },
  "slots": {
    "remote-device-a": {
      "host": "192.0.2.10",
      "port": 8081,
      "endpoint": "http://192.0.2.10:8081/v1/chat/completions",
      "enabled": true,
      "idle_grace_seconds": 300
    },
    "remote-device-b": {
      "host": "192.0.2.11",
      "port": 9096,
      "endpoint": "http://192.0.2.11:9096/v1/chat/completions",
      "enabled": true,
      "model": "model-d",
      "idle_grace_seconds": 600,
      "profiles": {
        "model-d": {
          "model": "/var/lib/mg3/models/<dir>/model-Q4_K_M.gguf",
          "context_tokens": 32768,
          "gpu_kv": true,
          "sha256": "<64 lowercase hex digits, whole-file>"
        },
        "model-small": {
          "model": "/opt/device-a/models/model-small/model-small-Q4_K_M.gguf",
          "context_tokens": 65536,
          "gpu_kv": true,
          "sha256": "<64 lowercase hex digits, whole-file>",
          "binary": {
            "path": "/usr/local/libexec/mg3-device-b/bin/llama-server",
            "sha256": "<64 lowercase hex digits, whole-file>"
          },
          "mmproj": {
            "path": "/opt/device-a/models/model-small/model-small-Q8_0.gguf-mmproj",
            "sha256": "<64 lowercase hex digits, whole-file>"
          }
        }
      }
    }
  }
}
```

The deployed `queue` block sets `source_breaker_hold_seconds: 300`; the figures in the
example are the code defaults.

personas.json (persona → model/capability/card chain/sampling):

```json
{
  "chat": {
    "capabilities": ["llm.chat"],
    "model": "<model_key>",
    "card_chain": ["card-<uuid>", "remote-device-a"],
    "sampling": {"temperature": 0.7, "top_p": 0.95},
    "priority": {"default": 3},
    "runtime_pinned": false,
    "owned_response_wait": false,
    "timeout_secs": 900
  }
}
```

A persona's `priority.default` is the ladder's no-declaration fallback
(INV-queue-3 amended; the former `interactive_floor` key died with the P2-cap
concept and is not parsed).

Validation (install-time and reload): a persona referencing a missing
capability or an unregistered model, a card_chain entry pointing at an
undefined card or remote slot, or a resident_lane
pointing at an undefined model fails with the exact gap named. A remote
profile (INV-config-8/14) declaring an empty, malformed or duplicated
declared digest, declaring the same digest for two artifacts, a declared
`binary`/`mmproj` pair missing its path or digest,
declaring an unknown or duplicate profile name, or a `profiles` block that is
declared empty fails with the exact gap named; a missing MODEL digest is the
INV-config-14 amendment's unpinned-but-legal legacy shape (asserted by
TestSlotProfilesUnpinnedLegacyShape — the test asserts the unpinned reading,
never a pretended pin); a slot declaring both
`advertised` and `profiles` fails naming the one-source probe rule. An unknown
`named_model` reference (neither a registered model nor a registered profile)
is refused by name at admission. A workload family that may never
be hard-pinned to a single card (the persona-n/marcus family, per the old
route-contract rule) must resolve to a multi-entry card chain — validation
rejects a single-entry chain (a hard single-card pin) for those personas. No env-var names appear in the
registry; fields are config fields only.

## Delegated registries

The P5 hop/feed reliability knobs (hop_budgets, poll_tolerance, feed_budget)
are NOT carried here: their authoritative home is
`shared/py/wire/registry.json`, loaded fail-closed by
`mg3_shared.wire.policy` (typed `registry_config_invalid` on an unknown key,
wrong type or out-of-range value). This registry deliberately does not
duplicate them — two copies of one policy knob is one knob too many. Unifying
both languages on one registry file (Go reading the same file the Python wire
stack loads) is not scheduled; the delegation above is the contract
(`core/config/PLAN.md` D5).

## Provenance

Derived from: an internal design note §7 (the reconfig-not-recode registry
design) and §4.3/§4.4 (install-time validation); the original docs under `the pre-rewrite source/`:
an internal design note §4 (purpose/capability route registry),
an internal design note (priority as override vs default),
an internal design note (persona routing).
