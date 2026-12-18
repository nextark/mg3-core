# Contract: Execution (`mg3-execution`)

## Purpose

The execution plane takes the queue's ordered work, acquires the card lease
through the arbiter (local cards; a remote slot runs on its frozen endpoint
with no lease), selects or switches the model for the admitted job, runs it
(with cancellation and quiescence proofs), releases at the job boundary, and
heartbeats. Model backends are their own systemd units (INV-execution-5 amended
2026-11-03); execution selects, switches and proves readiness — it never spawns
one. Execution owns the running generation, never mints queue state, and never
touches a backend port outside its own leases. Per-slot actors are serial at
the floor; a model that declares `max_concurrent_jobs` admits that many
concurrent generations on one card (INV-execution-1 as amended). One slot holds
nothing across slots.

## Invariants

- INV-execution-1: Each card has one serial slot actor; a card admits no
  concurrent generations. Owner: core/execution/slot.
  Amendment (2026-12-05, the dual-session concurrency ruling): a card admits up
  to its resident model's declared `max_concurrent_jobs` (models.json) concurrent
  generations, sharing one card lease and one loaded model — the engine's own
  continuous batching, N independent KV sessions. Capacity is a GENERAL,
  config-driven model property (read through the config registry at admission,
  `slot.Options.Capacity`), never a per-model constant in code; a model that
  declares none reads the SERIAL FLOOR (capacity 1), which keeps the exact
  behavior above (one generation at a time, a second offer answered busy). A
  concurrent slot admits a second generation only while under capacity AND the
  offer runs the SAME runtime the slot is serving (a join never swaps the loaded
  model under a running generation — a different-runtime offer answers busy)
  AND — the context budget (operator 2026-12-05) — the entry's committed
  context stays within the model's declared `kv_budget_tokens` (models.json):
  the queue's budget gate (`entryHasRoom`'s third clause, `queue.EntryJobs`)
  charges EVERY live occupant its persona's hard `max_context` ceiling (the
  worst case a session can grow to) plus the incoming job's, and refuses the
  join when the total would exceed the budget — a 512K lane + a 256K lane
  commit 768K (admitted), a second 512K or a 4th 256K would not (queued).
  Absent budget (0) = no budget clause: the capacity gate is the whole gate.
  Amendment (2026-12-06, the operator's documented same-model free-slot
  bypass, the ABC rule "C can bypass B as long as A prio1 same model"): the
  mixed-band join refusal (`admission.go`'s `ev.priority != st.leasePriority`)
  does NOT hold a weaker band (C: any priority above the lease's) when the
  held lease's admitted priority is 1 (A: the P1 anchor) — the same-model and
  free-slot conditions are the gates above that check (the capacity gate, the
  sameRuntime gate), so the bypass is model-based (coders AND chat), never
  capability-based. Weaker bands still never ride a NON-P1 grant, and a P1
  offer on a P5 grant is still refused (each mixed-band request waits for its
  own grant, INV-queue-4). Live evidence: the P3 coder `63fd8cc7` refused
  294× `ack=busy` at this gate while a P1 512K coder chain held the card-1
  (2026-12-06); the bypass releases it. Owner: core/execution/slot.
  The shared lease is held until the LAST generation lands; its terminal lands
  fail-closed (retried at heartbeat ticks) and its boundary proves quiescence
  before the lease is released (INV-execution-4). The slot-actor state reports
  the concurrent set additively (`running_job_ids`); the frozen keys
  (`running_job_id`, `held_by_pid`) never change meaning. Owner:
  core/execution/slot. Engine-side proof: the Model-B dual-256K verdict
  (a model-benchmark verdict).
- INV-execution-2: The lease heartbeat is renewed throughout inference and
  expiry is checked only at the job boundary; the admission's serve-set swap
  (the unit load for an admitted job) is part of inference and renews in that
  job's name; a running generation is never
  killed or interrupted mid-flight — with exactly TWO named cooperative
  exceptions (D1, amended 2026-10-28): the client cancel of the exact job
  (INV-execution-3) and the job wall-clock expiry (INV-execution-14) each
  abort the in-flight generation REQUEST at the backend transport boundary.
  The model process is never signalled, killed or restarted by either, and the
  idle/warm grace anchors at the abort and is never reset after it. Owner:
  core/execution/slot.
- INV-execution-3: Cancellation is peer-EOF observation of the exact job; it is
  never a blanket cancel. It is the COOPERATIVE ABORT (D1, amended 2026-10-28
  — the old "cancel applies only at the completion boundary" rule is
  overruled): the in-flight generation REQUEST is aborted at the backend
  transport boundary (the backend stops the job's inference; the model process
  is never signalled, killed or restarted), the job is dequeued via the typed
  `cancelled` terminal, and the idle/warm grace anchors at the cancellation
  moment and is never reset after it. The abort's own transport outcome is the
  typed cancelled outcome — never a run failure — and a cancelled dispatch
  still held at preflight is dropped, never run later. Amendment (2026-12-10,
  the 17:15 incident — D23): the abort is the run's LAST real-execution moment,
  so the run's OWN transport answer after the cancel IS the cut's artifact, not
  a run failure: an empty body (no payload, no error), ANY ParseCompletion
  incomplete the abort cut before the backend answered (finished, unfinished,
  or a body that is not a completion), and the exact `context.Canceled` of the
  aborted request all land the typed cancelled terminal — never
  `result_invalid`. A real BACKEND failure that raced the cancel (a typed
  `RunError` the decode owner classified — a capacity refusal, an auth failure,
  a backend error body) is NOT the abort's outcome and keeps its own error
  terminal (INV-execution-5: the cancel observation never reclassifies a failed
  run); an untyped error fails closed to its own terminal. One gate
  (`slot.abortResult`), read by both the serial floor and the concurrent run
  set. Owner: core/execution/slot.
- INV-execution-4: Lease release requires a quiescence resolution before it.
  Lease-lifetime ownership is ACTOR-owned (; see
  docs/contracts/arbiter.md): a job-terminal event is never lease authority —
  only the holder releases at its own boundary, and the arbiter's ReleaseJob
  seam reaps provably-dead rows only.
  The primary resolution is the positive proof that every slot on the card
  positively reports idle. CANCEL-ABORT ACCEPTANCE (D2, added 2026-10-28): a
  cooperatively CANCELLED job's own socket abort — confirmed within the
  configured bounded budget (`execution.cancel_abort_budget_seconds`, the
  slot.Options.CancelAbortBudget seam) — is accepted as that job's quiescence
  resolution (`cancel_abort_accepted`, with phase evidence) when the positive
  proof cannot be obtained; the boundary continues and the warm state is
  preserved. It claims no observed abort, never authorises a stop, and never
  applies to an unknown or crashed attempt — those keep the conservative
  fail-closed proof requirement and recovery. Owner:
  core/execution/lifecycle.
  Amendment (2026-10-30, the ESC-wedge fix): the same budget also BOUNDS the
  wait for that confirmation. When the aborted run's completion never arrives
  (a wedged transport), the entry must not remain the dead run's admission
  forever: at the budget's expiry the heartbeat terminalizes the job
  conservatively — the typed cancelled receipt, abort acceptance NOT claimed
  (the conservative proof requirement is unchanged), then the ordinary
  boundary. Without this bound one client ESC left the actor "running" a dead
  job indefinitely and every later offer on that entry answered busy until
  process restart. Pinned by
  TestInv3CancelOfWedgedRunFreesTheEntryAtTheAbortBound (mutation-proven:
  without the expiry the pin fails).
- Resident cold launch requires positive proof of the configured
  `resident_start_vram_mb` when set, both for a queued job and for an
  unclaimed release-side restore. A restore also checks the ordinary card
  floor. A refusal leaves the unit stopped and the work retryable. Warm
  adoption does not require new launch headroom.

- INV-execution-5: (AMENDED by operator ruling 2026-11-03: a local model NEVER
  runs as a child of the execution process.) Every local model runs as its own
  mg3-* unit named by the model's own `unit` spec in models.json, the
  resident included (2026-11-12, CO-14: the card's resident unit is derived
  from its resident model's unit); the execution unit's small memory cap is a
  leak guard for the plane alone. There is ONE run mechanism: the child
  launch spec, the spawner and the `Spawner` seam are deleted (CO-14), and a
  models.json entry that still names `launch` fails the load by name. The
  unit is started, adopted (already active: never started twice) and stopped
  ONLY through the sanctioned service-control helper (`UnitControl`, the
  appctl path), never raw systemctl. The seam has no default (2026-11-17,
  CORE-R2-c): `lifecycle.NewManager` refuses a nil control with the typed
  `SeamRequiredError{Seam: "UnitControl"}` and mg3-execution passes
  `lifecycle.NewAppctlControl()` explicitly, so a test that forgets its fake
  fails to build its manager instead of driving the host's real units. Start/stop/flip are owned by the
  arbiter's decisions, and a decision reaches the start transaction as the
  arbiter's decision record (the D15 `runtime.grant` event —
  docs/contracts/arbiter.md "Runtime decision record"; a DISCLOSED wire
  addition). Every backend carries positive readiness before use (its own
  loopback endpoint probe, requiring the unit's `advertised` id; every
  completion it is asked names that same id as `model`, whatever selector the
  caller used — `withServedModel`, 2026-11-25, the resident-adopt branch
  included (2026-11-30: the adopt path built its backend with a nil managed
  unit and was exempted from the rewrite; a persona-named request then 404'd
  on the card-1's alias-only `card-1-model-q` resident — docs/
  2026-11-28 persona-n row, closed)) and a drain
  proof after stop: the unit stop confirmed by its own is-active answer, plus,
  for a host-RAM-excluded runtime, the card's free-VRAM floor
  (INV-execution-6). A managed unit's stop is the engine's own graceful exit
  (the unit's SIGTERM path, bounded by its `TimeoutStopSec`); an engine that
  persists conversation KV (the Model-B class's conversation-cache disk tier,
  the an excluded runtime adapter's session SAVE/RESTORE) owns that store across stops —
  the plane holds no KV state, never deletes the engine's cache, and a swap-in
  restores through the engine's own read-back (the `parked` telemetry class,
  INV-execution-13). An engine with NO persistent store (the EVAL-20261123
  nanbeige-exl3 trial, stock exllamav3; retired 2026-11-24) keeps KV only while it runs: a stop
  loses it, no `session_field` is declared, and its preservation is the warm
  park (the persona's `idle_hold_secs`) and the grace machinery alone — the
  `parked` class never applies to it. The admitted session identity reaches such an engine
  through its unit's `session_field` (docs/contracts/config-registry.md;
  lifecycle `withManagedSession`). The stamp's scope tuple is the effective
  artifact (`spec.ModelPath`), the unit's advertised profile, the admitted
  caller (`id.Subject` — the gateway's admission is the auth boundary upstream;
  the opaque body `subject` is never one) and the session. Since 2026-12-11
  (Model-Q4 KV spec Packet B, offline) a sessionless job whose persona declares
  `persona_cache: "persona_prefix"` derives its identity from the STABLE
  PREFIX KEY instead of the job id — the tuple's session term becomes the
  canonical persona name (the spec's "canonical persona" scope term; aliasing
  is already resolved at admission, no new resolution here) — so two
  sessionless jobs of the same persona + caller share one key while a
  different persona or caller never shares it. The key's namespace is distinct
  from caller sessions by the tuple's shape; a caller with an explicit session
  is NEVER touched, and old queued rows read the default `job` mode by
  construction (stamped at dispatch). Owner: core/execution/lifecycle
  (`withManagedSession`); the mode's reader is `config.Persona.CacheMode()`.
  TAKEOVER PRESERVATION (2026-11-24,
  model-b-integration): the guarantee holds on EVERY swap-out path — the
  internal swap, the instructed flip stop, the lease-end drain and the
  external idle-flip alike, one sanctioned graceful-stop seam — so the store
  is flushed before the card hands over; and while the unit is stopped no
  writer of its engine runs against the store, so the takeover gap itself is
  eviction-free (the Model-B class's per-pack disk tier: one pack's engine
  never writes another's). The plane mints no KV hold and keeps no grace
  clock over the store: the handover's timing is the arbiter's grace
  machinery (INV-arbiter-3/5), the eviction is the engine's own, and the
  return is the ordinary acquire whose first admitted generation reads the
  store back. A host-RAM-excluded start consumes the arbiter's runtime
  grant before the unit comes up (INV-execution-6). An entry with no `unit`
  is served elsewhere (a remote slot): its starts answer the typed
  `no_launch_spec` (the code string predates the unit record) and nothing is
  started. A model unit OUTLIVES this process (2026-11-12, after every deploy
  that day stopped both cards' residents): the plane's shutdown releases what
  the process holds (actors, stream, generation ownership, its backend
  records) and leaves every model unit as it is — the resident and an
  ordinary swappable peer alike — and the next plane adopts a running unit
  (its first start for that model finds the unit active and starts nothing)
  or drains it at the next decision for its card. The one exception is a
  host-RAM-excluded runtime (INV-execution-6): its host lock is a lease no
  restart keeps, so the shutdown drains it (reason `plane_shutdown`) while
  that lease still holds, and the next start drains it if a crash skipped
  the shutdown (`lifecycle.Manager.OutlivesPlane`, the one rule for both
  ends). Owner: core/execution/lifecycle. The shutdown is bounded by
  `plane.ShutdownBound` (the drain, its release-all write, this stop) and the
  installed unit's `TimeoutStopSec` covers it (`installer/render` pins it;
  2026-11-12 the host's 10 s default SIGKILLed the drain). Owner:
  core/execution/plane. REACH-GATED DRAIN ABORT (operator 2026-12-10, the
  11:39 incident): a remote entry whose endpoint is POSITIVELY unreachable
  cannot hold the plane's bounded drain — a remote run's only bound is the run
  context, cancelled in Stop AFTER the drain bound, so a black-holing endpoint
  never reaches a job boundary. While `Plane.Drain` waits (50 ms loop), every
  1 s the remote entries with running jobs are probed (2 s bounded ctx,
  parallel across entries); after 3 consecutive probe failures their running
  generations are aborted through the existing cooperative cancel seam
  (`actor.Cancel` → `stepCancel` → `runCancel` drops the stuck POST → the typed
  cancelled terminal → `router.finish` clears the record), one named
  `drain_abort entry=<entry> job=<id> reason=endpoint_unreachable probes=3`
  line per job, and the drain returns nil — bounded, never the timeout. A
  local card entry is never probed or aborted here: its generations reach
  their job boundary on their own. Owner: core/execution/plane.
  BOOT RESIDENCY (operator 2026-12-10): an autonomous
  resident load happens at boot only when the queue is PROVEN empty —
  `plane.Options.QueueRows` reads the queue's row count at the single ingress
  (`GET <gateway>/v1/queue/rows`, the display read's shape) and the gate
  (`core/execution/plane/bootresidency.go`, launched by `Plane.Start` aside
  the actors) warms the configured residents (`cardClient.WarmResident`, the
  proven start/adopt transaction — never a second start path) only on that
  proof. A nonempty boot queue is served first and the resident returns via
  the deferred warm (the profile tick re-reads the queue; when it empties the
  warm lands once — `boot_residency applied late`) or the ordinary
  restore-grace path. A persistent queue-read failure fails CLOSED (defer —
  the warm runs only on a PROVEN empty queue; an unprovable queue is never an
  empty queue, and never a license to start — the boot-residency path never
  starts a unit on an unproven state, the live bring-up smoke's fence
  contract — and a queued job's demand-start loads the resident regardless;
  the deferred re-check warms on the first proven-empty read). A read failure
  is never an empty queue. Owner:
  core/execution/plane.
- INV-execution-6: A model in the configured host-RAM exclusion class (the
  an excluded runtime-class profiles were its only members until their retirement of
  2026-12-07 emptied the class) is admitted by the
  arbiter's host-RAM rule (INV-arbiter-12), never by execution. Execution's
  obligation is readiness and drain only: positive readiness before use and a
  drain proof after stop; absent the config entry, the class does not exist
  and no exception is invented. A host-RAM-excluded resident's start CONSUMES
  a matching, unexpired, correctly-identified runtime grant BEFORE its unit
  comes up (INV-execution-5; one
  grant admits one start; a flip's stop+start is one grant family): no grant
  is the documented `host_ram_busy` refusal (host admission unproven, never
  attributed to another borrower), and a grant naming another entry/runtime,
  a stop decision, or an expired grant is refused BY NAME (`grant_mismatch` /
  `grant_expired`) — never a guess and never a fallback. A different unexpired
  launch grant can retire an earlier start refusal for the same runtime. A
  failed explicit start releases that offer's lease and reports busy for bounded
  re-offer without starting again in the readiness probe. An instructed stop
  re-resolves the backend under the host lock. The arbiter's record names
  the card's resident whatever the card has loaded, so with the resident
  gone the stop takes the runtime that is loaded, but only one that was
  loaded when the record arrived: decisions are numbered on arrival and a
  backend carries the number current at its start, and a runtime started
  later is left (`flip_stop_superseded`; the requester's next decision is a
  new record). Before 2026-12-01 the stop of a job's own grant family, which
  waits on the host lock behind that job's swap, took the runtime the swap
  had just started. The stop then competes with the job's reservation under
  the backend lock: a job reserves its backend from the moment it has it,
  before its readiness wait, to its boundary (`Backend.Reserve`), and a
  reserved backend defers the stop (`flip_stop_deferred`) as a completion in
  flight does. A stop record is acted on once: the same record delivered
  again (the grant stream replays retained frames after a reconnect) is
  recorded and not actuated again.
  The stop mirror is
  equally strict: the resident's host-RAM claim clears and its drain may read
  proven ONLY on the positive host-RAM release measurement — the child
  path's reap + empty process group + exact-card free-VRAM floor, or the
  unit path's own positive stopped confirmation (inactive, no live main PID,
  cgroup drained — the original's `stopped()` proof); an unproven or unknown
  release keeps the claim and the fence held. A runtime that holds other
  cards (models.json `holds_cards`, 2026-11-14) also proves, before its unit
  starts, every held card empty (each of its units inactive, its free-VRAM
  floor met; else `gate_not_positive`, the grant unspent), proves every held
  card's floor in its drain, and no restore starts a resident on a card the
  live host resident holds (`restore_card_held`). Ordinary
  (non-excluded) residents keep the lease-based start path. The host lock also
  serializes internal card-swap transactions (a swap's transient drain fence
  is never observable as host-RAM ownership) and the exclusion holder's
  renewals; a refusal for unproven host admission is reported as
  `host_ram_busy`, never attributed to another borrower. The queue publishes
  the exclusion class's waiting demand as a typed row (resident unit + job id
  + live owner proof) in the card's demand ledger; unknown or unproven demand
  is not authority. Owner:
  core/execution/lifecycle.
  A host-RAM-excluded managed runtime is drained BEFORE its lease is released, so
  the host lock it holds outlives the RAM it protects (2026-11-02,
  `slot.RuntimeDrainer`); a failed drain keeps the lease. No lease survives a
  restart of this process, so a plane shutdown drains the excluded runtime it
  holds and a plane start stops any excluded unit it finds; no other unit is
  stopped at either end (INV-execution-5). A
  `model: current` job never runs on an excluded runtime.
- INV-execution-7: No cross-card holds; a slot actor on one card never blocks on
  or waits for a lease on another card. Owner: core/execution/slot.
- INV-execution-8: Execution selects the model for the persona binding the
  admitted job requires — never by model name; the binding may be an
  operator-pinned model persona (exact card + port from config, INV-config-10),
  never a caller model name. CHAIN-ENTRY CLAUSE (amended 2026-10-26, parent
  decision): a chain entry declares the runtime it serves; when the queue
  dispatches a job to an entry (chain targeting, INV-queue-15), that entry's
  declared registered runtime serves the job's function there — the persona's
  model binding governs LOCAL card selection only. This is the operator's Device-A
  carryover rule 6 in data form ("the coder may use model-o or model-coder, whichever
  is loaded"): the coding function runs on whichever registered runtime its
  chain entry declares. The declaration is data, never a guess: an entry whose
  declared runtime is unknown or unregistered is refused BY NAME — never a
  guessed runtime, never a caller model name. The persona binding itself must
  still resolve (INV-config-4) and never defaults. PIN CLAUSE (2026-11-11): a
  chain-targeted offer to an entry the persona pins (`card@model`,
  INV-config-12) requires the PIN instead of the binding. On a local card the
  pin is the job's runtime exactly as for a persona bound to that model (the
  lease, the serve-set swap, the idle hold and the arbiter's grant all see
  it); on a runtime-declaring entry a pin other than the declared runtime is
  refused, never served by another runtime. A bare entry of a `current`
  persona still runs what the device holds and never swaps; an un-targeted
  offer names no entry and is never pinned. SERVED-IDENTITY CLAUSE
  (2026-11-25): on an entry whose served
  runtime is observed — a remote slot (`slot.ServedIdentity`), which for a
  profiled slot serves one registered profile at a time — the identity that
  serves a job is what the admission's fresh probe observed (a profiled
  slot's loaded profile NAME, a profile-free slot's declared runtime), never
  the declared anchor. The job runs there only when that identity is the one
  the job states: its named model (`job.dispatched` `named_model`,
  INV-queue-14), else its pin, else its persona binding when the binding is
  an identity of that entry; a job stating none (a `current` persona, or a
  binding the entry cannot serve — rule 6 above) runs on what the entry
  serves. Another servable identity answers busy (phase `busy_identity`: the
  queue walks on or keeps the job queued, the switch machinery may load it),
  an identity the entry can never serve is refused by name, and an
  observation naming no identity admits nothing — a job is never run on the
  wrong model and never failed for it. The pin rule above holds on a
  profiled slot against the loaded profile. Priority carry-through is the
  queue's rule (INV-queue-4), not an execution concern. Owner:
  core/execution/slot.
- INV-execution-9: A remote slot (a frozen endpoint host:port from config,
  no local GPU lease — the arbiter owns local cards only) is a first-class
  execution slot with a serial actor: one generation at a time, no cross-slot
  holds; readiness is a positive endpoint probe (a live, verified backend at
  the endpoint), never "started"; drain is no local VRAM (endpoint quiescence
  or none, per config). Owner: core/execution/slot.
- INV-execution-10: Remote-slot cold start and recovery: an unreachable
  remote backend (reachable=false — the controller cannot reach at all,
  distinct from reachable-but-wrong-model) may be cold-started without waiting
  out the idle-grace window (that window protects an already-loaded backend
  from thrash); a cold start still requires proven eligible fallback demand,
  both local cards proven busy, and no unresolved ownership. On-demand
  recovery is an authenticated wake/recover published to the serial actor's
  wait boundary; a latched switch failure backs off 60s and clears when no
  demand remains or the loaded profile already satisfies the request (a
  latched failure must not freeze the actor). The retained original owner of
  a durably finished, failed remote request may reclaim its own stuck backend
  (finished-owner terminal recovery) when the idle handshake fails: it is
  authorized only by the retained exclusive owner + the watchdog policy
  entry, may only gracefully close and relaunch the exact frozen profile, and
  physical readiness is not execution release — the normal idle handshake and
  atomic resource receipt still gate dispatch; failed outcomes are immutable
  and never replayed. Owner:
  core/execution/lifecycle.
- INV-execution-11: Tool-call completion signal (INV-queue-13 input): the
  completion path of a job reports, with the retained result, whether the
  completion was a tool_calls continuation opportunity: an accepted,
  error-free, QUIESCENT completion whose final assistant message carries
  non-empty structured tool_calls with finish_reason tool_calls. Anything
  else — error, stop, cancellation, malformed tool arguments — reports no
  expectation (the queue then authorizes no burst). (The former no-cache and
  closed-batch exclusions were deleted 2026-11-12, FINISH_PLAN CO-15: no
  backend ever set them.) The completion also reports the executed runtime (the
  model_key of the backend that served the job) so the queue's continuation
  identity is complete (subject, repository, native session, runtime). The
  signal is emitted only after the slot's quiescence proof for that job
  (INV-execution-4): a tool_calls completion reported before quiescence
  authorizes no burst. The signal rides the D15 job.result event as two
  sibling fields beside the retained payload (not inside the retained
  envelope); it is observation only — it creates no lease, no reordering,
  and no second job. A completion signal that reports tool_followup without
  an executed runtime is malformed and is rejected at the wire boundary
  (core/wire); the queue authorizes no burst for it. Owner:
  core/execution/slot (signal construction); core/wire (malformed
  signal rejection).
- INV-execution-12: Remote-slot profile policy (the Device-A residency rules):
  chat runs only on the already-loaded chat anchor and never forces a model
  switch; an idle backend left on the coding profile settles back to the chat
  anchor after the idle grace with no demand required. The profile loop's
  per-entry switch tick runs SINGLE-FLIGHT and NON-BLOCKING for the loop
  (operator 2026-12-10): an entry whose switch attempt is already in flight
  (the device wait is bounded by the device's own ready-timeout, up to 300 s)
  is skipped this tick and its attempt runs in a goroutine from the loop
  context — one slow entry's switch never stalls the other entries'
  idle/switch ticks. Owner:
  core/execution/lifecycle.
- INV-execution-13: Generation telemetry (D20): every accepted generation
  records exactly one telemetry record, carried on the D15 job.result event as
  an optional `timings` object beside the retained payload and stored with the
  job — prompt_tokens, cached_tokens, generated_tokens, ttft_ms, prefill_ms,
  decode_ms, decode_tps, prefill_tps, switch_ms, kv_class_at_start, model,
  card, started_at, finished_at. prompt_tokens is the whole prompt (the
  OpenAI `usage.prompt_tokens` meaning) and cached_tokens its reused part:
  each engine names its reuse count beside a processed-only `prompt_n`
  (llama-server and Model-B `cache_n`, the quantized backend `prompt_cached`); with no known
  reuse count the whole prompt is `usage.prompt_tokens` and the disagreement
  is logged (`timings_prompt_disagree`). Numerics are finite and non-negative,
  cached_tokens <= prompt_tokens, and kv_class_at_start is one of
  warm|parked|cold|unknown. `parked` names reuse materialized from the
  engine's persisted store (a host-RAM prompt-cache pool or an on-disk
  conversation tier), never resident VRAM; the store and its eviction are the
  engine's own, not the plane's. The store survives the takeover gap between
  the engine's stop and its next start — a stopped engine runs no writer
  against it (INV-execution-5). A completion MISSING timings is accepted and
  recorded as an unknown record (never rejected); MALFORMED timings (negative,
  non-finite, or contradictory) is rejected at the wire boundary
  (core/wire), the same discipline as the INV-execution-11 malformed
  signal rejection. The store row (one row per generation, bounded rolling
  retention per model+card, single writer: the execution result path) is the
  authoritative rate source for the estimator (INV-queue-16). Owner:
  core/execution.
- INV-execution-14: Job wall-clock deadline: a run that exceeds the
  configured job wall-clock bound (queue.job_wall_clock_seconds,
  INV-config-13 — distinct from the queue's band wait windows and the
  prepared-lease window) is terminal-typed at the slot run boundary: the
  typed `job_wall_clock_deadline_exceeded` job.error (the wire code,
  core/wire) publishes exactly once IN PLACE OF any success or
  cancellation outcome, and the expiry is logged as a typed notice when it is
  observed. ABORT CLAUSE (D1, 2026-10-28 - closing the original limitation):
  at the expiry the in-flight generation REQUEST is aborted at the backend
  transport boundary (the same abort semantics as the client cancel; the model
  process is never signalled, killed or restarted) and the typed
  `deadline_abort` evidence logs with its phase. The deadline path is a
  wedged/unknown attempt: it keeps the conservative quiescence requirement
  (INV-execution-4's cancel-abort acceptance never applies to it), the
  boundary still proves quiescence, releases the lease and drains before the
  slot idles. 0 disables the bound. The outcome is sticky: once expired, a late success or a
  cooperative user-cancel receipt cannot erase it. The deadline semantics
  have exactly one owner (core/execution/slot); the code vocabulary has
  one owner (core/wire). Owner: core/execution/slot.
- INV-execution-15: Refusal classification at the backend error decode:
  every decoded backend failure carries exactly one closed class — `hard` (a
  deterministic capacity/context refusal: prompt+reservation >= the model's
  context contract as measured by the backend's own tokenizer — the registry
  `context` fact; re-measuring cannot admit the generation), `transient`
  (anything undecoded — the safe typed fallback), or `pending` (INV-
  execution-16). A hard refusal terminalizes IMMEDIATELY as the typed
  `context_length_exceeded` job.error with its fixed public message ("The
  request exceeds the model context window. Compact the conversation and
  retry.") and ZERO retries, uniformly for every request kind (no kind branch
  exists in the classification); the upstream body never rides a hard code
  (sanitized boundary). A transient failure keeps the generic `run_failed`
  terminal and, at admission, retries only under the queue's existing bounded
  backoff (INV-queue-8 — no second backoff exists). Identifiers only: the
  closed structured allowlist `error.code`/`error.type` ∈ {context_length_
  exceeded, exceed_context_size_error} on status 400/413 — message text is
  never sniffed. An in-band error event of a streamed completion (after the
  200: admission is past) is TRANSIENT `run_failed` carrying the backend's
  own `error.message` (`DecodeStreamFailure`, 2026-11-14). The closed code
  set is {run_failed, context_length_exceeded, result_invalid,
  observation_pending}; `result_invalid` (the answer rule, Completion
  signal) was missing until 2026-11-14 and the boundary's named code fell
  back to run_failed. Unknown codes fail closed to the typed fallback (never free
  text). Evidence: one `refusal_class=hard|transient` log line per failed
  run. The classification has one owner (core/execution/lifecycle/
  refusalclass.go — the decode owner); the closed typed vocabulary and the
  run-failure mapping have one owner (core/execution/slot). Before the
  backend round trip a local backend refuses a payload whose prompt
  estimate exceeds the model's registry `context` with the same hard
  terminal; the estimate is the core's ONE estimator,
  `wire.EstimatePromptTokens` (core/wire/promptsize.go), the same function
  the queue's fit gate reads at admission (INV-queue-15), so no second
  estimator exists. Owner: core/execution.
- INV-execution-15b: The `job.error` event (`wire.Err`) carries an OPTIONAL
  `incident_id`: the execution owner's interruption identity — the arbiter
  stop-grant ID of the in-flight stop that killed the run, when the run's
  failure WAS that stop (the lifecycle's racing-completion path,
  `Backend.beginCompletionID`). It is ADDITIVE and opaque (compared, never
  interpreted, INV-config-5): the queue's entry breaker dedups a common
  identified incident by it, independently of timestamps (INV-queue-25).
  EMPTY is the valid unknown-cause shape — a terminal that predates the field,
  or a failure with no identifiable incident — and `wire.Err.Validate` is
  UNCHANGED (missing-is-valid, the Timings discipline): an old peer's frame
  decodes exactly as before. The identity is never a new code and never
  sniffed from the message (the INV-execution-15 discipline); a terminal on a
  backend with NO in-flight stop carries the EMPTY id, never a stale grant.
  Owner: core/wire (the field), core/execution (the attribution).
- INV-execution-16: A PENDING readiness observation — one that could not be
  COMPLETED (the readiness metadata is momentarily unobservable: a probe
  timeout or cancelled window — an OBSERVED absence is not pending) — is
  neither readiness nor a refusal. The offer CONCLUDES at once (the
  offer-terminus rule, 2026-10-31): it is ACCEPTED under the granted lease
  and the run starts — the run's own bounded readiness wait absorbs the
  load (a load in flight is not a refusal). Holding the offer open across
  the load made the accept land after the queue had abandoned the offer as
  busy, so the job ran with the queue still showing it queued. It is never
  recorded as a refusal (no busy ack, no failure record, no retry budget
  spent). An observed not-ready stays the ordinary transient busy answer
  (the queue re-offers under INV-queue-8). An unknown observation value
  fails closed to not-ready. Evidence: one `refusal_class=pending` log line
  per pending observation. Owner: core/execution/slot (the vocabulary
  and the admission), core/execution/lifecycle (the observation
  classification at the probe). The former hold machinery and its
  `queue.observation_hold_secs` pacing are gone; that knob now paces the
  completion's restart retry (complete.go awaitRestart). The retry waits
  only for a backend that can come back by itself: one not ordered to stop
  whose unit reads active (the engine is loading) or activating (systemd is
  restarting it), by the helper's own is-active word (`UnitState`). A unit
  that reads inactive or failed is restarted by nobody (`Restart=no` on the
  an excluded runtime profiles, a start limit): the wait and the run end at once with the
  transport failure, where they used to hold the lease and the card until
  `job_wall_clock_seconds` (2026-12-01). An unreadable state is not a dead
  unit and keeps the wait.
- INV-execution-17: The idle/activity clock that feeds the INV-execution-12
  idle-grace decision (the pure ProfilePolicy.IdleReturn / Switch) is refreshed
  ONLY by real backend execution — an admitted generation's commit, its own
  end, and the two cooperative aborts (INV-execution-3's client cancel and
  INV-execution-14's wall-clock expiry: an abort is the run's LAST real-
  execution instant, and a late completion never re-anchors — "never reset the
  idle/warm grace"). A dispatch that dies at preflight or refusal NEVER
  refreshes it: phantom traffic cannot masquerade as activity and starve a
  model switch. The grace value is config (the registry's validated
  slots.<entry>.idle_grace_seconds reader); the wiring is injectable. Evidence:
  one `idle_clock_refresh=real|phantom-ignored job=<id> phase=<phase>` line per
  observation. The phase vocabulary is closed and has one owner
  (`slot/activity.go`): real — `run`, `complete`, `cancel_abort`,
  `deadline_abort`, and the remote switch wiring's `switch` (a verified
  INV-execution-19 receipt), `identity` (a positively observed backend
  replacement) and `recovery` (a terminal-recovery relaunch, INV-execution-10);
  phantom — `preflight`, `refusal`, and one phase per busy answer:
  `busy_running` (running or quiescing), `busy_unservable` (the runtime is
  outside the entry's serve set), `busy_park` (weaker work for another runtime
  behind the parked hold), `busy_grace` (equal-priority session-less work for
  another runtime inside the park's idle grace), `busy_lease_turn` (the parked
  lease could not end for the runtime's own lease). Owner: core/execution/slot
  (the typed observation vocabulary and the emitting actor),
  core/execution/lifecycle (the clock).
- INV-execution-18: Named-demand preemption: persistent unmet named-profile
  demand — standing queued demand naming a registered profile DIFFERENT from
  the loaded one — preempts the idle grace after a bounded continuous wait
  (`execution.demand_preemption_seconds`, default 75, range 0..3600 seconds
  validated; 0 disables preemption — the demand then waits out the grace like
  every switch) and its profile is the switch target. Below the delay the idle
  grace is honored on every switch, and at grace expiry the DEMAND's profile —
  never the anchor — is the target while the demand stands. With no unmet
  named demand the decision is byte-identical to the pure ProfilePolicy
  (grace intact, anchor flip intact — INV-execution-12 rule 4). A satisfied
  demand (naming the loaded profile) exerts no PREEMPTION pressure and its
  window resets, but while its row stands it PINS the loaded profile against
  the idle return — its job is queued for exactly this profile, and flipping
  to the anchor under it livelocked with the named hold (2026-10-30, the Device-A
  port's demand pin); the pin ends with the row (release or terminal).
  Amendment (2026-11-25): a demand row the queue
  marks `preempt` (wire.ProfileDemand, INV-queue-17: the demanding job's aged
  band outweighs the loaded profile's queued work, or it is a foreign job past
  its band's window) is the switch target at once, before the idle grace and
  the preemption delay (`ProfilePolicy.Switch` gains `preempt`; its first
  clause after the no-unmet-demand return). The other clauses are unchanged:
  an unmet demand with no loaded-profile work still preempts at
  `demand_preemption_seconds`. The serial actor applies a switch only between
  jobs (rule 1: a running job is never interrupted). Pinned by
  `TestSwitchPreemptsWhenTheQueueSaysDue`.
  Evidence: one `demand_preempted naming_wait_s=<s> profile=<p>` line per
  continuous unmet window. Owner: core/execution/lifecycle (the pure
  decision and the demand runtime; the demand feed is INV-queue-17's
  wire.ProfileDemand).
- INV-execution-19: Remote profile switch transaction: the remote entry's
  serial actor is the ONLY switcher (INV-execution-9, one actor per entry;
  offers are answered busy/hold for the whole transaction at the actor's
  serial boundary). One transaction at a time per entry. Preconditions (all
  positive — any gap refuses the transaction BY NAME before anything begins,
  with no device call and no latch): the presenting actor owns the entry
  (`switch_not_owner`), no running job on the entry (`switch_running_job`),
  no unresolved ownership claims (`switch_unresolved_ownership` — unknown or
  unproven ownership is never authority), the demanded target is a registered
  profile of the entry (`switch_unknown_profile`), the endpoint positively
  idle from a fresh device status — ready and not busy; a stopped or
  unobservable endpoint is the cold-start path (INV-execution-10), never a
  warm switch, and absence of evidence never reads idle (`switch_not_idle`),
  and the switch-failure latch permits (`switch_latched`, INV-execution-10's
  SwitchLatch). Transaction: select through the typed device control wire
  (installer/device-b's client — the device pack owns the atomic transition, its
  KV save/restore receipts and the device-side rollback reaching the failed
  phase; the host never writes device state) → host-side post-verify: a FRESH
  status whose identity matches the registered pin (profile name + model +
  context; the pinned binary is the device's positive argv attestation inside
  every status) → re-report wire.profile.state. Any failure once the flip
  began (select error, unobservable or mismatched post-verify —
  `switch_identity_mismatch`) latches 60s: never blindly retried, receipts
  retained, cleared only by INV-execution-10's two named conditions (no
  demand remains; the loaded profile already satisfies the request) or the
  backoff expiry. A post-flip verification failure additionally drives the
  compensating rollback select back to the positively-observed previous
  selection before the latch stands. A failure never re-reports profile state
  (state is never invented; the tracker re-probes). The already-loaded,
  identity-matched target is the idempotent no-op (still re-reported). The
  switch TARGET is the standing unmet named-profile demand's profile
  (INV-queue-17's wire.ProfileDemand rows: the operator's explicit selection
  is highest intent — it outranks every queue demand regardless of priority
  band — then the queue's admitted priority, band 1 first, ties the longest
  continuous unmet wait; the idle-grace and preemption rules are INV-execution-12/17/18;
  mg3 divergences, named: the both-cards-busy
  overflow gate is mg3's queue chain routing (INV-queue-15) — demand rows
  exist only for jobs already routed to the entry; the cold path is
  INV-execution-10's evidence gate; the continuous-unmet window is per demand
  row and never moves backward, where mg3 resets it on target change; and
  any transaction failure latches, where mg3 latches only select
  failures). A switch is never execution authority: dispatch still requires
  the INV-queue-14 hold to clear on the EXACT reported profile. INV-
  execution-5 RECONCILIATION (decision ownership): runtime.grant is NOT
  extended to remote endpoints — a lease-free frozen endpoint's flip
  authority is the serial actor's exclusive entry ownership + positive idle
  evidence + the INV-execution-12 policy (there is no grant identity for a
  device that holds no lease; the arbiter owns local cards only). Evidence:
  one `switch_transaction profile=<p> previous=<p> phase=verified|
  already_loaded|refused|failed|rolled_back code=<c>` line per transaction
  outcome. A refusal/failure/rollback line ALSO carries the decision's facts
  (`running_job=<id> unresolved=<n>` on an authorize refusal, `state=/busy=`
  on a not-idle refusal, `entry=` on the rest) so a refused switch is never
  opaque: the 2026-12-10 wedge was a switch refused code=switch_running_job
  that the journal could not say WHICH job held the entry. Owner:
  core/execution/lifecycle.
- INV-execution-20: The actor honours the arbiter's cooperative yield. Every
  renewal answer carries the arbiter's `yield` (docs/contracts/arbiter.md:
  stronger same-card work waits, or — past the idle holder's grace — a
  same-or-stronger external request). A reported yield arms the holder: a
  running generation still finishes (INV-execution-2) and its job boundary
  releases the lease outright instead of parking it; a lease already parked
  in its warm window (G3) releases at the reporting tick. The arm clears
  with the lease. A P3 lane therefore never holds the card against a P2
  waiter beyond its current job (operator 2026-11-02: "a p3 should never
  block a p2"). The parked lease also groups the loaded model within a band
  (operator 2026-11-11: "STILL NO FIFO - always group the loaded model of
  same prio"): an offer at the park incumbent's priority for ANOTHER runtime
  is answered busy (the queue keeps the job queued and re-offers it on its own
  refusal ladder, INV-queue-8) until the park has been idle for the card's
  managed idle-flip threshold (`Options.IdleGrace`; the plane reads
  `config.ArbiterBounds.ManagedIdleFlip`, the arbiter's own reader, so a card
  without `managed_idle_flip_secs` gets the same 30 s default on both sides,
  2026-11-13); then it joins. A stronger offer joins at once, a weaker one
  waits out the hold, a same-runtime offer warm-joins, and a coder turn (an
  offer carrying a session, `queue.Job.CoderTurn`) joins at once — its
  protection is the arbiter's own grace. Every join asks the arbiter first
  (2026-11-13, CO-60): one renewal naming the offered job; an answer that is
  not held, or that reports a yield, ends the park there as the heartbeat
  would, and the job's own acquire is the arbiter's decision (its waiter bar
  refuses a new job behind a stronger claim, and the offer is answered busy).
  A job never starts on a parked lease past a yield the arbiter would report
  for it. A join never changes the priority (2026-11-15): the arbiter weighs a
  lease at the priority it was admitted with for as long as it is renewed
  (INV-queue-4), so an offer of another priority — stronger, or a weaker
  same-runtime warm join — returns the parked lease WITHOUT the runtime's
  drain (the model stays loaded) and is admitted by its own acquire at its
  own priority (live 2026-11-14 22:00 to 2026-11-15 05:00: a card-1 lease
  admitted for a P1 job carried P2/P5 work for seven hours, and a waiting P2
  render never got the card). A join never changes the runtime (2026-11-13, CO-18d): a renewal
  names none, so a job naming another runtime than the lease was granted for
  ends the park and its own acquire names that runtime; the arbiter decides
  the change (beside the host lock, INV-arbiter-12 refuses it `host_lock` and
  the loaded runtime stays). A job naming no runtime runs what is loaded and
  joins, except on an excluded runtime's lease (INV-execution-6). Both park holds (`busy_park`, `busy_grace`) are policy holds bounded
  by the job's band window (INV-queue-7, CO-63d 2026-11-13; the one starvation
  bound until 2026-11-25): an offer the queue marks `starved` (`job.dispatched`,
  meaning due — it has waited W(its band), the queue's one window table,
) passes them, a P1 park included, exactly as the
  queue's sole-P1 hold (`residency_deferred`) releases at the window; it still asks the arbiter like any join or acquire,
  and a running generation is never interrupted.
  Owner: core/execution/slot (the lease wire half:
  core/execution/lifecycle LeaseClient.Renew).

- INV-execution-20a: The boundary's no-park guard: a FAILED run whose failure
  carries the arbiter stop's grant identity — `IncidentID`, set ONLY while the
  arbiter's stop is in flight (`runFailure.incidentID` <-
  `RunError.IncidentID` <- `wire.Err.IncidentID`) — never parks its lease at
  the job boundary; it releases outright (`endLease`). The run the stop
  interrupted is over, and a claim parked past the stop outlives it to the
  dead-reap while the stop was made for. A PLAIN failed run (empty
  `incidentID`, no armed yield) keeps the D5 warm-park — the standing lease
  outliving the job is the law. The boundary has NO direct arbiter-stop
  knowledge: the stop fact reaches it ONLY through its own run's `incidentID`
  (or the armed yield), so the guard keys on the arbiter's OWN stop and never
  on "unit inactive" or "run failed" alone. The arbiter half (the job-terminal
  seam's release-on-stop + the stop-record) is docs/contracts/arbiter.md's
  "the arbiter's own stop ends the claim at the stop". Owner:
  core/execution/slot.

- INV-execution-21: The demand-start path (a local card entry's backend
  materialized on demand — `cardClient.ensure`) emits one
  `demand_start entry=<e> card=<c> target=<t> event=<ev> <facts>` line per
  decision: `demand_start_refused` (the typed start refusal stands, with its
  retry window), `demand_start_swap`/`_swapped`/`_swap_failed` (the loaded
  runtime drains and the target starts), `demand_start_backend_died`/
  `_backend_stopped` (a stale backend dropped; a self-death anchors the crash
  cool-off), `demand_start_crash_cooldown` (a self-died launch is not
  respawned within the window), `demand_start_launch`/`_started`/
  `_launch_failed` (the cold start). The path was silent through the
  2026-12-10 wedge ("why did the queue not bring the backend back") — the
  journal now says whether ensure fired, refused or cooled off. Owner:
  core/execution/plane.

- INV-execution-22: The Device-A lifecycle verbs (`runtime.stop` / `runtime.start`,
  the gateway's `/v1/runtime/device-a/*` family —) run
  on the NAMED entry's SERIAL actor, never on the shared stream receive loop.
  The router (`core/execution/plane/router.go`) resolves the demand's slot to
  the entry, resolves the entry's device control channel (the `ctlFor` resolver
  wired into `newRouter` at construction — the same `p.ctlMu`-protected registry
  the switch wiring and the wake-recover seam use; an entry without one answers
  the explicit `no_control_channel` refusal, never a nil call), and hands the
  bounded device verb to the entry's actor as a `lifecycleEvent`. The actor is
  the outstanding-work fence (review 2026-12-11 blocker 1): it verifies
  its OWN state at the serial boundary — a slot that is NOT idle (acquiring /
  running / quiescing) refuses `switch_not_idle` and the device is NEVER touched
  (a live generation, an open boundary or an in-flight acquire is never
  interrupted by a device stop); only an idle slot performs the transition, in
  its OWN goroutine (the `spawnRecover` idiom — the actor goroutine never blocks
  on device I/O, offers keep flowing), single-flight (`lifecycleBusy`: a second
  verb during an in-flight transition refuses `lifecycle_busy`). The CORRELATED
  result rides the actor's `LifecycleResult` seam as `wire.LifecycleResult`
  (`lifecycle.result`, DISCLOSED): `{verb, entry, ok, reason, detail}` — the
  device drain proof on success (`ok`) or the named refusal (`switch_not_idle` /
  `lifecycle_busy` / `transition_failed`). The router never performs the verb
  itself and never discards the device's result; the plane wires the seam to its
  sender so control reads `stopped`/`started` or `switch_not_idle` instead of
  only a submission receipt. Evidence: one `runtime_stop`/`runtime_start outcome=…
  reason=… detail=…` line per demand (queued / refused), plus the typed
  `lifecycle.result` frame per transition. Owner: core/execution/plane (the
  routing + resolver), core/execution/slot (the serial fence + the seam).

- INV-execution-23: A model's demand-start readiness wait is bounded by the
  model's declared `ready_wait_secs` (`config/models.json`, read through
  `core/config` — `lifecycle.Manager.ModelReadyWaitSecs` → `config.Model.ReadyWaitSecs()`,
  INV-config-6); the `backendReadyWait` constant is the fallback for a model
  that declares none (0), and the deadline is anchored at the launch (the
  readiness-wait start — `cardClient.waitReady`'s `time.Now()`), not the grant
  (the grant may have waited for the lease; the launch budget is the backend's
  own cold load). The deadline arm is the typed `launch_budget_exceeded`
  (`wire.CodeLaunchBudgetExceeded`, distinct from the mid-run `run_failed`
  `wire.CodeRunFailed`): a backend launched by this grant that is not ready by
  the ceiling is a launch-phase expiry the queue re-queues (INV-queue-30),
  never a mid-run death. Owner: core/execution/plane (the wait), core/config
  (the registry fact), config/models.json (the declaration).

- INV-execution-24: The unit-stop path actuates ONE `unitControl.Stop` per unit
  per stop-completion. Each arbiter stop record (one per grant) actuates the
  unit stop; a per-unit gate (`lifecycle.Manager.unitStopGate`/`unitStopFinished`
  /`unitStopReset`, the `unitStops` state) lets the FIRST record for a unit own
  the `appctl stop` and a later record for the SAME unit observe the in-flight or
  confirmed stop — it skips the redundant round-trip but STILL emits its own
  `phase=stopped` line, so the arbiter and the demand ledger read is unchanged.
  A FAILED stop does not confirm (the next record may still stop it); the
  confirmed state resets on **every** start that brings the unit back — the
  resident-adopt start (`startLocked`), the managed start (`startManagedUnit`),
  the release-side restore (`RestoreUnitResident`) AND any start outside the
  manager entirely: a CONFIRMED stop is re-proved against the unit's own
  is-active answer before the gate may skip a stop record, so a start no manager
  path saw (a raw `appctl restart`, or `Restart=always` after a crash) cannot
  leave a live unit "confirmed stopped" — an ACTIVE unit invalidates the
  confirmation (`unit_stop_confirm_invalidated`; an unreadable is-active answer
  is not evidence of death: the confirmation stands, fail closed) and the next
  stop record actuates (the 2026-12-15 wedge: a raw restart + a crash
  resurrection left the arbiter's stop records as log lines for 50+ minutes
  against a live unit holding a card). A confirmed-stopped unit never stays
  "confirmed stopped" across any start that brings it back (a failed restore
  start does NOT reset — the unit didn't come back). The gate covers the
  unit-stop actuations (`stopUnitResident` peer+unit, `stopManagedUnit`), NOT
  the child-path drain (`stopInProgress`), NOT the start-side drains
  (`drainManagedPeers`, `DrainOrphanUnits`, the switch drain).
  Evidence: one `appctl stop` per unit per stop-completion; the 2026-12-12 live
  burst (the card-2 model-s unit stopped seven times in two seconds, one per render
  grant; the card-1 model-b unit twice in one second) no longer re-stops an
  already-stopping unit; the 2026-12-12 operator repro (a restore-side start
  left the confirmed stop standing, the next stop skipped the actuator and
  reported `drain_proven=true` on a LIVE resident) is pinned by
  `TestARestoreStartResetsTheConfirmedStopState`; the 2026-12-15 wedge (a start
  outside every manager path) is pinned by
  `TestAnExternallyRestartedUnitInvalidatesTheConfirmedStop`.
  Owner: core/execution/lifecycle. Proof: `core/execution/lifecycle/
  unitstop_coalesce_test.go`.

## Wire / state

Slot actor state per card:

```json
{"card":"<uuid>","slot_id":"card-<uuid>","phase":"idle|acquiring|running|quiescing",
 "lease_id":"<uuid>","running_job_id":"...|null","running_job_ids":["..."],"held_by_pid":null}
```

`running_job_id` is the serial floor's single run (null when none runs; a
capacity-1 slot always carries its single run here). `running_job_ids` is the
CONCURRENT slot's JOINED set (INV-execution-1 as amended): the generations that
JOINED an already-running first generation. It is ABSENT/empty on a capacity-1
slot, which keeps the exact legacy shape above. The frozen keys
(`running_job_id`, `held_by_pid`) never change meaning; `running_job_ids` is
additive, so a consumer reading only `running_job_id` still reads the serial
floor exactly.

**Slot-state exposure on the D15 stream (L311, DISCLOSED like profile.state):**
the state JSON above was the plane's own log line alone; since 2026-12-11 the
plane ALSO sends the phase snapshot to control as the typed `slot.state` event
(`wire.SlotState`, core/wire/slotstate.go): `{"entry":"<entry>","phase":
"idle|acquiring|running|quiescing","job_id":"...|absent","at":<float secs>,
"revision":<uint64>,"epoch":"pid:<pid>:start:<ticks>|absent",
"departed_job_id":"...|absent"}`. The phase vocabulary is the slot's own; control
compares against the two names it cares about (`idle` and `running`) and never
interprets the rest. `job_id` rides the running phase and is ABSENT on an idle
report — the absence IS the data (the same omission idiom as profile.state's
absent entries). The plane sends on the actor's emit cadence, which is
state-change driven (the heartbeat never emits), so the reports are bounded; the
stream's at-least-once delivery stays idempotent (the sink replaces the entry's
last report).

Three ADDITIVE fields carry the attempt-scoped reconcile's evidence (review
2026-12-11 blocker 2; a consumer — or a control — reading only the fields above
still reads the legacy behavior, the new fields read as zero/empty):

- `revision` — a monotonic per-actor counter, incremented on EVERY emit. It is
  the control's FRESHNESS guard: an idle report whose revision does not advance
  past the entry's last-seen revision is a stale or duplicate delivery and never
  re-reconciles. An actor from before the addition reports 0 and every report
  reads fresh (the legacy behavior, never worse).
- `epoch` — THIS execution process's identity (`pid:<pid>:start:<ticks>`, the
  same shape the control's N-4c epoch uses; core/cmd/mg3-execution's
  `processEpoch`, wired via `plane.Options.Epoch -> slot.Options.ControlEpoch`).
  It is the control's INCARNATION guard: a report whose epoch is set and differs
  from the live peer's names another execution process and never reconciles the
  live one's rows. Empty (a test or a plane from before the addition) is inert.
  The epoch is validated BEFORE the freshness watermark is updated: a
  rejected-incarnation report never lifts `lastSlotRev` or writes `lastSlot`
  (release blocker B2, operator 2026-12-12 — the old order updated the
  watermark first, so an old-epoch report with a high revision POISONED the
  watermark and discarded the live peer's lower-revision report forever,
  leaving the departed job running; pinned by
  `core/control/gateway/reconcile_slotidle_test.go`
  TestSlotIdleRejectsAnOldEpochReportWithoutPoisoningTheWatermark).
  The SAME epoch string also rides the execution peer's hello
  (`wire.StreamClientOptions.Epoch` → `HelloPayload.Epoch`, computed ONCE in
  mg3-execution's main — the client and the plane name the SAME process): the
  control records it as the live peer's epoch (`peerEpoch`), and an
  INCARNATION CHANGE (a hello announcing a different non-empty epoch than the
  last live peer's) RESETS the slot-idle sink's `lastSlotRev` freshness map —
  a restarted execution process's revision sequence restarts at 1, so without
  the reset the freshness guard would filter the restarted process's genuine
  reports forever (a genuine missing-terminal zombie on a restarted entry would
  never reconcile until a control restart; review 2026-12-12 rework,
  blocker 2 follow-up). Pinned by
  `tests/contracts/gateway/slot_idle_attempt_scoped_test.go`
  TestSlotIdleReconcileResumesAfterTheExecutionProcessRestarts.
- `departed_job_id` — the job id stamped at the TRUE departure points (the
  boundary idle, and a concurrent slot's terminal publish) and reported ONCE
  (then cleared). It names the ONE attempt the idle report releases.

The control's slot-idle reconcile (gateway/recovery.go's `reconcileSlotIdle`,
triggered by the report — never a periodic sweep) is ATTEMPT-SCOPED: it
terminalizes ONLY the named departed attempt's STILL-RUNNING row on that exact
entry via `Queue.FailRunning`'s `status='running' AND executed_entry=?` CAS (the
named reason `slot_idle_no_terminal`, docs/contracts/gateway.md). A report with a
NAMED departure terminalizes exactly that attempt; a report with NO named
departure (the genuine missing terminal) sweeps the entry's STILL-RUNNING marks
through the SAME running-only CAS — a queued or prepared row (a later accept
whose running CAS has not landed) is NEVER terminalized, because the CAS is
running-only. That is the review's guard: never use age or an entry-only empty
snapshot as permission to fail the current set — the permission is a
STILL-RUNNING row on the entry, proven by the scoped CAS. The busy mark and
generation ownership retire ONLY on durable success; a transient store error
keeps the mark for a retryable reconcile, never a silent loss. The
boot/reconnect `reconcileRunning` is untouched. A control from before the
addition ignores the kind (counted unrouted); the state JSON stays the plane's
own floor beside it. Owner: core/execution/slot (the emit), core/execution/plane
(the send), core/control/gateway (the sink), core/control/queue (`FailRunning`).

**The COMPLETE concurrent set** (2026-12-05 review clarification, Reviewer's
finding 8) is `running_job_id` (when non-null) PLUS `running_job_ids`. Neither
field alone is the complete set: on a concurrent slot the first generation is
in `running_job_id` and the joined generations are in `running_job_ids`. A
consumer that needs the full admitted set must read BOTH. A consumer that reads
only `running_job_ids` would undercount occupancy on a concurrent slot (it
would miss the first generation); a consumer that reads only `running_job_id`
would miss the joined generations. The split is intentional: it preserves the
serial floor's exact legacy shape (capacity-1 slots carry their single run in
`running_job_id` and nothing in `running_job_ids`).

Lease heartbeat (renewed during inference):

```json
{"action":"renew","lease_id":"<uuid>","ttl_secs":900,"lease_phase":"active",
 "active_job_id":"..."}
```

Cancellation (peer-EOF observation of the exact job — the cooperative abort,
D1):

```json
{"action":"cancel","card":"<uuid>","job_id":"..."}
→ {"state":"cancelling"}  → terminal status "cancelled" after the quiescence
  resolution (the positive proof or INV-execution-4's cancel-abort acceptance)
```

- the abort drops the in-flight generation REQUEST at the backend transport
  boundary (the model process is never signalled, killed or restarted);
- the typed cancelled terminal rides job.result (`status: "cancelled"`). A
  CANCELLED result MAY carry NO retained payload — the abort cut the
  generation short and there is nothing to retain (the typed-wire
  Result.Validate rule, core/wire/dispatch.go); a done result still
  requires its payload exactly as before (INV-queue-2).
- the abort's OWN transport outcome is the cancel's outcome, never a run
  failure (2026-12-10, the 17:15 incident — D23): the run's transport answer
  after the cooperative cancel is the cut's artifact. An empty body, any
  ParseCompletion incomplete the abort cut before the backend answered, and
  the exact `context.Canceled` all land the typed cancelled terminal — never
  `result_invalid` (`slot.abortResult`). A real typed backend failure that
  raced the cancel keeps its own error terminal (INV-execution-5).

Quiescence proof (all slots positively idle before release):

```json
{"quiescent":true,"idle_slots":["<uuid>"],"active":[]}
```

The D15 `job.quiescent` (execution → control) that follows a job's terminal
names THAT job: `{"job_id":"<job>","capability":"<capability>"}` — control
releases exactly that job's generation (INV-gateway-8), never the other jobs of
the capability still running on other entries (FINISH_PLAN CO-65). The
capability stays non-empty (a control from before CO-65 ignores `job_id`, and
an empty capability is the release-all). Only the drained plane's shutdown
sends the empty release-all `{}`. Owner: core/execution/plane (router
`finish`).

Every `job.offer_ack` names the frame it answers: `offer_seq` is the envelope
`seq` of that `job.dispatched` (the stream client stamps it on the decoded
offer; the hello announces `frame_acks`), echoed by the router's own answers
and the slot's (N-4b, 2026-11-13). With it they echo `offer_epoch`, the
`epoch` of the control hello on the connection the frame arrived on (the
seq restarts with each control process; the hello announces `epoch_acks`,
N-4c). A job has one held offer on this plane: the
router answers busy (naming the frame, never routing it) a frame for a job
whose earlier frame another entry holds, offered and unanswered or running —
after control's offer bound dropped a frame, its slow accept and a fresh
accept elsewhere would run the job twice. Owner: core/execution/plane
(router `dispatch`).

A busy `job.offer_ack` names its cause when only an event can end it (CO-9,
2026-11-13): `cause: "lease_held"` with `retry_after_secs` when the slot's
preflight lease acquire was refused naming a live holder (the arbiter's
`busy` state or its `yielded` outcome; `LeaseOutcome.Held`), the hint being
the arbiter's own. Any other busy answer names no cause. Since 2026-12-10
(docs/FINDINGS-card-a-flip-wedge-20261210.md) the busy ack also carries the
arbiter's own words as `reason` — the refusal message (`LeaseOutcome.Reason`
from the lease answer's `reason`), so the queue's hold reads as WHY, not only
as a cause code. Inert without a cause; a control or execution from before it
ignores it. Owner: core/execution/slot (the ack),
core/execution/plane (the report).

Model lifecycle (owned by arbiter decisions, driven from cards.json + models.json):

```json
{"model_key":"<key>","phase":"starting|ready|stopped","ready":false,
 "drain_proven":false,"host_ram_admission":false,"reason":"<stops only>"}
```

- readiness is positive (a live, verified backend), never "started".
- reason (stops only) names the decision behind the stop: `arbiter_stop
  grant=<id> job=<id>` (an instructed flip), `switch_to=<model>` (a card
  swap), `restore_start_failed`, `restore_floor_unproven` (a release-side
  restore refused because the card's free VRAM is below its floor or
  unreadable: INV-arbiter-6 re-proved at the actuator, the restore stays owed),
  `plane_shutdown` (a host-RAM-excluded runtime only, INV-execution-5),
  `orphan_at_boot` (the same class, found at start). A stop that names nothing
  is a defect (2026-11-02: 23 unexplained stops in 31 min were the evidence
  gap this closes).
- drain_proven is the exact-card free-VRAM floor after stop (the child path);
  a unit-managed resident's drain reads proven on the unit's own positive
  stopped confirmation (inactive, no live main PID, cgroup drained — INV-
  execution-6's release measurement).
- host_ram_admission is true only when the current config places the model in the
  host-RAM exclusion class (the an excluded runtime-class profiles were its only members until
  their retirement of 2026-12-07 emptied the class).

Completion signal (INV-execution-11; rides the D15 job.result event as
sibling fields beside the retained payload):

```json
{"job_id":"...","payload":{"...retained result..."},
 "tool_followup":true,"executed_runtime":"model-coding"}
```

- The retained result field is named **`payload`**, matching `core/wire`
  (the typed stream both binaries share) and `shared/spec/job-result.json`.
  Earlier drafts of this document called it `result`; the tested wire name is
  authoritative and this document follows it.
- `tool_followup` is true only for an accepted, error-free, quiescent
  tool_calls completion (INV-execution-11); the queue starts the continuation
  burst on the first such completion (INV-queue-13).
- `executed_runtime` is the model_key of the backend that served the job —
  on a remote slot the identity its admission probe observed serving
  (INV-execution-8's served-identity clause: a model-d-loaded device-b reports `model-d`,
  never its declared anchor), and the telemetry record's `model` with it —
  the fourth member of the continuation identity; `tool_followup: true`
  without it is malformed at the wire boundary (INV-execution-11).
- The answer rule (2026-11-14, the completion path's own invariant; owner
  core/execution/slot `ParseCompletion`): a run is `done` only with an
  ANSWER — the backend ended the turn (a non-empty `finish_reason`, the
  backend's own: `stop`, `length`, `tool_calls`, …) AND the final message
  carries output (non-empty `content`, `reasoning_content` or `tool_calls`).
  Anything else is the named job.error `result_invalid:<detail>` ("…no finish
  reason…" / "…no answer…"), class transient, never a done receipt; the
  gateway's blocking surface answers it as the 502 `generation_failed`. A
  reasoning-only `length` turn IS an answer: the backend ended it at the
  caller's own token budget and says so — the caller acts on
  `finish_reason=length` (raise the budget or plan the turn), the plane
  never re-labels it. A cooperative cancel that cut the turn short keeps its
  typed cancelled outcome (D1). An in-band stream error (the backend's
  `data: {"error":…}` after its 200 — an excluded runtime's EngineDied/EngineSilent) is the
  run's failure with the backend's own message (INV-execution-15), never
  dropped so that the empty accumulation reads as a finished turn.
- `executed_entry` is the chain entry (card or remote slot id) whose slot
  actor ran the job — the device. The actor stamps its own entry (every job it
  runs runs there: a targeted offer for another entry is refused). The runtime
  key never names the device: one key can be served by more than one entry
  (INV-execution-8 — until 2026-11-24 the remote-device-b slot served the card-b-q4 binding; it now serves its declared `model-d` runtime, and the served-identity clause keeps a job that states another identity off it). Omitted
  by an actor that serves no named entry (SE-9).

Per-card isolation: a slot actor on card A holds nothing on card B. Owner:
core/execution/slot.

Process composition (the two binaries, D5):

- `mg3-control` = gateway + queue + arbiter + the D15 stream listener;
  `mg3-execution` = the serial slot actors + lifecycle
  (one actor per configured chain entry — `card-GPU-…` / `remote-<name>` —
  backend units load on demand and drain at the job boundary; models are never
  its children, INV-execution-5).
- Lease traffic rides the lease HTTP API: the acquire body is
  `wire.LeaseAcquire` — action, card, client, **priority**, ttl_secs, reason,
  min_vram_mb, owner_pid, active_job_id — where priority is the job's
  ADMITTED priority carried unchanged (INV-queue-4): the lease boundary
  validates 1–5 and never re-clamps, re-floors, defaults or re-ranks it (a
  body outside 1–5 is rejected, never repaired). Its disclosed `unit` is the
  runtime the job loads, the entry's own unit when the job names none
  (CO-18c, 2026-11-13: the arbiter decides on that runtime; until then only a
  runtime that needs a lease of its own was named, and a `card-a-q6` job was
  spared beside an excluded runtime as the lane's then-resident `card-a-q5`, retired 2026-11-24). One Go owner of the shape:
  lifecycle.LeaseClient marshals it, the gateway handler validates it.
- Profile truth rides the D15 stream: the execution plane reports its own
  readiness and its positively-verified loaded-profile set
  (`wire.ProfileState`; an unloaded entry is reported by omission) — the
  readiness fact the queue's named-model hold reads (INV-queue-14). Truth at
  boot is "nothing loaded"; profile state is never invented.
- Named-profile demand arrives as the typed `profile.demand` event (control →
  execution, DISCLOSED like runtime.wake; `wire.ProfileDemand`,
  shared/spec/job-profile-demand.json): one demand-only row per standing
  (source, entry, profile) demand — source `queue-demand` is the INV-queue-17
  publisher's named-model hold demand (published in the queue's priority
  order), source `operator-selection` is the operator's explicit selection
  (Queue.SelectProfile, highest intent) — and its release (profile null,
  naming the row's demand_id; the row's life is the job's wait). It is
  wake-class demand data and nothing else: it mints no authority, no lease,
  no hold and no routing change, it is routed only to the named entry's actor
  (the INV-execution-19 switch decision's input), and dispatch still requires
  the INV-queue-14 hold to clear on the EXACT reported profile.
- The wake demand arrives as the typed `runtime.wake` event (the entry to
  wake + the presented wake credential — deliberately NOT grant-family: it
  mints no start authority); the actor's authenticated `Wake` seam consumes
  it (INV-execution-10).
- The config-driven resident restart arrives as the typed `runtime.restart`
  event (the restart design note; `wire.RuntimeRestart`,
  core/wire/restartdemand.go): `{entry, unit, epoch}` — the names the
  CARD's configured resident (the registry's identity, INV-config-5), never a
  model: the verb restores the card's configured resident. The verb
  (`Manager.Restart`, core/execution/lifecycle/restart.go) drains at the job
  boundary under ONE host-lock acquisition and restores the SAME unit; the
  refusals come back as a correlated `restart.result` (`wire.RestartResult`:
  the same {entry, unit, epoch} plus ok, reason, detail — the SAME kind
  family as the Device-A lifecycle's, no spec mirror, the lifecycle family's
  rule). The named refusals: `restart_resident_mismatch` (the demand's unit
  is not the card's configured resident), `restart_unit_active` (a peer unit
  on the card is still active — the departure check reads active peer units),
  `restart_unit_failed` (the unit could not be stopped or started), and
  `switch_not_idle` past the drain bound (`restartDrainBound`, 200 s). The
  verb is NOT gated by the arbiter (the ruling); the arbiter is TOLD through
  its bounded restart window (docs/contracts/arbiter.md INV-arbiter-15) and
  never releases the interactive hold. The gateway's
  `POST /v1/runtime/restart` is the operator's sanctioned door
  (docs/contracts/gateway.md). Pinned by
  core/execution/lifecycle/restart_test.go (mutation-proven) and
  core/wire/streamclient_restart_test.go (the receive path).
- Runtime decisions ride the D15 stream the other way (control → execution):
  the arbiter's decision record (`runtime.grant`, the grant — see
  docs/contracts/arbiter.md "Runtime decision record") is the start authority
  the grant gate consumes before spawning a host-RAM-excluded resident
  (INV-execution-5/6); recording demand is never a grant.

The D15 stream's terminal/offer transition is serialized (INV-execution-1's
gateway half, D3/D5 — the 04:40 2026-12-13 incident, owner
core/control/gateway): a card's capacity is exposed only through the listener's
busy marks, so the gateway serializes each entry's final admission transition
under ONE per-entry transition lock. The terminal branch
(`stream_listener.go`'s `routeFrame` Result/Err) runs terminal-FIRST under that
lock — the queue's terminal write (the done/failed row, its turn-end anchor and
the protected coder's continuation claim, all inside the queue's termMu
section) lands BEFORE the busy mark clears and BEFORE the entry-free wake; the
old order (clear the mark first) exposed a free slot with no claim, and a
dispatch pass reading the seam's load in that window handed the continuation's
slot to a foreign job. The offer branch re-validates a generation stamp — the
entry's continuation-claim count — under the same transition lock before
`markEntryBusy`: the stamp is read UNDER the lock (the count the offer is
decided against — REWORK F1: the stamp read BEFORE the lock compared a
terminal landing mid-offer against the POST-terminal count, no change
detected, and the foreign frame went out for a slot whose coder just
terminalized); a changed count refuses THIS offer (the job stays queued) and
wakes the pump. The declared lock order (REWORK F1): the transition lock is
taken FIRST — before pendingMu, before entryMu, and never while either is
held; the queue's termMu is taken INSIDE it (transition → termMu → p.mu, never
the reverse); transport I/O (the offer frame's write, the ack wait) stays
OUTSIDE the lock. On restart and every execution-stream
reconnect the claim-reconciliation gate (`recovery.go`'s
`reconcileClaimsEntries` → `Queue.ReconcileClaims`) recreates the continuation
claims of the entries' durable terminal rows with the RECORDED deadline BEFORE
the entries reopen to dispatch — a foreign job offered before the gate would
read a free slot with the claim missing. Proof:
`core/control/gateway/xslot_transition_test.go` (both incident orders,
duplicate Result, late accept, restart reconcile, cancel/decline release, the
real-path no-deadlock and stamp-window regressions under `-race`).

## Provenance

Derived from the original's (`the pre-rewrite source/`) an internal design note (serial per-slot actors, job-
boundary-only expiry, native cancellation/quiescence, card-1 cache profile),
an internal design note (one ownership contract per card, Q6/Q4
lifecycle + drain), an internal design note (an excluded runtime host-RAM exclusion),
an internal design note (consumer-wait guard, quiescence receipts),
an internal design note (durable recovery, native ownership).
