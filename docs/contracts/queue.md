# Contract: Queue (`mg3-control`)

## Purpose

The queue is the durable, fair ordering of admitted work. It owns the job
lifecycle from prepared to terminal, with server-authoritative priority and a
bounded aging rule, one owner's table of per-band wait windows
(`queue.band_wait_secs`) that ordering, the hold gate
and the drain bound read, a hold taxonomy that separates unbounded correctness waits from
policy-bounded deferrals, durable SQLite persistence, and recovery that
re-derives state and fails loud on corruption. It decides what runs next and
owns no GPU; the arbiter owns the card lease. A persona card chain (INV-config-12;
cards + remote slots in declared order; remote tiers active only while their
config entry is enabled) is a queue dispatch concern.

## Invariants

> Operator ruling 2026-10-28 (an internal design note "admission-simplification
> packet"): scheduling is pure priority 1-5 plus bounded aging and one
> starvation bound — no job_class axis, no per-class priority floors, the
> purpose/class label routing and display only. INV-queue-3 is AMENDED
> (declared 1-5 honored exactly, absent -> the persona default; nothing else);
> INV-queue-11 (delegate cap + SubjectClass) and INV-queue-13 (bounded session
> continuation) are DELETED with their contract text.
> Operator ruling 2026-11-25:
> the one starvation bound and the 300 s aging interval became one table of
> per-band wait windows, W(1)..W(5) = 300/900/1800/3600/7200 s
> (`queue.band_wait_secs`); "pure priority plus bounded aging" is unchanged.
> The live table raised W(1) to 900 s on 2026-12-10 (`4fa38658`); the 300 s
> default stands only when the config carries no table.
> Operator directive 2026-12-14 (docs/an internal design note "The P0 root lane"):
> priority 0 is the operator's own interactive lane — the strongest band, never
> waiting; after his turn finishes the card stays warm 180 s for his follow-up
> (arbiter's root-lane hold, docs/design/GRACE.md §3.1). INV-queue-3 is AMENDED AGAIN
> (declared 0-5 honored exactly; declared 0 admitted only from a
> `root_lane_personas` persona, never a persona default); the band table gains
> the OPTIONAL key "0" (default 0 = never due; P0 is special-cased never due).

- INV-queue-1: Exactly one durable, queryable receipt exists per idempotency
  uid identity (uid ALONE — no subject, operator ruling 2026-10-28); a retry
  adopts, never mints a second job. A request without a uid has no durable
  identity and mints a fresh queued job (the job-id fragment is the sanctioned
  random suffix). Owner: core/control/queue.
- INV-queue-2: The job lifecycle is
  prepared → queued → running → done | error | cancelled; `prepared` is durable
  but never runnable until its release publishes it exactly once. A prepared
  payload may be replaced in place while the slot is non-runnable (the
  replacement never runs the job and never touches a released one). A prepared
  row that is abandoned or expires is compare-and-swapped to a marked terminal
  error (`prepared_abandoned:<reason>` / `prepared_expired`) with the reason
  recorded and the reserved payload dropped; it is never silently deleted.
  Owner: core/control/queue.
- INV-queue-2a (finished-state retention — the reference's lifecycle,
   keep-trim + 
  delete_terminal_payload): a terminal row (done | error | cancelled) drops
  its REQUEST PAYLOAD at the terminal write (the payload is dispatch-time
  work; a terminal row never dispatches — this is the unbounded growth that
  OOMed the host), keeps its result with the row, and the newest
  `retainFinishedRows` (1000 — the reference's
  DEFAULT_QUEUE_STATE_RETAIN_FINISHED) finished rows are retained; older
  finished rows age out (row and result together). Active rows
  (queued/running/prepared) are never touched and boundary ties are always
  kept, so a completion burst can never evict the receipt it just wrote. The
  durable receipt guarantee above holds WITHIN the retention window — the
  reference prunes finished state the same way. Owner:
  core/control/queue.
- INV-queue-3 (AMENDED by operator ruling 2026-10-28; AMENDED AGAIN 2026-12-14
  for the P0 root lane): priority is server-authoritative and label-blind. A
  declared override 0-5 is honored EXACTLY — nothing re-floors or caps it. No
  declaration takes the selected persona's `priority.default` from the config
  registry; a persona that declares none falls back to the ordinary default P3.
  There is no interactive mint, no P2 cap and no lane bounds: the ruling reads
  only the declaration and the persona default, never the purpose/job_class
  label. A declared value outside 0-5 is rejected at admission (the stable
  INV-gateway-7 rejection). THE P0 ROOT LANE (operator 2026-12-14): declared 0
  is the operator's own interactive lane — admitted ONLY from a root-lane
  persona (the queue block's `root_lane_personas` allowlist; live: ["root"]).
  The refusal of an unlisted persona's declared 0 is named and terminal (a
  stable AdmissionError, never a silent downgrade to 1); the same gate rules
  the prepared path. A persona default can NEVER be 0 (the ladder floors an
  absent/invalid default to P3). P0 never ages and is never due: it ranks first
  in dispatch order and dispatches at once (the band window arithmetic would
  make a zero window "always due" — the orderer special-cases it; INV-queue-5
  reads P0/P1 as never aging). A P0 queue-demand row publishes its priority
  fact as ABSENT on the ProfileDemand wire (omitempty drops 0; every consumer
  reads absent as 0 = strongest). Aging promotes at most one band, once the
  job has waited its band's window (+1 lifetime cap, INV-queue-5), never mints
  P1, and floors everything but P1 at P2 (INV-queue-5). Owner:
  core/control/queue.
- INV-queue-4: The card lease carries the admitted priority unchanged; neither
  the ordering nor the demand adapter promotes or demotes it independently.
  Owner: core/control/queue.
- INV-queue-5: Priority aging is bounded: a job ages when it is due — it has
  waited its band's window W(band) on its entry (INV-queue-6) — and then by
  at most ONE band of lifetime promotion (a +1 total cap — the promotion
  never repeats however long the wait), never a mint of P1, and a floor of
  P2. Until 2026-11-25 a job aged after a fixed 300 s whatever its band. Aging only reorders dispatch;
  the carried priority stays the admitted value (INV-queue-4). Same-second
  ties in the ordering key are broken by admission sequence (seq FIFO) —
  never by job id (2026-11-01 P0: a uid-derived id is a coin flip as a
  tiebreak and a contested pick must never be decided by one). Owner:
  core/control/queue.
  Amendment (2026-11-01, P0 0d — the +1 lifetime cap is RATIFIED by
  evidence, not merely kept): the old-system the original promotes one band per
  interval cumulatively, and this rule reads "at
  most +1 band" as a total cap; the divergence is deliberate. The evidence:
  (1) the measured lost-follow-up row pair tied at aged priority (the pair
  was queued 21s apart — 062.0 vs 083.0 — but no aging interval was crossed,
  so both formulas agree) and the cap is
  causally absent from that loss; (2) the capped formula grants min(bands,1)
  bands while cumulative grants bands, so cumulative is pointwise stronger
  for any aged competitor — every contested pick a within-grace continuation
  loses to an aged competitor under the cap it also loses under cumulative
  aging, and cumulative flips additional picks against the continuation
  (pinned by TestInv5AgingCapKeepsADueJobOneBand, until 2026-11-25
  TestInv5AgingCapLetsTheGraceDecide: removing the cap hands a long-due P5
  competitor the pick over a within-grace P3 continuation at the first key
  term; since aging and the due rank are one event, a due competitor tied
  at the aged band wins the due rank above the grace). Removing the cap would therefore make tool follow-ups
  lose MORE contested picks, directly fighting the P0 acceptance. The
  residual (an aged competitor outranks a within-grace continuation once it
  crosses one band) is the designed precedence — aged priority is the first
  term of the original's dispatch_group_rank and the canary grace is a
  tiebreak tier below it (pinned by TestInv5AgedBandOutranksGrace); it is
  identical under both formulas and no cap decision can change it.
- INV-queue-6 (rewritten 2026-11-25): The band wait
  windows are one table with one owner: config `queue.band_wait_secs`, read
  through `Registry.BandWaitSecs(band)` (defaults W(1..5) =
  300/900/1800/3600/7200 s; exactly the keys 1..5, each 60..86400, no
  disabled value; INV-config-2). The table carries ONE further OPTIONAL key
  "0" — the P0 root lane's window (operator 2026-12-14): absent, it reads 0;
  declared, it is 0..86400 like the rest. P0 is NEVER due regardless (the
  orderer special-cases band 0 in `dueLocked`: a zero window would make every
  P0 "due" by arithmetic; P0 dispatches at once, it never needs the due path),
  and P0 never ages (INV-queue-3 as amended). Aging (INV-queue-5), the due rank, the hold
  gate (INV-queue-7), the fallback gate and the elastic band
  (INV-queue-19), the offer's `starved` fact and the drain bound
  (INV-queue-24) all read that one table, or the windows are meaningless.
  A job's wait clock on an entry starts at its `queued_ts`, except when the
  job is FOREIGN there — its runtime there is non-empty, the entry's loaded
  runtime is non-empty and they differ — where it starts at the later of
  `queued_ts` and the moment the entry last switched away from the job's
  runtime (`lostAt`, in memory: after a control restart every clock starts
  at `queued_ts`). P1 is never foreign. A job is DUE on an entry once
  `now − wait start ≥ W(its band)`. A due job ages one band (INV-queue-5),
  ranks first inside its band (the due rank), ranks before the loaded
  runtime's work when it is foreign there (the foreign-due rank,
  INV-queue-23), is "starved" for every reader of that fact, and releases
  a policy hold only at the holder's band (INV-queue-7). Pinned by
  `core/control/queue/bandwindow_test.go` and `inv6_test.go`. Owner:
  core/control/queue.
- INV-queue-7: Holds split into correctness holds (unbounded, each with a named
  unblock condition) and policy holds (bounded by the held job's band window
  W(band), INV-queue-6); only correctness holds are never-yield. A due job
  releases a session hold
  (`canary_followup_deferred`, `residency_deferred` incl. the sole-P1 KV-hot
  rule, `runtime_group_deferred`) only for a job whose aged band is no weaker
  than the holder's band (the canary's band, the incumbent's priority, the
  batch's band); a weaker due job waits until the hold ends by its own
  rule (operator 2026-11-14, ruling B11 in: "a starved job takes a card
  at the holder's job boundary only at the same priority, and without back
  and forth"; live 2026-11-17 12:18:10 a starved P4 for card-a-q6 took the card-1
  at the ESC of his live P1 chain, `starved_band_test.go`). An unknown holder
  band (the residency feed's priority 0) releases as before. The offer carries the starved fact
  (`job.dispatched` `starved`, CO-63d 2026-11-13; since 2026-11-25 it means
  due) so the execution slot's park holds yield at the same window. The P1 render
  model group is the exception: while a warm P1 render is eligible on that
  card, a competing P1 render can break the group after 15 minutes from
  enqueue (or W(1) if configured higher). An exhausted group does not hold
  the card. This does not alter P1 LLM precedence or any band's due clock.
  Owner: core/control/queue.
- INV-queue-8: Reservation backoff is exponential, capped, reset on progress,
  and sleeps only after the refused item's claim is returned; a refused loop
  makes at most one attempt per cap seconds. A busy answer whose cause the
  seam holds (`queue.EntryHold`, CO-9 2026-11-13: the arbiter named a holder
  of the card; the remote endpoint does not answer) is paced by that hold, not
  the ladder: when every entry the walk offered now holds the job, no cooldown
  is armed, and the hold lifts — waking the pumps — at the event that ends
  the cause (a hold on the card ending, a report that the remote answers) or
  at the arbiter's own retry hint. Owner: core/control/queue.
- INV-queue-9: Recovery is strict: a missing or corrupt queued row fails loud,
  execution identity is re-derived, and the payload is de-duplicated against the
  live heap before replay. A running row is terminalized only on positive proof
  that no live execution process can finish it: at control boot, a positive
  release with no result is `execution_lost_result` and a row accepted before
  the oldest live `mg3-execution` process started is `worker_restarted`; the
  restart rule alone is re-applied at every execution-stream handshake, so an
  execution restart after a control restart leaves no row running for good.
  The row's `started_ts` is the time of its accept, to the sub-second, read
  when the accept is written (2026-12-01: it was the whole second in which
  the offer was sent, so a job the current process accepted in its first
  second, or from an offer in flight across the restart, read as accepted
  before that process and was failed at the next handshake).
  Unknown evidence clears nothing. Owner: core/control/queue (the disposition:
  core/control/gateway/recovery.go).
- INV-queue-10: A consumer must not block on its own queue; the guard runs
  before submitting or polling and prevents a lease renewal from waiting on a
  queued prerequisite. Owner: core/execution/lifecycle.
- INV-queue-11: DELETED by operator ruling 2026-10-28 (the per-slot delegate
  cap and the SubjectClass axis died with the job_class axis; the
  `subject_class` store column is dropped in queue store schema v6). Nothing
  caps delegate concurrency anymore: pure priority orders the work.
- INV-queue-12: Store/heap lock ordering: the dispatch-heap (liveness) read
  completes in one acquisition before the store write lock is taken; the
  store receives a plain membership test, never a callback that re-takes the
  heap lock. An unreadable heap reads every row live (fail-closed): nothing
  is released and the slot stays fenced. Owner: core/control/queue.
- INV-queue-13: DELETED by operator ruling 2026-10-28 (bounded session
  continuation / D18 continuation identity — dead code: jobs never carried
  job_class "coding"). The `queue.continuation` config block (INV-config-11)
  and the continuation engine are gone; the durable tool_followup /
  executed_runtime columns remain as row audit data and nothing keys on them.
- INV-queue-14: Named-model hold: a job that names a model waits in a
  correctness hold (`named_model_not_loaded`) for exactly that profile and is
  never dispatched-then-failed at preflight. Owner: core/control/queue.
  Amendment (2026-10-30, the cold-card deadlock): "waits for exactly that
  profile" means the job can ACTUALLY RUN it on some chain entry. A registry
  card entry whose serve set (resident + swappable peers —
  config.Card.ServeSet, the ONE definition the execution actor's RuntimeSet
  gate shares) contains the named model releases the hold immediately: the
  actor's EnsureRuntime materializes or swaps to exactly that profile at
  admission (bounded; a failed ensure answers busy and the job stays queued —
  the never-dispatched-then-failed promise is the actor's). Every other entry
  keeps the original loaded-ness rule (a remote device's switch is not
  admission's to command); a name no entry can serve stays held (fail-closed).
  Rationale: holding on loaded-ness alone deadlocked cold cards — the only
  local load trigger is admission itself (the demand/switch machinery covers
  remote entries only), so a dead or unloaded backend held every named job
  forever. The hold is JOB-level and never decides which ENTRY may run the
  profile (a card's serve set releases it for the whole chain): the offer
  carries the job's `named_model` and the entry's admission holds the run to
  it (docs/contracts/execution.md INV-execution-8 served-identity clause,
  2026-11-25) — an entry serving another profile answers busy and the walk
  moves on or the job stays queued (the 2026-11-24 persona-n job, released here
  by the local card-2's serve set, ran on device-b's model-d,). Pinned by TestINVqueue14ServeSetReleaseDispatchesCold,
  TestINVqueue14UnserveableNameStaysHeld and the gateway ingress rows
  (TestNamedModelIngressRegisteredServeSetDispatchesCold).
- INV-queue-15: Chain-eligibility dispatch: a job dispatches only to an entry
  of its persona's card_chain — the first free entry in declared order at
  dispatch time. With no free entry the job stays admitted and queued in rank
  order; it is never failed, never terminally held, never dispatched outside
  its chain, and becomes dispatchable when any chain entry frees. No
  head-of-line blocking: when a card frees, the highest-rank waiting job
  eligible for that card dispatches. The chain is eligibility and preference
  only: it never affects rank, priority floors, aging or the band windows
  (pure priority). A `card@model` pin (INV-config-12) never changes the walk:
  a pinned entry is eligible on the same terms as any entry, whatever its card
  holds now, exactly as for a persona bound to a model that is not loaded (the
  swap is execution's, the grant the arbiter's). The pin is that entry's
  runtime wherever the queue names a job's runtime: the grouping identity
  on each entry (INV-queue-23) and the demand unit on each entry. The walk
  also skips, for one pass, a later entry where the job would swap out a
  runtime that still has queued work of its band (INV-queue-23's
  `runtime_group_deferred`): eligibility for this pass, never rank. A job is
  offered by one lane at a time: the lane claims its pick, then reads the row,
  and a row that is no longer queued is offered nowhere (2026-11-12, CO-17: a
  stale pick offered a running job to its second entry). An entry the seam
  holds for the job's priority (`EntryHeld`, CO-9) reads not free exactly
  like a busy one: availability, never rank — the job keeps its place, age
  and due rank and may take a later entry. So does an entry the
  accept-then-fail breaker demotes for the job's runtime (INV-queue-25).
  Fit (operator 2026-12-01 "skip if doesn't fit"; 24 h before it, remote-device-b's
  32k window served 74 persona-m-mind jobs of up to ~180k-token prompts and
  answered one): an entry is offered a job only if `prompt_estimate +
  output_reserve <= context(entry)`; a non-fitting entry is skipped like a
  busy one and, when it is the only free entry left, the job waits
  `context_fit_deferred` (correctness class). `prompt_estimate` is
  `wire.EstimatePromptTokens` (the one estimator INV-execution-15's check
  reads), computed once at admission and stored on the row
  (`prompt_estimate`, store schema v11); `output_reserve` is the request's
  declared `max_completion_tokens`/`max_tokens` (`max_output_tokens`), else
  the MAX `job_telemetry.generated_tokens` over the persona's completion
  history window (the done rows the duration windows read,
  `CompletionHistoryWindow`), else 0 — with no history the fit is prompt-only.
  `context(entry)`: a card runs the job's runtime there (the named model,
  the `card@model` pin, the persona's binding) at that model's registry
  `context`; a job that runs whatever is loaded reads the loaded model, else
  the resident; a remote slot serves the job's named profile when the slot
  registers it, else the profile it reports loaded, else its declared one
  (`context_tokens`). For a model-backed route, choose the persona's explicit
  `max_context` first, or the model's `default_route_context` when the persona
  omits it. Clamp the chosen ceiling to the model context, including when
  the explicit ceiling equals the model context. A row without an estimate (before v11, or an
  unreadable payload) and an entry whose context is unknown are never gated.
  The prompt is a hard bound, the reserve a measured preference: when
  prompt + reserve fits no entry even at the chain's largest context (one
  runaway completion in the history can set that reserve), the reserve
  yields and the job goes ONLY to an entry serving that largest context. A
  job whose PROMPT alone exceeds every entry's largest context (the fixed
  runtime's, else the max over the card's serve set / the slot's profiles)
  never waits: the pass fails it at once with
  `context_length_exceeded:<estimate, largest context, reserve>` and logs
  `dispatch_fit_fail`. Pinned by core/control/queue/fit_test.go.
  Amendment (2026-12-13, D47, the 04:40 incident): the capacity decision is
  ONE — `queue.go hasSlot`: a job may take a generation slot on an entry
  when the entry's live load PLUS each unexpired per-conversation
  continuation claim not already held by its own attempt (the claim's own
  attempt is never counted twice: the claim's `boundTo` occupying the
  entry, or the candidate's own unbound return) stays under the entry's
  registry `max_concurrent_jobs`. The decision reads the same way on BOTH
  gates — the busy clause and the free branch of `entryHasRoom`, and both
  branches of `capacityRoom` — so the two gates can never disagree (the
  2026-12-07 "the gate held jobs without logging why" class, the
  invisible-claim half): a physically idle entry with eight claims has
  zero capacity for a foreign ninth session, while the claim's own
  continuation is admitted (`0 + claims < cap`). The claim is the SLOT
  half of the tool-gap grace; its TOKENS stay charged by `reservedFor`
  (the KV reservation, unchanged). Knob `Options.P1Claims` (wired under
  `MG3_P1_TURNS`); the zero value keeps the old `load < cap` arithmetic
  byte-identical. Pinned by xslot_grace_test.go (the incident's RED/GREEN:
  the knob-off sub-test reproduces the 04:40 order — the freed slot goes
  to a foreign job before the continuation exists).
  Owner: core/control/queue.
- INV-queue-16: Turnaround estimator (D20, advisory): one estimator module
  owns free-time prediction and publishes windows — `card_free_window(card)`
  (when the card becomes claimable-free: physical free plus the cooloff /
  flip-hysteresis / deferred-restore remainders the arbiter seam reports) and
  `effective_start_window(job)` (across the job's persona card chain, over the
  jobs ranked ahead within a configurable horizon, default top-3; beyond the
  horizon the latest bound is unknown). Outputs are WINDOWS, never points; a
  second predictor exists nowhere. Inputs: the INV-execution-13 telemetry
  store (the authoritative rate source), live queue rank, live running jobs,
  and read-only arbiter/execution state seams. Startup cost is bimodal (warm /
  parked / cold cross-model), a waiting job's KV class is INFERRED (default
  cold, and cold on an entry that reports another runtime loaded than the
  job's own there; the UI must show inference as inference), and live facts (warm-batch
  peers counted once, band-window aging) are read each tick and never
  extrapolated. The tool-gap-grace fact slot stays on the seam but reports
  unknown in this deployment (the continuation engine is deleted). The estimator
  is ADVISORY ONLY: it never decides rank, priority floors, hold release, or
  eligibility (pure priority, proven by mutation test), and it never owns or
  extends lease, canary-window, or grace state. Prediction failure fails open:
  missing data widens the window or reports unknown, and dispatch continues
  exactly per INV-queue-15. Owner: core/control/queue.
- INV-queue-17: Named-profile demand publication: the queue publishes each
  entry's standing named-model hold demand AND its `current`-persona pin
  demand to the execution plane as the demand-only `profile.demand` wire
  event (Wire/state below; core/wire/profiledemand.go) — one row per
  (entry, profile) pair that a waiting job demands for a REGISTERED REMOTE
  PROFILE of that entry (INV-config-8 `profiles`; exact registry membership
  — a demand for an unregistered name is not this feed's row). Two demand
  sources feed one pair table: (a) a named-model hold (INV-queue-14) — the
  job's exact `NamedModel`; and (b) a pin (INV-config-12 `card@model`,
  2026-12-09) — a `current` persona (names no model) whose chain entry PINS a
  registered profile of a remote-slot entry that is not loaded now demands
  that pin, so the queue can switch a remote slot's profile by itself (the
  work/review lanes pin `remote-device-a@<profile>` and run `current`); a bare
  entry (no pin) demands nothing — it runs whatever the entry holds
  (ModelCurrent). Both release (`profile: null`, naming the row by its
  `demand_id`) the moment the demand stops standing: the row's life is the
  job's wait — no demand history survives a job leaving the queue. The queue
  publishes its demand in the admitted priority order, band 1 first, ties by
  the longer wait then the admission sequence (INV-queue-4: the admitted
  priority is carried unchanged — as the row's priority fact and the
  publication order — and never reclassified by the demand publisher), and
  two jobs demanding the same pair are one row, headed by its strongest-band
  job. The operator's explicit
  selection rides the same event (`source: operator-selection`); identities
  are opaque data (INV-config-5) and the publisher never interprets or
  special-cases profile names. Demand is data, never authority (the
  INV-execution-6 demand-ledger discipline): the event mints no hold, no
  routing and no switch — the named entry's own actor runs the switch policy
  (INV-execution-14), and dispatch still requires the INV-queue-14 hold to
  clear on the EXACT reported profile. A queue-demand row carries `preempt`
  (2026-11-25): true when a job of the pair
  outweighs the entry's loaded runtime's queued work — its aged band there
  is strictly stronger than the strongest aged band of that work, or it is
  foreign there and due (INV-queue-6) — and false when the loaded runtime
  has no queued work (the execution side's `demand_preemption_seconds` and
  idle grace decide, as before); a change of `preempt` re-publishes the row.
  The entry's actor reads it as the queue's verdict (INV-execution-18) and
  still switches only between jobs. Pinned by `TestProfileDemandPreempts`.
  Owner: core/control/queue.
- INV-queue-18: Doomed-source circuit breaker: one submitter source — the
  (subject, job_class, persona) identity the durable row already carries —
  whose run outcomes are a consecutive run of hard measured-capacity refusals
  (the typed `context_length_exceeded` job.error terminal,
  INV-execution-15's hard class) has its queued and newly admitted jobs held
  (`source_budget_exhausted`, correctness class — INV-queue-7) until the
  EXPLICIT release (ReleaseSource / ReleaseAllSources) or the safety-net
  cooldown (queue.source_breaker_hold_seconds, default 86400; <= 0 =
  explicit-release-only). The streak counts consecutive hard refusals
  (queue.source_breaker_consecutive, default 5): any other run outcome (a
  done completion, a cancelled terminal, a non-hard error terminal) resets it
  — a mixed success/failure (flapping) source never trips — and the trip is
  independent of the streak (resetting the streak never clears a hold).
  Exactly one structured evidence line per trip
  (`source_breaker held source=… hard_context_refusals=N hold=… release=…`;
  a source already tripped never re-logs). The hold is enforced in selectNext
  (skipped, never refused at admission — the INV-queue-14 discipline) and
  never reorders peers; the breaker state is in-memory (a restart clears it),
  never durable policy. A fit-skip (INV-queue-15's fit clause) is not a run
  outcome and never counts; the queue's own prompt failure of a job whose
  prompt exceeds every entry is the typed hard refusal and counts like the execution
  side's. Owner: core/control/queue.
  Decision (2026-11-12, CO-16 / AU-9 item 5): `job_class` stays in the
  breaker key. It is identity data, not a scheduling axis (the no-job-class
  rule, core/control/queue/PLAN.md): dropping it would put a doomed summarizer
  and a healthy chat of the same subject and persona under one breaker.
- INV-queue-19: Sub-P1 fallback gate (the INV-queue-15 walk): a sub-P1 job —
  the ADMITTED priority (INV-queue-4), never a client body field — never
  dispatches to a chain entry that is busy executing or carries queued P1
  demand: the walk takes the next chain entry, or the job waits (never
  failed, never terminally held). Queued P1 demand for an entry = a queued
  job with admitted priority 1 whose declared chain includes the entry (it
  may run there); a prepared P1 is not queued demand and a running P1 is the
  entry's busy state. A P1 job held for its named model is demand too: its
  lane is kept for the moment the profile loads. Two P1 jobs are not demand,
  because they cannot come to run (2026-12-01: a P1 naming a model nothing
  served kept a P3 job off an idle card for its 30-minute window): one held
  by its source's breaker (INV-queue-18), and one held for a named model on
  an entry the registry says can never serve it — a card without the model
  in its serve set, a remote slot that neither declares nor registers that
  profile. An entry the registry does not describe keeps its demand. P1 candidates are exempt (P1 fallback demand is itself
  the demand); when an entry is idle with no P1 demand, background work may
  use it. The busy half is the seam's EntryFree (INV-queue-15's offer-level
  truth); the demand half is one durable-heap peek per dispatch pass. Ordering guarantee: a queued P1 job
  always dispatches before any queued sub-P1 job onto a shared entry. Owner:
  core/control/queue.
  Amendment (2026-10-30, the starvation valve): this gate is a POLICY hold
  and INV-queue-7 bounds policy holds by the held job's band window. A sub-P1
  job that is due (INV-queue-6: its band's window, read through the same
  bandWaitSource as dispatch ordering; until 2026-11-25 the single 1800 s
  bound) dispatches DESPITE standing P1 demand — the window is the one
  starvation valve and the ordering guarantee above is the normal case. Without the yield, constant P1 traffic
  starved every sub-P1 job indefinitely (live: 52-minute P2 waits behind one
  queued P1's chain-wide demand) and INV-queue-6's bound "was meaningless".
  Amendment (2026-11-10, band 5 is elastic): a job below band 5, P1
  included, never takes a chain entry that comes after an entry busy with
  band-5 work; it waits for that entry or an earlier one. Band-5 work fills
  idle entries and never changes where higher work runs. The occupant is the
  dispatch seam's own local truth (`EntryOccupant.EntryJob`, the stream
  listener's busy mark) and its band is this queue's stored admitted
  priority; an unknown occupant holds nothing. Bounded by the same band
  window as the gate above. Why: a Device-A kept busy at band 5 would
  otherwise drop every chain that runs the Device-A then device-b onto device-b's 4B.
  Evidence: `tests/contracts/queue/elastic_band_test.go`.
  Pinned by TestFallbackGateYieldsAtTheStarvationBound.
  Amendment (2026-12-10, the demand due-bound — D40, operator 2026-12-10
  report: two unrunnable `device-a-model-fast` P1 jobs held the `remote-device-a`
  lane's demand 38 minutes and every sub-P1 job whose chain started
  `remote-device-a` was `p1_demand_deferred` for the duration): a named-held P1's
  lane reservation stops at its OWN band window. The demand exists to reserve
  the lane for the moment the named model loads; once the named-held P1 has
  waited its full W(1) window without running, the reservation is worth
  less than the sub-P1 work it starves, so `p1LaneDemand` skips it on an
  entry once the job is DUE there — `q.order.due(j, entry, nowF)`, the same
  starvation bound (INV-queue-6) the gate's own valve honors. A RUNNABLE
  (non-named-held) P1 is never bounded here: it dispatches promptly and its
  demand is short-lived by design (invariant 1 — a dispatchable remote job
  still drives the existing deferral semantics). Pinned by
  `TestNamedHeldP1DemandStopsAtItsBandWindow` (the named-held P1's demand
  stops at W(1); a P3 on the same lane dispatches past it; the contrast at
  t0+100 s holds it; a runnable P1's demand stands past W(1)) — mutation-
  proven: removing the due-skip fails it.
- INV-queue-20: The job.result handler honors the typed terminal status: a
  result carrying `status:"cancelled"` (wire.ResultStatusCancelled) lands as
  the cancelled terminal — never `done` — written exactly once (the
  readyStates CAS; a re-delivery or any late terminal write answers the adopt
  signal ErrStateMismatch with the row as it stands and never rewrites it). The cancelled-payload
  rule (D1's INV-execution-2/3 amendment) holds — a cancelled result may
  carry no retained payload and one that carries one retains it — and the
  telemetry row is still recorded (the generation ran and its numbers are
  real observations). Owner: core/control/queue.
- INV-queue-21: Session-lock release (a constraint on any future lock): mg3
  has no per-session dispatch lock and needs none — one session's jobs are
  serialized by the client's own turn and the canary rules, and nothing
  observed needs a lock (decision 2026-11-12, CO-16; the never-produced
  `session_dependency` hold and its pin were deleted with it). Should a lock
  ever be built, it releases UNCONDITIONALLY at attempt end (finally
  semantics — every terminal outcome releases it), and quiescence gates OTHER
  recovery, never the lock release. A conditional release (the mg3
  ghost-lock bug: a release conditioned on clean quiescence leaked locks and
  blocked conversations for hours/days) is forbidden: the release path has no
  failure mode and no condition. Owner: core/control/queue.
- INV-queue-22: Priority HOLDS ground, not just races (2026-11-01, operator
  rule — the sole-P1 KV-hot rule): priority ordering alone only decided
  CONTENDED picks ("when your job was queued against a persona-p job, your P1 won
  every time") — but during a session's turn gaps (tool time, decode,
  thinking) it had nothing queued, so a queued P3 faced an empty queue, ran,
  and displaced its KV. The grace that should have held the ground had three
  holes: the canary windows die at 7/7s (ruling 2026-11-24; 12/30s before —
  the measured gaps ran 12-100s), the
  residency cost defer guarded contended picks only, and it protected only
  big MEASURED contexts. The rule: while a sole P1 chain is LIVE on an entry
  (its latest job activity within residencyChainIdleWindow = 300s — the old
  system's P1 warm-hold grace, tuned down from 900s the same day,
), foreign LOWER-priority waiters hold
  REGARDLESS of measured cost: a lone P1 keeps its KV hot its entire run.
  SCOPE (operator clarification): strictly lower-priority — parent↔child and
  any two-P1 flow contest under the 7/7s canary machinery (ruling 2026-11-24;
  12/30s before); this 300s hold
  can never delay a P1 waiter. BYPASS (operator ruling 2026-12-06): the
  documented same-model free-slot principle (2026-12-05: live load under
  `max_concurrent_jobs`, SAME-model occupant, the KV budget holds — the
  busy-but-capable branch of `entryHasRoom`) also releases this hold, and ONLY
  where a P1 chain IS present: `residencyDeferred`/`p1ChainHeldOn` take the
  pass's `capacityRoom` predicate and the sole-P1 branch returns `!bypass`. A
  same-model joiner runs in its own engine slot and cannot displace the chain's
  KV; a different-model waiter, a full entry, an over-budget join or no P1 at
  all keeps the hold exactly as before (the measured starvation: a P3 256K coder
  held ~2h behind a live P1 512K coder with two slots free, job 63fd8cc7,
  2026-12-06; PLAN D28). The free-slot proof covers the
  IDLE-but-loaded entry too (PLAN D44, 2026-12-11): `capacityRoom` also proves
  parallel capacity on a FREE entry of a concurrent model whose reported runtime
  EQUALS the candidate's runtime with `budgetRoom` holding — an idle entry of a
  multi-slot model has every slot free, so the serialization holds must not treat
  it as single-slot (the 2026-12-11 multi-slot stall: a model-q4 card-1 entry with
  three free slots held a ready P1 job behind a silent owner's tool gap). A
  serial model, a full entry, an over-budget join or a different model keeps the
  holds exactly as before. That machinery holds the turn gap itself
  (2026-11-17, operator: "I just started a 2nd opencode session on q5 while
  one is running and it is FIFO ... there was zero hold, it just takes
  turns"): while an entry's canary window is live, a job of another session
  whose aged priority is no better than the canary's band waits
  (`canary_followup_deferred`), whether or not the canary's follow-up is
  queued yet. The canary's band is the best aged priority of its queued rows,
  else the admitted priority of its last accepted job. With a chain walk the
  hold is the canary's entry only: the job may take another entry of its
  chain. A job with no session is foreign to every conversation (only the
  coder sends one; minds, background work and producers do not): in the gap
  it waits when its aged priority is STRICTLY weaker than the canary's band
  (2026-11-17: ten times in one afternoon such a job started on the card-1
  0.1-1.4s after a P1 coder turn ended and the next turn waited 36-234s),
  and at the canary's own band it waits only behind the canary's queued work.
  In the window this also covers another runtime's band-1 coder turn
  (INV-queue-23's 15s rank), which therefore waits out the 7s turn-end
  window of a no-worse canary (ruling 2026-11-24; 30s before). The lapse needs no event: the pump's fallback
  poll (`core/cmd/mg3-control/wiring.go` `streamPoll`, 250ms) re-runs the pass.
  Pinned by `canary_gap_hold_test.go`.
  INTERACTIVE-ONLY (O33, operator 2026-11-26):
  this hold belongs to an interactive workstream (a P1 chain is his coding
  session) and the batch-release ruling keeps it. What the ruling changes is
  the warm holds a BATCH job's end used to earn (the flip cool-off, the
  managed idle-flip window, the restore grace, the flip hold): a batch job
  whose model has no queued work leaves the card to the best waiter at once
  (the per-card batch-leaver mark), or at most `batch_gap_secs` against a
  strictly weaker waiter when its caller said `more: true`. The hold's scope
  was also refined to the entry on 2026-11-26 (`store.sessionActivityOn`,
  `6e296509`): a chain live on one entry does not hold the other.
  The canary is a CONVERSATION (2026-11-17, operator: "if it is loading and
  unloading kv to and from ram for every turn flip flopping between parent
  and child this is trash so fix the damn grace period"): `native_session`
  when present, else `session_id`; its family is `session_id` (opencode's
  fork root, shared by a parent and its subagents; the root conversation's
  `native_session` is the `session_id`). An accept or turn end by another
  conversation of the canary's family moves the window to it; another
  family's never touches a live window. Inside the family a non-canary
  conversation waits in the live window like another family's job only
  while it is in a tool loop on the entry: an accepted job there inside
  residencyChainIdleWindow AND a last turn there that ended in a tool
  follow-up (a done terminal with `tool_followup`; a cancelled terminal,
  ESC included, is no follow-up). A new subagent, or one that returned its
  answer or was cancelled and is started again (the local preset reuses
  subagents by session), goes at once; so does the root conversation (a
  parent never waits for its own subagents). The 300s rule
  above and the residency cost rule stay keyed by family. Pinned by
  `canary_family_test.go`. Releases: the chain idles
  past the window, the waiter is P1, it is the chain's own work, or a waiter
  of the chain's band is due (its band's window, INV-queue-6; B11,
  INV-queue-7: a weaker due waiter goes when the chain idles). With a
  chain walk the hold is the chain's entry only: the waiter may take another
  free entry of its chain. The 7/7/15 values are frozen (ruling 2026-11-24; 12/30/15 before — the
  fourth, the 30s cross-runtime window, was removed by INV-queue-23).
  Pinned by TestP1ChainHoldKeepsSoleP1KVHot. Owner: core/control/queue.
  With bounded local P1 turns enabled (`MG3_P1_TURNS=1`), the confirmed
  tool-follow-up window is 20 seconds from the terminal inference result;
  ordinary endings keep 7 seconds. A follow-up queued within that window
  retains the original turn start even if its offer is accepted later.
  Amendment (2026-12-06, operator: "why is it picking it OVER instead of
  assigning in parallel"): the rotation never holds a job the pass's capacity
  proof marks concurrent (spare concurrency + KV budget room beside the live
  occupants): such a job can dispatch in parallel independently of the turn
  winner. An idle entry selects its first job through turn ordering even when
  its model supports concurrency. Genuinely contending jobs keep the
  continue/tool_gap/rotate rules. Pinned by the P1 dispatch and turn tests.
  Amendment (2026-12-06, operator: "a 512k p1 is always higher prio than 256k
  p1 and coder is always higher p than anything"; "Make the existing P1 grace
  reserve one slot and the turn owner's KV budget between tool calls"): within
  a band the P1 pick is ranked by (coder, context) BEFORE age — a coder
  conversation's work outranks a sessionless job and a larger effective context
  ceiling outranks a smaller one; age breaks ties within a rank. A sessionless
  or sub-P1 accept never wipes a live coder turn's owner and reservation. While
  the protected coder's tool-gap grace is live, its next generation's context
  charge is reserved in the KV budget so a parallel join cannot fill the room
  the follow-up needs; the reservation is released when the grace lapses without
  a follow-up or the fairness rule hands off the turn. On the card-1 a 512K coder
  leaves room for one 256K QC job; a second QC job waits during grace. Pinned by
  p1_coder_grace_test.go (each mutation-proven: removing the ranking, the
  reservation, or the turn-ownership preservation fails its test).
  See `core/control/queue/PLAN.md` for the five-minute cap and timing fields.
  Amendment (2026-12-06, operator: "exclude external from taking more than one
  slot when coders are queued to take the slots"; "within prio1 — for
  concurrency on model-q4 ONLY — we have internal prios: Coder 512K > coder 256k >
  other non coder, like a Prio 1.1 1.2 1.3"): the within-P1 concurrency rank.
  On a CONCURRENT entry (a model with `max_concurrent_jobs > 1`; a serial
  model's busy entry is refused at the capacity floor before the budget gate,
  so the scope is structural), a NON-CODER (a persona without the `llm.coding`
  capability — External QC, chat, batch) may take AT MOST ONE SLOT when any coder
  is QUEUED on the entry (`hasQueuedCoders`, `budgetRoom`, `queue.go`). The cap
  counts the entry's RUNNING non-coders: a non-coder join is refused when one
  already occupies a slot AND coders are queued. Two 256K coders (512K) leave
  exactly 256K — one External slot — so the 3rd lane runs (2 coders + 1 External =
  768K, the full budget); a SECOND External is refused. A coder is never gated by
  the cap (it is the protected room), and a conversation is never gated by its
  own queued coder (the self-block rule). The trigger reads the queued set
  through the generation-cached `store.listQueued` and fails open on an
  unreadable store (a store failure is not a reason to block a join, the
  INV-queue-19 pattern). `budgetRoom` is a `Queue` method the dispatch walk and
  the canary gate both call, so they can never disagree.
  Observability (operator 2026-12-06: "that doesnt log if and WHY it got waited
  or cannot on demand for debugging"): the budget/capacity gate's refusals NAME
  themselves. `budgetRoom` records its refusal reason (`concurrency_rank_deferred`
  for the cap, `context_budget_exceeded` for a plain budget overrun) in a
  pass-local map; the dispatch walk's eligibility reads it and writes it into
  the pass's hold record, so the `dispatch_hold` evidence line carries
  `reason=<name>` and the on-demand `WaitHolds()` read returns the same. Before
  the fix the gate held a job with no recorded reason (every flag false, no WHY).
  Pinned by p1_concurrency_rank_test.go (each mutation-proven: removing the cap
  flips the refuse-tests; removing the coder guards flips the coder-exemption
  test; removing the naming wiring flips the observability test).
  Amendment (2026-11-12, CO-7 — the anchors of those windows): an entry's
  canary is the conversation (above) whose job it ACCEPTED (a pick whose offer was refused
  or answered busy never ran and anchors nothing) — the entry that took the
  job: a job that fell through its chain leaves its window on the entry it
  ran on, where its KV is, and the rank and the cooldown exemption find a
  conversation's canary on any entry of the job's chain (2026-12-01: the
  window stood on the job's first entry) — and every terminal of a run
  (a done result whatever its tool_followup flag, the actor's typed cancelled
  result, an ESC cancel, and an ERROR terminal — `Queue.Fail`, amended
  2026-12-10 D43 the 17:15 incident: EVERY terminal clears the entry's P1
  live mark, not only done/cancelled — `Queue.Fail` now wraps its error CAS
  in `termMu` and calls `recordTurnEnd`, the same seam `CompleteWith`/
  `markCancel`/`cancelWithResult` use, so an error terminal that left the mark
  (a P1 run's `result_invalid` through `Fail`) can no longer hold the entry's
  cross-runtime P1 hold for the full 1 h prune; `recordTurnEnd` no-ops for a
  job that never ran) anchors its session's turn end in the same dispatch
  critical section as the terminal write. tool_followup stays an audit
  column. Pinned by turnend_anchor_test.go and p1failterminal_test.go.
  Amendment (2026-12-09, operator: "chooseP1's rotate path is complete trash.
  It needs to differentiate what is same model different slot and what is
  different model/runtime"; "cross runtime grace needs to be long enough to
  justify a full model reload"): the P1 rotation's cross-runtime reload-cost
  grace. `chooseP1` now takes the entry's reload cost (the LARGER of the
  entry's MEASURED median switch time from the switch log and the
  `p1CrossRuntimeReloadSecs = 45` absent-cost floor — `reloadCostGrace`;
  : the card's `flip_cooloff_secs` is NO LONGER a
  term of this grace — it remains the arbiter's own per-card flip cool-off,
  untouched; the floor is 45 on the operator's 2026-12-11 ruling over the
  measured switch evidence (every card-1 runtime's median 0.57-0.58 s, max 1.1 s;
  the card-2 reads its measured 53-64 s medians above the floor), read per entry by `p1Turns.crossReady`, wired only for local
  cards: `reg.Card(entry)`). While
  the protected incumbent was recently active on its runtime (a live turn, or
  a turn ended within that cost), a queued P1 job for a DIFFERENT runtime does
  not rotate over it: the `p1_turn_plan` decision is `reason=cross_ready`
  (empty winner) and the job's hold is named `runtime_group_deferred` (it is a
  different-runtime job, the existing vocabulary). Same-runtime work and a
  concurrent (same-model free-slot) job are never held by it — no reload to
  pay. The incumbent's OWN follow-up keeps `continue` (the grace bars the
  flip, not the owner's work). D38 (2026-12-09): the due branch reads the same
  hold, so a candidate that has waited its band window for a DIFFERENT runtime
  still waits for the entry to go quiet past the reload cost (it flips the
  moment it goes quiet — its due rank in the general path then gives it the
  card, worst case its aging to W(2)=900 s); a due candidate for the SAME
  runtime wins at its window exactly as before (no reload to pay). An
  entry with no reload cost (a remote slot, a hand-built orderer: `crossReady`
  nil) reads exactly the pre-grace rotate path. Multi-slot (2026-12-09,
  operator: "the same model bypass, different-model prio as long as any slot
  has P1 active"): the grace reads the entry's P1 activity ACROSS ALL ITS
  SLOTS — `p1Turns.entryState`, recorded by `noteP1Activity` at every P1
  accept and cleared at every P1 terminal (keyed by job id; pruned at the 1 h
  bound) — because the rotation's single tracked owner is replaced when
  another conversation takes a multi-slot entry and would drop a peer slot's
  live generation (the flip-flop shape the operator named); the tracked owner
  stays the rotation's pick, the entry's activity is the cross-hold. The cost
  is a per-card measured fact (the switch log records the real median; the
  absent-cost floor is the 60 s constant). Pinned by
  `TestP1CrossRuntimeRotationWaitsTheReloadCost` (the state-based table: warm
  held, cold rotated, the DUE branch honors the hold — a due cross-runtime job
  over a warm incumbent holds `cross_ready`, a due same-runtime job wins at
  its window, a due cross-runtime job over a cold incumbent rotates; a no-cost
  entry rotates freely), `TestP1CrossRuntimeHeldIsRuntimeRelative` (live is the hottest,
  same-runtime never held, cold lapse, an empty entry holds nothing) and
  `TestP1MultiSlotActivityStandsAgainstAFlip` (non-vacuous: the tracked owner's
  record is replaced and the peer slot's live turn and its more-recent end must
  still stand against a different-model flip) and
  `TestReloadCostGraceIsTheMeasuredCostFlooredAtSixty` (the cost reader:
  median 0 -> 60 (absent-cost floor), 9.4 -> 60 (below the floor raised to
  it), 62.2 -> 62.2 and 212 -> 212 (above the floor used)). Owner:
  core/control/queue. See `docs/design/P1_TURN_MODEL.md` §6.2
  (the timing ruleset by same-slot / same-runtime / cross-runtime) and §6.3
  (the cross-slot vs cross-runtime audit).
  Amendment (2026-12-11, operator ruling:
  "if fairness drains queue, it probably should not hold the card for grace
  afterwards and just give it the fuck back" + "It should batch whatever
  fairness things it wants to run and then immediately release"): the
  fairness-driven batch release. When the walk's fairness pick — a job
  admitted under reason=`due`/`family`, or `rotate` OVER an incumbent —
  completes, the entry reads QUIET-PAST-GRACE at that instant: `p1Turns`
  stamps `batchCompleted[entry]` at the pick-carrying job's end, and three
  readers stand down for the entry's tail — planP1 reads the cross-ready
  reload-cost grace as 0, the batch's own turn-end anchor retires (the
  completion stamped end() at its own completion, so its anchor IS a
  post-completion grace), and the residency defer's cost reader fails open.
  The post-completion grace/residency hold is ZERO; the next candidate
  (same OR different runtime) is offerable on the pass right after the last
  completion. A bare first-candidate arrival (the entry taking its FIRST
  work) is NOT a fairness pick: its completion keeps its grace exactly as
  before (the keep-ahead law). A NATURAL turn end (no fairness pick) never
  stamps — its grace stands (the amendment above, untouched). A NEWER
  pick-less accept retires the mark; a batch's own peers never do (the batch
  is a unit). NEVER touched: the live-mark cross-hold (a still-LIVE
  generation is never interrupted), W(1), the live-mark prune, the owner's
  gap grace. Pinned by batchrelease_test.go (four tests, mutation-proven:
  each of the three release readers disabled turns its test red, the guards
  stay green). Owner: core/control/queue.
  Amendment (2026-12-12, review 2026-12-11 blocker 3, 
  L314): the live-mark cross-hold is read BEFORE the post-completion time
  window, so a fairness-driven batch completion (which zeroes the entry's
  cross grace) never disables it. `crossRuntimeHeld` checks the runtime-
  relative gates, then `st.live`, THEN the zero-grace short-circuit: a
  different-runtime flip is held at ANY grace — zero included — while the
  loaded runtime has ANY slot with a P1 turn generating, and only the
  post-completion TIME window (lastActive within the grace) stands down at
  zero grace. Before this the zero-grace short-circuit ran first and a
  foreign due waiter could flip an entry whose sibling was still live (the
  review's `winner="due-flip" reason="due"` with the sibling live). The
  batch release still stands through a batch's own peers (a unit) and fires
  after the LAST fairness terminal. Pinned by
  TestP1CrossRuntimeHeldHoldsALiveSiblingAtZeroGrace (unit) and
  TestFairnessCompletionDoesNotDisableTheLiveSiblingHold /
  TestFairnessBatchReleasesAfterTheLastTerminalBothOrders (end-to-end, both
  completion orders). Owner: core/control/queue.
  Amendment (2026-12-12, review 2026-12-12 rework, blocker 3 parts 2/3):
  the fairness pick is PROMOTED AT THE ACCEPT and the release fires only when
  the LAST relevant active member is gone. The plan's walk records its pick on
  `pendingPick` (notePick), NOT on `fairnessPick`: a pick whose offer never
  succeeded (the entry was busy, the job declined, cancelled-before-accept, or
  superseded) is retired by the next plan pass that does not carry it and never
  stamps the release (the review's "record the choice when the offer actually
  succeeds" — `p1.accept` is the authoritative accept, markRunning funnels
  through it, AdoptLateAccept included, and promotes the accepting job's own
  pending pick; notePick on an ALREADY-live job — the D45 tests' construction —
  stamps immediately, preserving the notePick-after-markRunning contract).
  The completion path's release is GATED by the last member: a promoted-pick
  completion whose entry still reads live (a batch peer's mark survives this
  job's removal) PARKS the stamp on `pendingRelease` — it never stands over a
  live generation (part 1's live hold untouched) — and the LAST live member's
  end consumes it (`batchCompleted[entry]`); when the entry already reads
  not-live the stamp fires directly. A NATURAL turn end (no promoted pick)
  never stamps — its grace stands exactly as before (L315) — and retires any
  parked release (the drain is over); a pick-less accept on the entry retires
  the mark and the parked stamp (the freshness rule extends). Pinned by
  p1sibling_test.go: TestFairnessPickDoesNotStandOverADeclinedOffer (the
  declined offer never stamps), TestFairnessTerminalHoldsWhileASiblingIsLive
  (the last-member gate, both completion orders),
  TestNaturalTerminalBoundedByTheGraceFloor (a natural terminal keeps its own
  grace — the review's "max(45 s, entry median)" floor) and
  TestRemoteSlotReaderReadsZeroOffTheCard (remote slots read no reload grace).
  Owner: core/control/queue.
  Amendment (2026-12-12, the cross-runtime wait window — D46, operator
  ratification ~21:25: "a cross-runtime P1 challenger may take the card from
  same-priority running work only when the incumbent's cross-runtime grace has
  expired OR the challenger has waited its band window (W(1)) — whichever comes
  first"): the cross-runtime hold is ONE composed predicate in
  `crossRuntimeHeld` — `held(c) = graceTerm(c) && (st.live || !waited(c))`.
  The band window W(1) (the registry's band table through the queue's
  `bandWaitSource`, INV-queue-6; P1 is never foreign so `queued_ts` is the wait
  clock) is a RELEASE of the grace term, NEVER a new hold: a challenger that has
  waited its window flips over a still-warm, NON-LIVE incumbent (the 21:17
  starvation fix — a waited challenger no longer starves until the entry goes
  quiet); a fresh challenger flips when the entry goes quiet past the reload
  cost (the grace release, "whichever comes first"). A live generation is held
  at ANY grace and ANY wait (no mid-generation interrupt — the ratified rule's
  releases govern a QUIET incumbent). Same-runtime work is never held (the
  model bypass); a no-cost entry (remote slot, hand-built orderer) keeps the
  pre-grace rotate path; a candidate that cannot prove its wait (`queued <= 0`)
  is never window-released (a missing clock is never due). The grace reads its
  NATURAL value — `reloadCostGrace`'s `max(measured median, 45 s floor)`.
  BUG 2 (the 20:31 incident): the fairness batch release NO LONGER zeroes the
  grace for a freshly-arrived cross-runtime challenger (the release was ruled
  for jobs that fairness-ended — waited their window; the window clause
  releases them). BUG 3: the `concurrent` flag means "a same-runtime parallel
  join" — stamped only for a candidate whose runtime on the entry is the loaded
  one (the planP1 stamp), and the choices override clears a hold only for a
  same-runtime concurrent candidate (the offer site); a forced-flag
  cross-runtime candidate is still gated by the composed hold (the due/family
  backstop). The D38 supersession: a due cross-runtime job flips at W(1) over a
  warm, non-live incumbent. The `cross_ready` trace gains the held
  challenger's wait (`queue_wait_s`) and window-release second
  (`window_release_s`) — no new reason, no new hold name (the row hold stays
  `runtime_group_deferred`). Pinned by `crosswindow_test.go` (INV-W1..W8 unit
  pins, each mutation-checked against its named mutation) + the end-to-end
  `batchrelease_test.go` pins (TestBatchReleaseKeepsTheFloorForAFreshChallenger,
  TestBatchReleaseOffersAWaitedChallenger) + the amended
  TestP1CrossRuntimeRotationWaitsTheReloadCost (the D38 supersession) +
  TestGateRefusesARedQueuePackage (the deploy gate). Owner: core/control/queue.
- INV-queue-23: Order inside a band (operator ruling 2026-11-11: "do some
  sort of batching for everything, for excluded-runtime jobs and external jobs regardless
  of prio. Make this on the queue side"; same priority, arrivals an excluded runtime,
  an excluded runtime, External, an excluded runtime, External, an excluded runtime: "STILL NO FIFO - always group the
  loaded model of same prio"; "We NEVER wanna have FIFO causing ABABABAB
  queue processing"). Inside a band the loaded runtime's work goes first;
  FIFO decides only among work for the same runtime. The wait of a job for
  another runtime has its own clock since 2026-11-25 (
  R3-R5, superseding "never by a clock of its own"): the wait clock of
  INV-queue-6, which starts at the switch away from the job's runtime when
  that is later than its `queued_ts`. The loaded runtime's work goes first
  until a foreign job is due or the batch runs dry; after a switch the
  losing runtime's queued jobs are foreign with a fresh clock, so the new
  runtime gets up to W(band) before they take the entry back: batches
  alternate, they never ping-pong job by job. The dispatch key, in order
 : aged band → due rank → foreign-due rank → KV class →
  canary keep-ahead → the loaded runtime's work → displacement cost →
  queued time → admission sequence. A stronger band always goes first, a
  due job goes first in its band, and a due job for another runtime goes
  before the loaded runtime's due work — even against a warm KV or a live
  canary of its own band (P1 is never foreign, so the P1 rules are
  untouched).
  The loaded runtime is the one reported loaded on the job's slot, its
  first chain entry, read for that entry alone (INV-queue-14's readiness
  seam, `ProfileReadiness.EntryProfile`); an entry that reports nothing is
  nothing loaded, whatever a later entry holds, and with nothing loaded the
  tier is neutral. A job is the loaded runtime's work when its runtime on
  that entry (its named model, else the entry's `card@model` pin, else its
  persona's binding) is the loaded one, or when it has none: a `current`
  binding runs whatever the entry holds and never switches it.
  The one exception is a band-1 coder turn, a job that carries a
  conversation session (`queue.Job.CoderTurn`, the definition the arbiter's
  same-priority grace reads through `SetCoderTurnReporter`): for another
  runtime it ranks with the loaded runtime's work once 15s have passed since
  the runtime switch or the canary's last turn end ("same prio e.g. P1 to p1
  just has a smaller grace"; "coder p1 can interrupt a batch"). A band-1 job
  without a session waits like any other band. The coder's other
  protections are untouched: the 7s canary keep-ahead, the 7s turn-end
  grace (ruling 2026-11-24; 12/30s before), the `canary_followup_deferred` and `residency_deferred` holds and
  INV-queue-22.
  This replaces the 30s window after which any cross-runtime job fell back
  to FIFO: with two runtimes' work in one band that allowed a model swap
  every 30s, each a model load and a cold prefill.
  Limits. The tier is a rank among jobs that can dispatch now and holds
  nothing: when no work for the loaded runtime is queued at a job boundary,
  another runtime's job of that band dispatches, and whether the slot's park
  admits it is the execution plane's rule (`core/execution/slot`: work
  of the same or a stronger band joins a parked lease). The rank reads the
  first chain entry only (INV-queue-15: the chain never enters the rank);
  on a later entry the chain walk keeps the rule instead. For one pass the
  walk skips an entry where the job would switch the runtime while that
  entry's loaded runtime has queued work of the job's aged band or
  stronger (only work that could dispatch on that entry this pass counts —
  work in a correctness hold, in its refusal cooldown or held by the deploy
  drain does not, and neither does work the pass's own
  availability test bars from the entry or whose runtime the entry breaker
  demoted there, INV-queue-25, 2026-12-01; a `current` job is nobody's batch); the
  job keeps its place and its age, may take another entry, and goes once
  that work is gone, when its aged band on that entry is stronger than all
  of it, once due on that entry if its aged band is that work's (B11), or
  as a band-1 coder turn past
  its 15s window on that entry. A job the walk keeps off every free entry
  this way is the `runtime_group_deferred` policy hold, logged as
  `runtime_group_deferred=true` on its `dispatch_hold` line
  (`core/control/queue/entrygate.go`). The KV class and the canary keep-ahead rank above it, so a job
  for another runtime inside its session's live canary window still goes
  first. The KV class cannot lift such a job: a job whose runtime on an
  entry is not the one reported loaded there reads cold on it
  (INV-queue-16's inference), so after an external grant and a restore of
  the resident the runtime that served last no longer reads `parked`.
  Pinned by `core/control/queue/runtime_group_test.go`: his example in
  every band with either runtime loaded, a late arrival, a stronger band, a
  starved job, an aged job, a `current` job, the two band-1 rows and the
  restore; and by `runtime_entry_test.go`: the per-entry read and the
  pinned-chain fall-through (held behind the batch, then after it, a
  stronger band, a due job, a band-1 coder turn, a batch in a
  correctness hold, the walk taking a later entry, the named hold,
  `TestFallThroughIsNotDeferredForAHeldBatch`); and by `bandwindow_test.go`:
  the windows at P2 and P3 behind a serial batch, a stronger band, batches
  alternating without ping-pong, a dry batch, aging at the window, the B11
  release and a restart forgetting `lostAt`. Owner: core/control/queue.
  Amendment (2026-12-10, the mid-sequence liveness guard — D41, operator
  2026-12-10 rule: "a conversation is live while its turns/tool-rounds keep
  arriving within a bounded window; other same-runtime conversations can't
  take the card mid-sequence"; live incident 15:44–15:47 on
  card-GPU-11111111, runtime card-1-model-q: a root conversation's job took the
  card mid-a-subagent-sequence via the family branch inside the subagent's
  pending 20 s tool gap, and the subagent's tool loop then ping-ponged the
  card for 8 rounds): the P1 rotation reads the entry's tracked owner's
  MID-SEQUENCE state. `p1Turns` records per (entry, conversation) liveness —
  `inProg` (generating turns), `toolEnd` (last tool-followup turn end),
  `lastAccept` (the freshness anchor) — pruned at the same 1 h bound as the
  other maps. While the tracked owner conversation is LIVE (a turn still
  generating, or a pending tool round within the entry's liveness bound — the
  card's `abandoned_idle_secs`, 420 on both live cards, `p1SeqLiveFallbackSecs`
  fallback; a remote slot reads 0, the guard is off), an ESTABLISHED other
  candidate (its conversation HAS an accept on the entry within the 300 s
  residency window) does not take the entry: the decision is `reason=tool_gap`
  (empty winner, the entry waits the owner's live sequence). A FRESH candidate
  — a conversation with no accept on the entry within the residency window,
  the spawn case — still starts. The family branch's exemption lifts for an
  established candidate too while the owner is live. The fairness ceiling and
  the owner's own-job paths are untouched: the DUE branch runs before the
  guard (a peer that has waited its band window takes the entry), and the
  owner's own follow-up keeps `continue`. The `p1_turn_plan` trace names the
  liveness bound it waits (`grace_s` = the bound) when the decision is
  `tool_gap` over a live owner. Pinned by `p1turn_liveness_test.go`
  (`TestP1MidSequenceLivenessHoldsAnEstablishedPeer`; the releases — quiet
  past the bound, genuinely idle (non-tool end), the owner's own job, the
  spawn exemption, a live generation; the due ceiling; the per-conversation
  prune) — mutation-proven: removing the guard flips the held/rotate pair.
  Amendment (2026-12-10 20:25, commit `87c4ec81` — the 20:08–20:12 idle
  incident): the pending-tool-round protection CAPS at `p1SeqHoldSecs`
  (60 s), not the full `abandoned_idle_secs` (420). D37's measured
  tool-round distribution (n=6178: p95 22 s, p95 tool 12 s) makes a round
  arriving within a minute the tail; a round not arriving within a minute is
  the conversation gone. `seqLive` caps the bound (`bound > p1SeqHoldSecs`
  → `p1SeqHoldSecs`); a generating turn (`inProg`) still holds live at any
  age — the cap governs only the silent tool-end window. The due branch and
  the 7/20 s tool-gap grace stand above the cap; the trace names the capped
  grace (`grace_s=60`) on a mid-sequence hold. Pinned by
  `TestP1MidSequenceLivenessReleases`' silent-tool-end release case
  (mutation-proven: removing the cap re-holds the entry past 60 s).
- INV-queue-24: The deploy's holds (operator 2026-11-25; amended 2026-11-28
  and 2026-12-01). A core restart kills every running job
  (`worker_restarted`), so a deploy waits for running work and holds new
  work meanwhile. Two holds exist.
  The freeze (the default deploy, PLAN D23; `Queue.FreezeForDeploy`,
  `POST /v1/queue/drain` with `freeze_all`): no new offer at any priority,
  band 1 included, queued rows kept, work in progress finishes. It is
  written to the state directory, so a restarted control reads it back and
  keeps it through the restart and the verification; it is cleared by its
  own reason (`DELETE /v1/queue/drain?reason=`), a clear without a reason is
  the operator's release, and it ends by itself at its deadline, at most 31
  minutes from the call. It is not a policy hold: no band window opens it.
  A freeze under another reason, or a drain while a freeze stands, is
  refused (`drain_freeze_active`); so is a clear that names another reason.
  The drain (the explicit legacy `mgctl deploy --band 2-5`; operator
  2026-11-25, "yes": `mgctl deploy` makes its own gap; that morning's deploy
  waited 10 h for one): while it stands (`Queue.Drain(until, reason)`, the
  gateway's `POST /v1/queue/drain`), every queued job below band 1 waits in
  the `maintenance_hold` policy hold: nothing new starts at P2-P5, a running
  job is never interrupted (his rule 1), and band 1 (a person waiting now)
  dispatches as ever. The drain ends at its release, at its deadline, or
  with the control process (it lives in memory: the deploy's own restart
  ends it). A drain needs a reason and a deadline in the future and within
  the shortest window of the bands it holds, min W(2..5) (P2's 15 min with
  the defaults; the refusal names that window) (`drain_reason_missing`,
  `drain_until_not_future`, `drain_past_starvation_bound` — the code name
  is kept for the wire); a later drain replaces the standing one and keeps
  its start, so a deployer moving its deadline does not restart the hold's
  age. Each held job is released at its own band's window whatever the
  deadline (INV-queue-7). Pinned by `drain_test.go` (P3 held and P1
  dispatched under a drain, release, deadline, refusals,
  `TestDrainDeadlineIsBoundedByTheP2Window`,
  `TestAReplacedDrainKeepsItsStart`), `deploy_freeze_test.go` and
  `tests/contracts/gateway/queue_drain_test.go`. Owner: core/control/queue.
- INV-queue-25: Accept-then-fail entry demotion (R6, 
  2026-11-24; the card-1 OOM window: 13 jobs were each accepted by a backend
  that had died and failed three minutes later, and every next job walked
  onto it again — the walk advanced at offer time only). A `run_failed`
  terminal (`wire.CodeRunFailed`, INV-execution-15's transient class) of a
  job an entry ACCEPTED counts on (that entry, the job's runtime there —
  the walk's own runtime read, so one dead backend never demotes the card's
  other runtimes). Nothing else counts, decided by the typed code alone,
  never the message: a cancel, `context_length_exceeded`,
  `dispatch_payload_too_large`, `result_invalid`, the job wall-clock bound,
  `worker_restarted` / `execution_lost_result`, and any failure of a job no
  entry accepted leave the key untouched. A done terminal on the key resets
  it. `queue.entry_breaker_consecutive` (default 3) consecutive counts
  DEMOTE the key: the walk reads it not eligible for that runtime, like a
  busy entry (INV-queue-15) — the job takes its next chain entry or, with
  none, stays queued (never failed). The demotion the row sees: a job whose
  every eligible entry is demoted reads `hold=entry_breaker_held` with the
  demoted entry, runtime and the release condition beside it
  (`entry=<e> runtime=<r> release=served_or_lapse` — the `dispatch_hold`
  line and the on-demand `WaitHolds()` read;
  the row's "make the dispatch hold visible to queued callers"). One backend
  interruption counts ONCE (the 2026-12-06 Model-B restart: three live
  generations died, three `run_failed` terminals landed seconds apart, and
  the breaker demoted the card THREE times for ONE restart): once the key's
  demotion stands, every terminal strictly inside `burstCollapseWindow`
  (60 s, a named const — the terminal storm's measured shape, not a config
  knob) is ABORBED into the in-progress interruption — the streak is not
  incremented (it reads the threshold, never 3×) and no notice fires; the
  interruption is already counted. A COMMON IDENTIFIED incident counts once
  INDEPENDENTLY of timestamps: the execution owner's interruption identity
  (the arbiter stop-grant ID, carried on the terminal as `wire.Err.IncidentID`,
  additive and opaque) is tracked per key (`lastIncident`), and a terminal
  whose id EQUALS the key's last counted id is ABORBED regardless of when it
  lands — no 60 s window, no demotion gate: the id IS the proof it is the same
  event (one arbiter-stop killing three jobs at 0/2/4 s at threshold three is
  ONE count, never three). A terminal with a NEW id, or NO id, counts normally:
  the unknown-cause class keeps per-attempt counting plus the 60 s
  post-demotion absorb above (the timestamp fallback stands for the class the
  review says to retain per-attempt). `recordServed` clears the incident
  identity with the streak (a served terminal starts the count over — a later
  terminal of the same id counts fresh). The window never silences a failure on a
  key whose demotion has not landed: the consecutive-run contract (three
  accept-then-fail runs demote) and the row's own class — three SEPARATED
  independent failures (each > the window after the previous) — both count
  every terminal until the key falls. The demotion ends at the first done terminal on
  the key or when `queue.entry_breaker_hold_seconds` (default 300, strictly
  positive) lapse; a lapse is half-open — the streak stays one short, so one
  probe that fails again demotes for another hold and one that serves
  clears it. In-memory (a restart clears it). Evidence: one
  `entry_breaker demoted entry=… runtime=… consecutive_run_failed=N
  release=served_or_after_s=S` line per demotion, `entry_breaker half_open`
  at a lapse, `entry_breaker cleared … event=served`
  (`core/control/queue/entrybreaker.go`). Pinned by
  `tests/contracts/queue/entrybreaker_test.go` and the incident-identity
  matrix `core/control/queue/entrybreaker_incident_test.go` (one identified
  incident across three jobs counts once; three independent incidents at an
  identical instant each count, empty ids keep per-attempt; separated
  unknown-cause failures still trip; a served terminal resets the streak and
  clears the identity; a half-open probe re-demotes). Owner: core/control/queue.
- INV-queue-26: Render jobs are queue rows (, §5 Packet
  C; operator 2026-11-25, rulings 2, 3 and 6, "P1 LLM always beats External").
  A render executor (cards.json `render.executors`, Registry.RenderExecutor:
  its cards and its capacity) registers each render job at `POST
  /v1/render/jobs` (`Queue.AdmitRender`; gateway.md "Render surface"). Checks
  in order, each a 400 with its upstream_code: `render_executor_unknown`,
  `render_ref_invalid`, `render_priority_invalid` (1..5, required),
  `render_model_invalid`, `render_media_invalid`, `render_cards_invalid`
  (1..N distinct cards of the executor), `render_resources_invalid`,
  `render_label_invalid` (workflow/subject); then 503 `render_capacity` when
  the executor's non-terminal rows reach its capacity (the LLM `Capacity`
  does not count render rows, and render rows do not count against it).
  IDENTITY: `job_id = "render-v1-" + hex(sha256(executor + "\x00" +
  external_ref))`, one row per (executor, external_ref) (the store's unique
  index, schema v8). Re-registering a ref answers a non-terminal row as it
  stands, never a duplicate; a QUEUED row takes a changed priority and keeps
  its `queued_ts`; any other changed field is 409 `render_ref_conflict`; a
  terminal row is 409 `render_ref_finished` (a re-run uses a new ref); a
  re-registration is never capacity-refused. ROW: `kind = 'render'`, the
  executor as its persona (the `role` column), its subject, capability
  `render.<media>`, its declared cards as its chain (`chain_json`, in its
  order), `render_model`, `media`, `workflow`, `min_vram_mb`,
  `host_ram_bytes`. Per function one branch each: `chainFor` reads its cards,
  `runtimeOn` is `render:<model>` on every entry (render models batch by the
  band windows like LLM runtimes, R5), it has no session (no canary, no
  residency of its own), its KV rank is the default class, it names no model,
  the source breaker skips it, the entry breaker (INV-queue-25) counts it,
  and its demand is no queue wait claim (the lane's claim is its demand).
  ONE ORDERING, TWO OFFER CHANNELS: render and LLM jobs are ranked together
  by `preferredOver` with one tier added right after the aged band,
  `renderP1Rank` (1 for a render job whose aged band is 1): at P1 every LLM
  job goes before a render job, below P1 the kind never matters. A render job
  is offered only through a seam that is both an EntryAdmit and a
  `RenderAdmit` (`RenderEntryFree(entry, executor, priority)`,
  `OfferRender(entry, d)`), with the same fallback and elastic gates, walking
  its cards in its order (Refused walks on: it cannot fit there); without the
  render channel it waits, held `executor_absent`, and never reaches the LLM
  channel or a card it did not declare; a render job whose cards are all
  unavailable is skipped like a busy-chain job, never head-of-line. STALL: a
  running render job whose executor sent no progress for its card's
  `heartbeat_timeout_secs` fails `render_stalled` and its card is freed
  (the render lane's sweeper; no run-time cap, his "no caps"). at
  a render job's finish `Queue.NextFor(entry)` (a pure read: the job the
  ordering would dispatch there now, holds applied, the entry's busy state
  ignored) decides — a render job of the same executor parks the lease for
  the card's `managed_idle_flip_secs`, anything else releases it at once.
  A render row is never boot-recovered or reconciled as an execution job
  (its executor runs it); the lane rebuilds it from the running rows and the
  arbiter's `render:<job_id>` leases. Pinned by
  `tests/contracts/queue/render_admit_test.go`,
  `tests/contracts/queue/render_dispatch_test.go`,
  `core/control/queue/render_store_test.go`,
  `core/control/gateway/render_lane_test.go` and
  `tests/contracts/gateway/render_routes_test.go`. Owner: core/control/queue
  (the lane: core/control/gateway).
- INV-queue-27: Work conservation is measured (and §7
  Packet E; operator 2026-11-25, ruling 5: "I never want to see something
  get stuck that could run because it is idle"). No entry stays free while an eligible,
  un-held job waits: every hold that can keep a job off a free entry is
  bounded (INV-queue-7), and the queue measures what is left. At the end of
  every `Dispatch` pass, whichever lane ran it and after its own offer, a
  chain entry e is IDLE WITH WORK while its offer channel is free for some
  queued job j whose chain contains e (LLM: `EntryFree(e)` and not
  `EntryHeld(e, j.Priority)`; render: `RenderEntryFree(e, j.Executor,
  j.Priority)`, INV-queue-26; a (entry, runtime) the INV-queue-25 breaker
  demoted is not free for j, the walk reads it busy) and j is in no
  correctness hold (`named_model_not_loaded`, `source_budget_exhausted`) and
  not held by the deploy drain (`maintenance_hold`, INV-queue-24: a
  deliberate, bounded wait; operator 2026-11-25, "it should be able to see a
  drain"). A
  spell starts at the first such pass and ends at the first pass where it no
  longer holds (an accept makes e busy and ends it). It names the best such
  job by the dispatch order and that job's hold in the same pass (its
  `WaitHold` reason, or `none`: nothing in the queue's vocabulary explains
  the wait, a scheduler defect). `Queue.IdleWithWork()` answers the standing
  spells. Config `queue.idle_with_work_alarm_secs` (default 120, 30..3600)
  is the alarm, above the short holds that can keep a job off a free
  entry (canary 7 s, `crossModelP1Grace` 15 s, park grace 30 s, residency
  at most 30 s). The holds bounded by the job's band window
  (`runtime_group_deferred`, `p1_demand_deferred`, `elastic_deferred`) can
  outlast it: their spell reaches the alarm and its line names the hold,
  which is the queue working as ruled; only `none` over the alarm is a
  defect. A P1 cool-off lease holds the card and never counts. While
  a spell is over the alarm the queue logs `entry_idle_with_work entry=…
  secs=… job=… priority=… hold=…` once a minute; the gateway serves the
  spells, the switch log and the band waits at `GET /v1/queue/metrics`
  (gateway.md "Queue metrics read"), the sentinel's `queue_idle` source
  raises `entry_idle_with_work`, and the wall stands a row. The switch log
  (`switchlog.go`) is fed by `observeRank` over every entry the registry
  declares, once per pass, and by the accept path: per switch the change
  away, the load and the first accept (`switch_secs`, first accept minus the
  change away; on a local card the accept the load is for until the load; a
  first job queued after the load ends the switch at the load). At the first
  pass after local midnight the queue logs `queue_daily day=… switches=…
  switch_secs=… over_window=… idle_with_work_secs=… stalled=…`. Spells and
  switches live in memory (a control restart starts them fresh); no rule
  reads them (R7). Pinned by `idlework_test.go` (a free entry with eligible
  work, a held entry, a correctness hold, the hold named, the alarm line
  once a minute) and `metrics_test.go` (switch times, band waits, load
  medians, the daily line), and `tests/contracts/gateway/queue_metrics_test.go`
  (`TestMetricsShape` against `shared/spec/job-queue-metrics.json`). Owner:
  core/control/queue.
- INV-queue-28: A persona declaring `llm.coding` serves OpenCode coder
  sessions; a job that names such a persona but carries NO session identity
  (no `session_id` and no `native_session`) is a script or subagent riding
  the coder persona and is refused at `Queue.Admit` with a named admission
  error (field `session`, gateway upstream_code `session_required`) pointing
  at the `general` persona — the sanctioned home for sessionless jobs,
  registered without `llm.coding`. The gate runs BEFORE the uid-adopt path
  (an idempotent identity never changes, so the refusal is stable across
  retries) and is terminal (non-retryable): scripts/testing name `general`,
  coders carry a session. The `Prepare`/`PreparedFacts` path is NOT gated:
  its session fact is payload-derived and mutable, and a prepared row's
  classification follows its facts. The
  discriminator is the session identity alone — the SAME persona WITH a
  session (either field) is admitted untouched, so the coder path and every
  dispatch hold that keys on `session_id` (canary, residency, canary_rank)
  are unchanged. Root cause fixed (operator 2026-12-07, the external
  incident): sessionless P5 research jobs under the 512K coder persona
  charged the coders' context budget (kv_budget_tokens 768000) past the
  ceiling and refused the operator's coders with `context_budget_exceeded`.
  Pinned by `sessionless_coding_gate_test.go` (three discriminating cases,
  mutation-proved) and `tests/contracts/gateway/gateway7_test.go`
  (`TestINV7SessionRequiredUpstreamCode`: the wire shape — 409
  `admission_failed` / `session_required` sessionless, 202 sessioned).
  Owner: core/control/queue.
- INV-queue-29: `Queue.FailRunning(jobID, entry, code, message)` terminalizes
  ONLY a row that is STILL RUNNING on exactly `entry` (review
  2026-12-11 blocker 2,). Its CAS is scoped
  `status='running' AND executed_entry=?` — NOT `Fail`'s `readyStates`
  (queued/running/prepared) — so a queued or prepared row (a later accept
  whose running CAS has not landed), a terminal row, or a row running on
  ANOTHER entry is left untouched and reported as `ErrStateMismatch` (the
  caller keeps its busy mark for a retryable reconcile, never a silent loss).
  This is the attempt-scoped terminalize the slot-idle reconcile (gateway's
  `reconcileSlotIdle`, docs/contracts/execution.md) uses: an idle report can
  release ONLY the one attempt that departed, never the entry's whole current
  set. The terminal bookkeeping mirrors `Fail` exactly (the turn-end anchor,
  the entry breaker, the entry-outcome count, the heap removal, the terminal
  notify): this is a terminal error like any other, scoped to the one
  still-running row of the one entry. A transient store error (not a state
  mismatch) is reported as-is so the caller retries. Pinned by
  `failrunning_test.go` (a queued row is refused with `ErrStateMismatch`; a
  still-running row on the entry terminalizes; mutation to unscoped
  `readyStates` → RED) and the gateway's
  `tests/contracts/gateway/slot_idle_attempt_scoped_test.go` (six acceptance
  orderings). Owner: core/control/queue.

- INV-queue-30: A launch-phase expiry of an ADMITTED job re-queues, it does not
  terminalize. The plane's demand-start
  readiness wait is bounded by a per-model ceiling (INV-execution-23); when the
  backend was LAUNCHED by the job's own grant and is not ready by that ceiling,
  the plane answers the typed `launch_budget_exceeded` (`wire.CodeLaunchBudgetExceeded`,
  distinct from the mid-run `wire.CodeRunFailed`). The gateway routes that code
  to `Queue.RequeueLaunch(jobID, entry)`, which CAS-flips the STILL-RUNNING row
  on exactly `entry` back to `queued` — PRESERVING its `queued_ts` (INV-queue-5's
  age source: the row keeps its place) and clearing `started_ts`/`executed_entry`
  (the run ended; the next accept re-stamps them via `markRunning`) — then
  `recordTurnEndOn` (keyed on the ATTEMPT'S ORIGINAL entry: the cleared
  `executed_entry` must not leave a stale P1 live mark that holds a
  different-runtime job — `p1.end` would early-return on the empty field and
  the session half would fall back to `slotFor`, the wrong entry; INV-queue-30,
  release blocker B3), heap removal and a wake so the pump re-offers it. A row that
  is no longer running on that entry is left untouched and reported
  `ErrStateMismatch` (the caller terminalizes with `FailRunning`, never a silent
  loss). The re-queue is BOUNDED per job by `queue.launch_retry_limit`
  (INV-config-11 as amended; default 3): the gateway counts the generation's
  attempts and terminalizes with `launch_budget_exceeded` (the ONE terminal) only
  when `attempts+1 > limit`. EVERY launch expiry — requeued or terminal — counts
  on the entry breaker (INV-queue-25), so a genuinely broken entry is still
  demoted. The contrast: a mid-run death (`run_failed` — a backend that served,
  then failed) terminalizes with NO re-queue (the acquisition-phase transient
  re-grants through the plan loop; only the RUN-phase launch-budget expiry of an
  admitted job re-queues). Pinned by `launchrequeue_test.go` (re-queue not
  terminal + place preserved; bounded-retry expiry demotes the entry; mid-run
  death terminal no re-queue; three mutations RED) and the gateway's
  `tests/contracts/gateway/launch_requeue_test.go` (the real peer/pump path:
  re-queue through the gateway to the bounded-retry terminal; mid-run death
  terminal no re-queue). The re-queue retires the attempt's P1 live mark on
  its ORIGINAL entry (the cleared `executed_entry` must not leave a stale
  live mark that holds a different-runtime job): `launchrequeue_test.go`
  `TestARequeueRetiresTheLiveMarkOnTheOriginalEntry` (RED before the fix —
  the stale mark survived; GREEN after). Owner: core/control/queue (the re-queue), core/control/
  gateway (the routing + the bounded attempt count), core/config (the knob).

## Wire / state

Durable job row fields:

```json
{
  "job_id": "async-v1-<64hex>",
  "status": "queued",
  "priority": 1,
  "queued_ts": 1730000000.0,
  "started_ts": null,
  "finished_ts": null,
  "session_id": "ses_...",
  "job_class": "chat.interactive",
  "native_session": "ses_...|null",
  "repository": "repo-id|null",
  "error": null,
  "result": null,
  "updated_at": 1730000000.0
}
```

Identity: job_id (deterministic from the idempotency uid alone, or the
sanctioned random suffix), session_id, job_class. The `subject` column is an
opaque caller label carried through untouched (routing/display only — nothing
keys on it since the 2026-10-28 ruling). job_class is a routing + display
label only (model/lane selection, queue_admin display). It is never an input
to dispatch order, priority, or any priority floor: dispatch order is priority
0-5 plus bounded aging (INV-queue-5) and the band wait windows (INV-queue-6)
only, and the admitted priority is the declared value per INV-queue-3 -
never re-floored from a label.
native_session / repository (INV-gateway-9): advisory identity properties
recorded at admission; empty = none recorded. They are NEVER part of the
canonical receipt identity (a retry without them adopts the same job — the uid
alone is the identity). The tool_calls-completion observation (tool_followup)
and the executed runtime (executed_runtime) are AUDIT columns written by the
completion path; the continuation state machine that once read them was
deleted (operator ruling 2026-10-28) and nothing keys on them.
executed_entry (store schema v7, SE-9): the chain entry (card or remote slot
id) that ran the job, written at the accept from the entry the offer named
(since 2026-11-17, CORE-R2-a: a running row says where it runs, lease or none)
and confirmed by the completion path from the job.result's `executed_entry`
beside executed_runtime; a result naming none keeps the accept's. executed_runtime is the runtime KEY,
never the device (until 2026-11-24 the remote-device-b slot served the card-b-q4 binding; it now serves its declared `model-d` runtime); a per-device
report reads executed_entry. A row completed before v7 records none (NULL,
never back-filled from a guess). Display only: nothing schedules on it.
kind / executor / external_ref / render_model / media / workflow /
chain_json / min_vram_mb / host_ram_bytes (store schema v8, INV-queue-26):
the render job's columns; every pre-v8 row reads kind `llm` and the defaults.
job_progress (schema v8): one row per render job, its executor's last
progress report (phase, step, steps, rate, unit, updated_ts), deleted with
its job by the retention sweep. job_telemetry gains kind, steps, rate and
rate_unit (a render generation's row: no token figures, switch_ms = its load
time).
State: one of prepared | queued | running | done | error | cancelled.
Priority: 1–5 (lower = more urgent).

Prepared-slot state machine (INV-queue-2, `core/control/queue/prepared.go`;
the wire surface is docs/contracts/gateway.md's prepared-reply surface). A
prepared slot is a durable NON-RUNNABLE reservation under a caller-stable job
id (or a server-minted `<scope>-prep-v1-<16hex>`; the scope is the caller
label's folded spelling, else the fixed job-id scope). The queue owns these
transitions — every other verb answers a receipt of the CURRENT state and
mutates nothing:

| verb | from | to | note |
|---|---|---|---|
| prepare (mint) | — | prepared | a full queue refuses with a retryable refusal; an existing identity is adopted or renewed, never re-minted (INV-queue-1) |
| prepare (renew) | prepared | prepared | the payload + its admitted facts are replaced |
| replace_prepared | prepared | prepared | durable immediately; never re-runs a released job (`already_released` receipt) |
| release_prepared | prepared | queued | exactly once (the heap joins here); a repeat is a no-op `already_released` receipt |
| abandon_prepared | prepared | error | marked terminal error `prepared_abandoned:<reason>` (180-char bound), payload dropped; refuses released jobs; idempotent (`already_abandoned`) |
| Recover (expiry) | prepared | error | CAS to the marked terminal error `prepared_expired` past the prepared-lease window |

The admitted facts (persona / session_id / job_class / named_model / the
declared priority) are derived from the payload at every payload install (the
old worker's derivation) and ruled by INV-queue-3's amended ladder —
label-blind: declared 0-5 honored exactly (declared 0 admitted only from a
`root_lane_personas` persona), absent -> the persona default.
Capacity: the queue is bounded (v1 default 100, protected headroom reserved for
live in-flight work); a full queue refuses new non-idempotent admissions with a
retryable refusal and never blocks the caller or drops a durable row. Only
waiting rows at the new job's priority or stronger count: weaker work never
keeps a stronger job out (operator 2026-11-25).
queued_ts: the age anchor; a missing anchor reads as age 0, so an item that
cannot prove its wait is never starved.
Result envelope: null until done; then the result — the generated content,
stripped of execution-only metadata — must survive strict JSON encoding before
the state row is persisted; a done receipt without a retained result is not a
usable completion. A terminal error carries the error string. The job.result
terminal status is honored at the handler (INV-queue-20):
`status:"cancelled"` lands the cancelled terminal — never `done` — exactly
once, and a cancelled result may carry no retained payload (D1's cancelled
payload rule).
Retention: queued/running/generic-prepared rows are never age-deleted; a typed,
generation-owned prepared lease (e.g. the Rhea reply lease) may carry a bounded
lease window — expiry is a compare-and-swap to a marked terminal error, never a
silent deletion; proven terminal rows are deleted on evidence; true orphans
receive a fixed grace; unknown states are retained as indeterminate, never
guessed terminal.

Queue overview `queue_lock` (`GET /v1/queue`, `shared/spec/job-queue-overview.json`;
the gateway owns the projection, this contract owns the meaning): the standing
operator card lock's word (an internal design note) — every standing lock's
`<ENGINE>-LOCK` `reason` joined with `"; "` when several stand
(`"MODEL-Q-LOCK; MODEL-A-LOCK"`), `null` when none stands (the arbiter's
`CardLockSummary()`; the arbiter owns the state and the `/v1/card/lock` route
sets and clears it — the queue schedules nothing on it). It is a display fact
of the overview read, never a row hold: a job held on a locked card names its
cause through the entry-hold channel (`lease_held` + the arbiter's `card_locked`
refusal in `hold_detail`), and `queue_lock` carries the standing word on the
wall beside the DRAIN countdown (`cmdcore` stats line).

Wait-hold record (CORE-R2-a, 2026-11-17; `waithold.go`, `Queue.WaitHolds`):
every dispatch pass records, per queued job, the one hold it kept the job in —
a correctness hold, then a policy hold, then the refusal cooldown
(`cooldown_held`), then the entry hold's cause (`queue.EntryHoldCause`:
`lease_held`, `unreachable`) when every entry of the job's chain is held for
one; a render job without the render channel waits `executor_absent`, and
one whose cards are all unavailable names the render lane's cause
(`queue.RenderHoldCause`: `executor_absent`, `lease_held`, `host_ram_busy`,
INV-queue-26) — replaced wholesale by the next pass. In-memory display state for the
gateway's rows read; it schedules nothing.

Correctness holds (unbounded; each has a named unblock condition):

| reason | what unblocks it |
|---|---|
| named_model_not_loaded | the named model's registered profile is the loaded profile on the slot (exact profile; INV-queue-14) |
| source_budget_exhausted | the source is explicitly released (ReleaseSource / ReleaseAllSources) or the safety-net cooldown lapses (queue.source_breaker_hold_seconds; <= 0 = explicit-release-only; INV-queue-18) |
| context_fit_deferred | every free entry of the job's chain is one whose context cannot hold its prompt estimate plus output reserve (INV-queue-15's fit clause); released when an entry it fits frees or a remote slot reports a profile it fits. A walk filter (the job keeps its place and age), never a refusal; a job whose prompt alone exceeds every entry's largest context is failed `context_length_exceeded` instead of held. Evidence: `context_fit_deferred=true` on the `dispatch_hold` line |
| entry_breaker_held | the accept-then-fail breaker's demotion stands on every entry the job could take for its runtime (INV-queue-25; — the row's empty hold while waiting on a demoted entry). Released when the demotion ends: the first done terminal on the key or the hold lapse (half-open). The job keeps its place, age and due rank; the reason only names what the walk already filters. Detail: `entry=<e> runtime=<r> release=served_or_lapse`. Evidence: `reason=entry_breaker_held` on the `dispatch_hold` line and the on-demand `WaitHolds()` read |

Policy holds (bounded by the held job's band window W(band), INV-queue-6; released once it is out):

| reason | what unblocks it |
|---|---|
| maintenance_hold | the deploy drain (INV-queue-24) holds every queued job below band 1; released when the drain is released (`DELETE /v1/queue/drain`), its deadline passes, the control process restarts (the drain lives in memory), or the hold's age, counted from the drain's first call, reaches the job's band window. The default deploy's freeze shows the same reason on every band and is no policy hold: it ends at its clear or its deadline (at most 31 minutes) and survives a control restart |
| canary_followup_deferred | while the entry's canary window is live (7s from the canary's own accept, 7s from its own turn end — ruling 2026-11-24; 12/30s before), a job of another conversation (`native_session`, else `session_id`; INV-queue-22) whose aged priority is no better than the canary's band (its queued rows' best aged priority, else its last accepted job's admitted priority) waits, whether or not the follow-up is queued yet (operator 2026-11-17: "there was zero hold, it just takes turns"); a job with no session waits in the gap when its aged priority is STRICTLY weaker than the canary's band, and at the canary's own band only behind the canary's queued work. Released when: the window lapses (the pump's 250ms fallback poll re-runs the pass), the job STRICTLY outranks the canary's band in aged priority, the job is the canary's own work, or the job is due with an aged band equal to the canary's (B11: a weaker due job waits the window out). Inside the canary's family (`session_id`) also when: the job's conversation is not in a tool loop on the entry (no accept there inside 300s, or its last turn there ended without a tool follow-up or was cancelled), or it is the root conversation (a parent). With a chain walk only the canary's entry is held; the job may take another entry of its chain (P0 rework, lane-b F4: bounded defer behind a live tool loop) The job's aged band and its due state are read on the entry being decided (INV-queue-6), not on its first chain entry (2026-12-02). Bypass (2026-12-05): a capacity-2 (or higher) model keeps its generations concurrent — when the entry has spare capacity for the job (the busy-but-capable branch of `entryHasRoom`: live load under the incoming model's `max_concurrent_jobs`, the occupant runs the SAME model, and — the context budget, operator 2026-12-05 — the entry's committed context of ALL live occupants (each charged its persona's `max_context` ceiling) plus the job's stays within the model's declared `kv_budget_tokens`; `queue.EntryJobs` is the occupant-set seam, a seam without it fails the budget clause closed), this hold does not fire, so the second session dispatches onto the busy entry and both generations run at once; a serial model, an entry at capacity, a different-model occupant, or an over-budget join keeps the hold exactly as before (operator 2026-12-05: the engine's two slots never ran concurrently while the canary gate serialized a capacity-2 model). Per-device grace (2026-12-05, operator: "make the kv grace (canary) treat each slot as its own device"): each engine slot's occupant is its own device — the orderer keeps per-conversation grace anchors (`convAcceptAt` / `convTurnEndAt`, keyed entry -> conversation), so a conversation's window advances ONLY on its own accept / turn-end and a peer's events never extend, erase or steal it. A conversation whose OWN window is live on an entry is recognized by `canaryEntryLocked` through its per-device anchors (the keep-ahead rank and the refusal-cooldown exemption), so its follow-up is protected even when a peer conversation holds the entry's primary canary. A REAL model switch (changing away from a runtime the entry served, `runtimeSwitchedAt` — not the first observation, which `switchedAt` also marks) clears stale per-conversation affinity. The entry-level canary and the family hand-off are unchanged. |
| residency_deferred | the waiter's aged priority STRICTLY outranks the incumbent cost's band (≥13s cost → only aged P1; >1.6s → P1/P2; the measured cheap class is never protected), or the **sole-P1 KV-hot rule** (operator 2026-11-01) fires: the incumbent is a LIVE P1 chain (its latest job activity within residencyChainIdleWindow = 300s) and the waiter is foreign with lower priority — held REGARDLESS of measured cost until the chain goes idle, so a lone P1 chain keeps its KV hot its entire run. Also released when: the incumbent's residency becomes unmeasurable or cheap (cost rule only), the pick would run on another entry, the waiter is the incumbent's own session or the live canary's work, the waiter is itself P1 (contests normally), or the job is due (its band's window) with an aged band no weaker than the incumbent's priority (B11; an unknown incumbent priority releases every due job), so a weaker due job waits for the P1 chain to idle. A waiter with no session is foreign to the chain like any other: the sole-P1 rule holds it (2026-11-17; it used to read as "unknown identity" and pass), the cost rule weighs identified waiters only. With a chain walk the hold is the incumbent's entry: the job may take another free entry of its chain, and the sole-P1 rule also keeps weaker work of another conversation off the chain's entry when it is a later (fall-through) entry of that job's chain. The COST rule's hold additionally caps at min(the protected cost, 30s), armed once per job, never re-armed (P1: measured fact surface, INV-queue-16 — see estimator_stats.go). Bypass (operator ruling 2026-12-06): the documented same-model free-slot principle (2026-12-05 — live load under the incoming model's `max_concurrent_jobs`, the occupant runs the SAME model, the KV budget holds; the pass's `capacityRoom` predicate) also releases the SOLE-P1 branch — and only that branch, which fires only while a P1 chain is live, so the bypass never applies where no P1 is present. A same-model joiner runs in its own engine slot and cannot displace the chain's KV; a different-model waiter, a full entry, an over-budget join or no P1 keeps the hold exactly as before (the measured starvation: a P3 256K coder held ~2h behind a live P1 512K coder with two slots free, job 63fd8cc7; PLAN D28) |
| runtime_group_deferred | the chain walk skips, for one pass, a later chain entry where the job would switch the runtime while that runtime has queued work of the job's aged band or stronger (INV-queue-23; only work that could dispatch there this pass counts — not work in a correctness hold, its refusal cooldown or the deploy drain). Released when: that work is gone, the job's aged band on that entry is stronger than all of it, the job is due on that entry at that work's band (B11), or it is a band-1 coder turn 15s past the entry's runtime switch or last turn end. The job keeps its place and its age and may take another entry; the hold is the case where no free entry is left to it |
| p1_demand_deferred | the INV-queue-19 gate by name: an entry that is free for the job carries queued band-1 work (a band-1 job held for its named model included), so a job below band 1 does not take it; released when that band-1 work is dispatched or gone, or the job is due |
| elastic_deferred | the same gate's band-5 clause by name: an entry that is free for the job comes, in its chain, after one that is busy with band-5 work, and a job above band 5 waits for that one instead of falling down its chain; released when the earlier entry frees or takes work above band 5, or the job is due |
| concurrency_rank_deferred | the within-P1 concurrency rank by name (operator 2026-12-06): on a concurrent entry, a non-coder (no `llm.coding` capability) may take at most one slot when coders are queued; the job is refused when a non-coder already occupies a slot AND a coder is queued on the entry. Released when a queued coder is dispatched or gone, or the non-coder's slot frees. Evidence: `reason=concurrency_rank_deferred` on the `dispatch_hold` line and the on-demand `WaitHolds()` read |
| context_budget_exceeded | the budget gate's plain refusal by name (operator 2026-12-05, amended 2026-12-06): the committed context of all live occupants plus the incoming job would exceed the entry's `kv_budget_tokens`. Released when an occupant's turn ends (freeing its committed context) or the incoming job's charge drops. Evidence: `reason=context_budget_exceeded` on the `dispatch_hold` line and the on-demand `WaitHolds()` read |
| capacity_held | the capacity gate's plain refusal by name (operator 2026-12-07: a held job logged `reason=` empty while every named flag was false): every entry of the job's chain is busy past the model's `max_concurrent_jobs` (the entry is at capacity). AMENDED 2026-12-12 (the deploy-gate work, the two review-red contract suites): the no-load-evidence branch no longer names itself — a seam that carries no `EntryLoad` read is the any-occupant gate, the job is BEHIND WORK and carries no hold (the rows contract: a row behind an unnamed entry names nothing; the entry's own `EntryHoldCause` is the name when the seam has one). Naming it `capacity_held` with `cap=unknown` masked the specific holds the display read exists to carry (`lease_held`, `elastic_deferred`). Capacity is a name only where the seam MEASURED it. AMENDED 2026-12-13 (D47, the 04:40 incident): the capacity decision is ONE (`queue.go hasSlot`) — the live load PLUS each unexpired continuation claim not already held by its own attempt must stay under the cap, on the busy clause, the free branch of `entryHasRoom` and both branches of `capacityRoom` — so the refusal's facts carry `claims=N grace_until_s=X` (the claim count and the earliest deadline; `-1` when no claim stands). Released when an occupant's turn ends (the entry drops under capacity), a claim expires or is consumed, or the job's model declares a larger concurrency. A walk filter for one pass (the job keeps its place and its age) — observability only, never a new gate. Evidence: `reason=capacity_held` on the `dispatch_hold` line and the on-demand `WaitHolds()` read |
| park_wait_no_victim | DECLARED, NO LIVE PRODUCER (D6, §4C — the park state model, 2026-12-13): the named wait "no safe victim or parking room" for the elastic packet's dispatch — a park-before-eviction displacement with no idle resumable victim and no parking room names this hold. The queue-side state model is shipped (`queue/parkstate.go`: the closed park-ack outcome set — `park_ack_ok`/`park_ack_failed`/`park_ack_stale`/`park_ack_duplicate`/`park_ack_timeout` — and the rule: ONLY `park_ack_ok` credits capacity, and only TOKENS (the elastic packet's `budgetRoom` side); NEVER a slot, NEVER a claim release — the generation opportunity is not park-reclaimable; a duplicate credits once, keyed by operation ID). On three slots the wait is DECLARED, NOT LIVE: no producer exists yet — the engine cannot park (the §1.3 engine dependency, "Keep the rollout closed until this case has a working implementation"); the elastic packet is the producer. Pinned by `queue/parkstate_test.go` (the outcome→credit table, the zero-credit rule, the duplicate-ok idempotence, the named-wait constant). |
| model_held | the capacity gate's same-model refusal by name (finding 6, 2026-12-05 review): the entry is busy, has spare concurrency, and the budget holds — but its occupant runs a DIFFERENT model, and the lifecycle forbids swapping a runtime under a running generation. Released when the occupant's turn ends, or a same-model occupant is the entry's live load. A walk filter for one pass, like capacity_held. The evidence facts carry the occupant and incoming model (`occmodel=… incoming=…`), so the name stays short. Named `entry_model_mismatch` 2026-12-07; renamed `model_held` 2026-12-09 (operator: the name was too long next to its sibling). Evidence: `reason=model_held` on the `dispatch_hold` line and the on-demand `WaitHolds()` read |

Amendment (2026-12-07, operator: "I saw held on a coder job and a external-qc at p2 running" on the card-1, same runtime — a coder's hold line logged `reason=` empty): the dispatch pass FILLS an unnamed hold with the budget gate's named refusal. The chain hold names nothing for a merely BUSY entry (the job waits on an event, not on work ahead of it), so a job the concurrency rank refused on a busy same-runtime entry read as held with no WHY in the on-demand `WaitHolds()` display. After the walk, Dispatch reads the pass's `budgetWhy` refusals into every empty-hold record, so the display read names the gate that refused the job. The evidence line is written inside the walk and is unchanged; an unnamed refusal stays unnamed (never invent a name for a hold no gate recorded, D5). Pinned by `TestChainHoldFillsUnnamedHoldWithBudgetRefusal` (`p1_concurrency_rank_test.go`, non-vacuous: the fill removed → empty reason → fails).

Amendment (2026-12-07, same operator report): the two unnamed capacity refusals NAME themselves. `entryHasRoom`'s capacity and model-mismatch branches returned false without recording WHY, so a P1 job whose whole chain was BUSY read `chain_ok=false … reason=` empty with no `WaitHold` — the operator's "held" with no cause. Both branches now record their refusal in the pass-local `budgetWhy` map (`capacity_held`, `model_held` — named `entry_model_mismatch` at the 2026-12-07 naming, shortened 2026-12-09), the SAME named-reason channel D27 built, so `dispatch_hold` and `WaitHolds()` say WHY. The planner's tool-gap refusal already names itself (its reason lands in `g.why` and the hold record reads it); no separate planner wiring is needed. Pinned by `hold_naming_test.go` (`TestCapacityRefusalIsNamedAndObservable`, `TestModelHeldIsNamedAndObservable`, `TestPlannerToolGapHoldNamesItself` — each non-vacuous: the naming removed → the WaitHold is absent and the evidence line reads `reason=` empty).

A waiting-claim refusal holds only the offered job on that entry, so the queue
can offer other eligible jobs in the same band. A persona's optional
`max_concurrent_jobs_by_model` limits its running jobs and pending offers
across entries serving that model. A job over that limit can use a different
model in its declared chain. The queue reports `capacity_held` when that
limit holds the job.

Amendment (2026-12-12, the deploy-gate work): the no-load-evidence branch of the capacity gate is UNNAMED. A seam that carries no `EntryLoad` read gives the any-occupant gate as the whole gate — the job is behind work, and the rows contract says a row behind an unnamed entry carries no hold (the entry's own `EntryHoldCause` is the name when the seam has one). The 2026-12-07 work named that branch `capacity_held` with `cap=unknown`, which masked the specific holds the display read exists to carry: `TestTheElasticWaitIsANamedHold` (elastic_deferred) and `TestQueueRowsPlaceTheRunningAndNameTheHold` (lease_held) were red for a week because the generic name won the first-wins display precedence. The same work fixed `chainAllDemoted`'s vacuous true: a chain that is entirely busy is behind work, not demoted — a demotion must be positively observed. Pinned by the two contract suites the deploy gate now runs (`tests/contracts/queue/elastic_band_test.go`, `tests/contracts/gateway/queue_rows_test.go`) and the gate itself (`installer/mgctl/deploy_gate.go`).

Amendment (2026-12-07, operator: "if it is capacity held you can tell exactly at that exact second in time what was in fact on all three slots"): a capacity refusal NAMES itself but a name is not proof the gate was right — the operator must see WHAT was on the entry when it refused. The capacity gate's refusal now records the facts it read at that second beside the reason: `entry`, live load, the model's ceiling (`cap`), and the occupant job ids (`occ=[…]`; `occmodel=`/`incoming=` on a model mismatch). They ride the same channel as the reason — the `dispatch_hold` line carries `facts=…`, `WaitHold.Facts` and the gateway's queued row carry `hold_facts` — and they ride the SAME first-wins decision as the reason (the eligibility test's `kept` map), so a reason and its facts always describe the same entry. The facts are pass-local (cleared every pass), scalar only (job ids, counts, entry names — never a prompt, payload or conversation id), and observability only: the gate's answers are unchanged. Pinned by `hold_naming_test.go` (the two capacity tests assert `cap=3`/`load=3`/`occ=[…]` on the WaitHold and `facts=`/`occmodel=`/`incoming=` on the evidence line; non-vacuous: the facts reader neutered → the tests fail).

Amendment (2026-12-09, operator: "3× concurrent card-1-model-q4 coders" — the KV-budget gate charges each occupant its persona's full ceiling, so 512K + 256K + 256K = 1024K > the 768K `kv_budget_tokens` refuses the third coder even though the sessions' ACTUAL prompt sizes are a fraction of their ceilings): the MEASURED-CONTEXT SHADOW budget gate (`core/control/queue/budget_shadow.go`, `MG3_BUDGET_SHADOW=1`) computes the same decision against measured context and RECORDS what it would decide — it changes NO admission decision, the live ceiling gate stays the authority. An occupant's shadow charge is its conversation's newest MEASURED prompt size (the `job_telemetry` ledger, joined through the jobs row the same way the residency read joins it), falling back to the persona ceiling when unmeasured (the fail-safe direction: unknown never gates). The incoming job charges its admission-time prompt estimate + declared output when known, else the persona ceiling. The P1 reservation keeps charging the owner's CEILING (the growth guard: a measured charge under-charges a session whose context grows; the reservation is bounded exactly where the live gate bounds it), the within-P1 concurrency rank stands as a refusal, and the self-conversation skip mirrors the live gate. `budgetRoom` — the one method both budget call sites run — calls `budgetShadowObserve` at its two terminal decisions, so the observation covers every decision the live gate makes; a `budget_shadow` evidence line is emitted ONLY when the two gates DISAGREE (one line per job per verdict per 30s, the `dispatch_hold` cadence), carrying scalar facts only (`entry`, `budget`, `committed`, `incoming`, the measured/ceiling occupant split — never a prompt, payload or conversation id). Go-live is a separate operator ruling after the shadow observation proves correct; until then the flag is the only change. Pinned by `budget_shadow_test.go` (disagreement line fires with the operator's 512K+256K+small case; agreement records nothing; the dispatch outcome is unchanged by the shadow; the growth guard keeps the reservation a ceiling; the disabled shadow observes nothing; the rate limit holds; non-vacuous: the observe call removed → the disagreement test fails).

Amendment (2026-12-09, operator go-live after the shadow's observation record proved correct — 575+ `live=refuse shadow=admit` disagreements across 7 personas, zero unknowns): the MEASURED-CONTEXT budget charge is the admission authority under `MG3_BUDGET_MEASURED=1` (D39, `an internal design note`). `budgetRoom` charges each occupant its conversation's newest MEASURED prompt size (the same `measuredPromptOf` join the shadow used) and the incoming job its admission-time prompt estimate + declared output, falling back to the persona CEILING when unmeasured (the fail-safe ruling: unknown never under-charges). The growth guard is UNCHANGED: the P1 reservation and the fit gate keep charging ceilings, the within-P1 concurrency rank stands as a refusal, and the self-conversation skip stands. Unset (the default) the ceiling gate stands exactly as before — the rollback is removing the flag. Under the flag the shadow witness computes nothing: the live charge IS the measured charge, so a disagreement is impossible by construction. The measured charge replaces the SUM tested against `kv_budget_tokens`; it never waives the budget, never loosens the per-job fit cap, and is never looser than the ceiling gate for unknowns or over-budget sums. Pinned by `budget_shadow_test.go` (`TestMeasuredGateAdmitsTheCeilingRefusal` — the operator's 512K+256K+small case admits under the flag and refuses without it; `TestMeasuredGateIncomingChargeIsMeasured` — mutation-proven: removing either substitution flips the outcome; `TestMeasuredGateFallsBackToCeilingWhenUnmeasured`; `TestMeasuredGateStillRefusesWhenMeasuredOverBudget`; `TestMeasuredGateGrowthGuardKeepsCeilingReservation`).

Consumer-wait guard: a worker/actor holding a card lease may not join behind a
queued prerequisite of its own; dependency workflows use the durable
nonblocking child-admission path. Owner: core/execution/lifecycle.

Job-terminal hook (queue.Options.OnTerminal): fires once per job after a
successful terminal transition and feeds the arbiter's ReleaseJob seam.
Lease-lifetime ownership law (docs/contracts/arbiter.md; 
decision O21): a job-terminal event never releases a lease the actor still
holds — the ReleaseJob seam reaps provably-dead rows only.

Profile-demand publication (INV-queue-17): the demand-only `profile.demand`
control→execution event — the DISCLOSED wire addition of the named-profile
demand feed (core/wire/profiledemand.go; schema
shared/spec/job-profile-demand.json). The queue's publisher emits it per
standing (entry, profile) demand row (in the admitted priority order) and per
release; the operator's explicit selection uses the same shape:

```json
{
  "demand_id": "pd-0123456789abcdef",
  "entry": "remote-device-b",
  "profile": "model-small",
  "source": "queue-demand",
  "demand_only": true,
  "at": 1730000000.5,
  "priority": 3
}
```

demand_id: the row's identity (opaque), carried unchanged by that demand's
release so a release names exactly what it ends; a redelivery is idempotent
(the stream is at-least-once). entry: the chain entry the demand targets
(opaque config id, `remote-<name>` for a remote slot), routed only to that
entry's actor. profile: the demanded registered named_model identity (opaque,
INV-config-5) or the explicit null RELEASE of the demand named by demand_id
(the key is required on every instance; null is valid-empty, an empty string
is malformed). source: `queue-demand` (the INV-queue-17 publisher) or
`operator-selection` (the operator's explicit selection), closed set.
demand_only: the wake-class marker, const true — demand data, never authority
(a frame carrying any authority-shaped extra key, e.g. a grant identity or
expiry, is rejected at the wire boundary; the wire form has no authority
field). at: freshness metadata (fractional Unix seconds); a consumer keeps the
freshest row per (source, entry, profile). priority: the demand's admitted
priority band (0-5, INV-queue-3, carried unchanged per INV-queue-4), present
on queue-demand rows and absent on operator-selection rows. A P0 root-lane
queue-demand row carries its priority fact as ABSENT (the Go field is
`priority,omitempty`, so 0 is dropped) and every consumer reads absent as
0 = strongest; an explicit 0 is never published on this wire. The event mints no
hold, no routing and no switch: it feeds the named entry's actor's switch
policy (INV-execution-14) and nothing else — dispatch still requires the
INV-queue-14 hold to clear on the EXACT reported profile. Owner:
core/control/queue (publisher) / core/wire (codec).

## Provenance

Derived from the original's (`the pre-rewrite source/`) an internal design note §3 (priority semantics, starvation
bound, bounded backoff, hold taxonomy, recovery durability),
an internal design note §1–2 (receipt, admission, state machine),
§ A-Consumer (consumer-wait guard), an internal design note
(classification/floors — historical only, superseded by the 2026-10-22
pure-priority directive; §Bounded session continuation policy version 2 for
INV-queue-13, the original),
an internal design note (P1-only-from-verified-
ingress, header-without-credential), an internal design note (retention
rules).
