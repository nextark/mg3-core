# Contract: Arbiter (`mg3-control`)

## Purpose

The arbiter owns the exclusive, switchable lease on each physical card. It
decides who may touch which card right now, from live owner identity (PID +
start-ticks, never a heartbeat alone, never model residency). It cooperatively
yields at job boundaries, protects card-flips requiring live backing and flip
hysteresis with anchor inheritance, proves positive exact-card VRAM/drain before
load, reaps dead holders once VRAM is observable, fences unknown authority, and is the
only component that may stop or start a resident model.

## Invariants

- INV-arbiter-1: Liveness is process identity (a live owner PID verified against
  start-ticks) plus an explicit phase; a heartbeat alone, and a loaded model's
  residency, are never liveness evidence. Owner: core/control/arbiter.
- INV-arbiter-2: An equal-priority waiter never displaces a lease holder and
  never requests yield; only a strictly more urgent waiter can. Owner:
  core/control/arbiter.
- INV-arbiter-3: Yield is cooperative and strictly-stronger-only, requested at
  the current job's completion boundary, with no debounce; a running generation
  is never killed to satisfy it. The idle-flip rule (2026-11-01) is the one
  exception in strength, not in manner: a managed holder NOT in a job yields to
  a same-or-stronger or starved external waiter, and that decision is persisted
  on the holder's row and delivered on its next renewal as `idle_flip` whatever
  the priority comparison says, so the park ends on that tick (2026-11-04: the
  undelivered yield left cards dark for the whole 300 s park). Owner:
  core/control/arbiter.
- INV-arbiter-4: A flip (stop/start of a resident model) is an event requiring
  live backing: a live owner PID (PID + start-ticks verified) or a non-empty
  active_job_id. For a queued job, an exact queue offer for that job and card
  authorizes the flip. The selected job owns the stop retry window. Competing
  acquires wait, as do new lease requests while a deploy freeze is pending, and proving the teardown complete consumes the stop without
  replaying it. An external acquire also waits while the queue reports a live P1 generation or a pending coding tool follow-up on that card. Unknown or unbacked authority fences. Owner:
  core/control/arbiter.
- INV-arbiter-5: After a flip, the opposite flip is barred for the flip-hold
  window; the release-side restore is deferred. The hold unlocks only when
  (a) the holder is provably dead (INV-arbiter-8) or (b) resident-demand
  pressure — same-card resident work waiting or a fresh P1 demand; either
  unlock re-arms the window. On the grant side the hold bars a BORROWER's flip
  (a request outside the resident's lane) while another job's same-or-stronger
  resident work waits; a request for the resident's own lane is that resident
  demand and its flip back is never barred by the hold (2026-11-17, a P1 for
  the resident barred 7.5 min on an idle card by its own queued claim). Idle
  residency does not enforce the hold: once
  the pending work finishes, a borrower may acquire the card even with weights
  loaded and a recent flip. A re-grant over an un-restored card inherits the
  original flip anchor so a loop cannot out-wait the hold, and new requests do
  not reset the anchor. A release whose holder is provably dead restores
  immediately, skipping the flip hold. The unlock ends RELEASED rows only: a
  live, unreleased lease is never reaped, replaced or shadowed by the hold's
  unlock, a flip, a restore or a sweep — only its owner, its TTL or proven
  death (INV-arbiter-8) end it (2026-11-04, after four renders were killed by
  the unlock reaping live external leases). Owner: core/control/arbiter.
- INV-arbiter-6: Before loading a card, the arbiter positively proves exact-card
  free VRAM at the effective floor — the greater of the card's configured
  vram_floor_mb and the request's min_vram_mb — after stop-wait; free VRAM
  below the floor, or unreadable/unproven, stays fenced until proven free.
  Owner: core/control/arbiter.
- INV-arbiter-7: An unknown or malformed lease authority fences new admission;
  it never guesses. Owner: core/control/arbiter.
- INV-arbiter-8: A holder is provably dead in exactly two ways: (a) the
  recorded owner PID + start-ticks no longer match the live process (PID gone
  or reused), which is dead even while a live heartbeat continues; or (b)
  renewal is stale past the configured heartbeat-timeout bound (180s in the
  current deployment). Both dead paths (and an expired, abandoned or released
  row) are reaped once the card's exact-card VRAM is observable; otherwise the
  lease becomes a fence. The reap proves no floor: the next grant re-proves it
  (INV-arbiter-6) and a restore proves it (INV-arbiter-5). Amended 2026-11-12
  (CO-12): the text promised "a positive exact-card drain proof" while the code
  checked only that the probe answered; the code was renamed to say so
  (`vramObservable`), because a floor here would fence a card whose resident is
  still loaded after a managed holder died. A live-but-
  wedged holder (fresh heartbeat, no progress) is never reaped before its TTL;
  manual recovery remains for it. Owner: core/control/arbiter.
- INV-arbiter-9: Lease TTL is bounded by a configured minimum and maximum; a
  lease beyond its TTL is expired, not an open-ended grant. Owner:
  core/control/arbiter.
- INV-arbiter-10: Card-local demand, cooldown, affinity, and demand pressure do
  not cross physical cards; each card owns its own record. Owner:
  core/control/arbiter.
- INV-arbiter-11: Card-local waiting claims are durable: they survive lease
  release and arbiter restart, retain their original wait age, and expire under
  the refusal-freshness window. A brief higher-priority arrival does not erase
  a waiting lower-priority claim; a grant consumes only the matching
  client/job claim; a claim disappears on verified owner death or explicit
  withdrawal; a live PID alone cannot keep a withdrawn claim alive. Borrowers
  refresh while waiting and withdraw on cancel. A queued job that stops waiting
  (dispatched, cancelled, terminal) withdraws every claim for it on each card
  of its chain, whoever recorded it: the queue's own and the one its slot's
  refused acquire left under the slot's lease (`WithdrawQueueDemand`; CO-66c,
  2026-11-13: a job cancelled queued kept that claim five minutes, until it
  lapsed). Owner: core/control/arbiter.
- INV-arbiter-12 (amended 2026-11-14 by INV-arbiter-13: for DECLARED work the
  host-RAM ledger replaces the blanket exclusion below; undeclared work keeps it
  exactly): A model in the configured host-RAM exclusion class (a large
  resident whose RAM footprint must be exclusive; the an excluded runtime-class profiles were
  its only members until their retirement of 2026-12-07 emptied the class) is an
  arbiter admission concern, not an
  execution concern. Its admission serializes against card leases through a
  host lock that precedes every card lock; while the exclusion is blocked,
  admission is refused on ALL cards, and a card already rendering under the
  exclusion blocks a fresh exclusion admission. A strictly stronger fresh
  demand (verified P1) may request yield from the exclusion holder — renewal
  reports yield_reason=host_ram_priority plus the required resident unit — and
  the holder may interrupt P2-or-lower work only after positive quiescence;
  a boolean yield alone is not that authority. The host lock also serializes
  internal card-swap transactions (a swap's transient drain fence is never
  observable as host-RAM ownership) and the exclusion holder's renewals; a
  refusal for unproven host admission is reported as `host_ram_busy`, never
  attributed to another borrower. The queue publishes the exclusion class's
  waiting demand as a typed row (resident unit + job id + live owner proof) in
  the card's demand ledger; unknown or unproven demand is not authority. The
  exclusion class derives from the resident UNIT only — the queue-published
  unit rows (the single classification owner's rule,
  core/control/queue/demand.go's demandUnit: a registered model key and
  its `host_ram_exclusion` config fact) or the lease's own recorded unit —
  exactly the request's `Request.Unit` carrier (the write-only `Role` carrier
  is deleted: `dd67a94`/`d460fd0`) — never a wire-body role hint (the spec
  governs no role key; the closed-key
  decode rejects it). Absent the config entry the
  class does not exist. A lease is a claim about RAM, not the RAM (2026-11-02,
  the original's external_allowed/profile_s_allowed): an excluded admission is also
  refused while an external lease is live or GPU work is observed on ANY card,
  and every other admission while an excluded unit is not positively stopped,
  whatever the lease rows say; an unreadable fact refuses. One admission runs
  beside the exclusion (operator 2026-11-06: "excluded-runtime should not prevent an LLM
  loaded on card-1"): a managed request naming the runtime its card already has
  loaded, on a card no live excluded lease holds — nothing loads, so the
  host's RAM does not move (`hostLockSpares`). It runs even while the
  exclusion's residency is unreadable, since it takes no host RAM either way.
  A second spare (operator ruling 2026-12-04: "model-1 does not require RAM
  afaik"; the 2026-12-04 model-1-blocked-by-excluded-runtime-persona-m case): a managed request
  whose registry declaration is `host_ram_bytes: 0` — a MANAGED UNIT that
  explicitly declares zero, which `validateHostRAM` guarantees every unit model
  carries, so the 0 is a declaration that the runtime needs no host RAM, never
  an absent figure — runs beside the exclusion on a card the exclusion neither
  serves nor holds (`zeroRAMSpares`): not the exclusion's own entry card, not
  one of its held cards. The load moves no host RAM the exclusion needs, so the
  blanket rule must not refuse it. A non-zero declaration keeps INV-arbiter-12's
  blanket rule until the deferred "by fit" ruling lands as its own packet. When a request it admits is granted while the host lock is held it logs one
  `lease_event event=host_lock_spared reason=runtime=<unit>` line naming the
  lock holder as owner and the request's owner as requester (2026-11-12,
  CO-18); an ask the card's own rules then refuse logs nothing (2026-11-13).
  A managed request's `unit` is the runtime its job loads (CO-18c, 2026-11-13:
  a `card-a-q6` job named the lane's then-resident `card-a-q5` (retired 2026-11-24), was spared, and its swap emptied
  the card-1 beside an excluded runtime). The card's own turn-taking (warm adopt, flip, the
  flip hold's resident demand, the cool-off's hot model) reads a runtime the
  slot swaps in itself (one outside the exclusion class) as the lane's
  resident (`laneUnit`), so those decisions are the ones the lane's name made;
  the row's role, the claim and the spare read the runtime itself.
  An unnamed borrower, a request that would load or swap a runtime, and
  anything on the exclusion's own card still wait, and an excluded holder never
  yields to the work it spares. The
  spared runtime's own host-RAM prompt cache can still grow while it serves;
  if the host runs out, the kernel kills the excluded unit first. An unleased external
  runtime still up (Comfy) is shut down for an excluded admission, never waited
  for, and external admissions wait while it goes (operator 2026-11-02). A refusal caused by a
  unit no live lease accounts for ships that unit's stop. Renewal reports
  host_ram_priority across cards: an excluded holder yields to stronger demand,
  and when idle to equal demand; an external holder yields to stronger excluded
  demand, and at its job boundary to equal excluded demand past its band's
  wait window; while either stands, an external request for a new job is refused
  `host_ram_busy` on every card (2026-11-13, CO-66). The holder releases only
  after its proven unload (INV-execution-6). An excluded runtime may HOLD other
  cards besides its own entry (models.json `holds_cards`, operator 2026-11-14;
  first used by `excluded-runtime-deepseek` on both GPUs, retired 2026-11-23 — no live
  runtime declares it; `heldcards.go`): its admission waits until
  every held card is empty — no live lease (`held_card_leased`), nothing
  loaded (`held_card_loaded`, whose refusal ships that card's resident stop
  and owes its restore), VRAM floor met (`held_card_vram`) — and never starts
  half-placed. No spare runs on a held card while such a lease is live or its
  unit is not positively stopped. While its claim stands, a request on a held
  card is refused `held_card_owed` when the claim is stronger, equal past its
  band's wait window, or equal while the request would load the card or the
  card's stop has shipped for the claim; a managed holder there yields
  (host_ram_priority) to a stronger claim, or an equal one while parked idle or
  past its band's window, its running job finishing first. A held card's owed restore
  waits while it is held or wanted, then runs the ordinary owed-restore path.
  A runtime with no `holds_cards` is unchanged. A waiting claim of a runtime
  that holds cards keeps its own card and its held cards owed only while every
  one of them is takeable for it (`claimReady`, 2026-11-14: "a cold card with
  work queued" is a fault): no live lease of another requester, or one that
  yields to the claim at its boundary (weaker; equal while parked idle or past
  its band's wait window), or the card's stop shipped for it. While one is busy
  with work the claim cannot take (stronger, or equal and running), the claim
  bars nothing and arms no yield — the waiter bar, `held_card_owed`, the host's
  turn and renewal yields skip it — so its other cards serve other work; when
  that card frees, the work on the others finishes its job and yields by the
  ordinary rules. Every such refusal is
  `host_lock` with its named `why` in the journal. Likewise an EXTERNAL claim
  the host's own admission refuses right now (`hostRAMDecide`: `held_by`,
  `excluded_claim_owed`, a RAM fit) cannot take the card and is skipped at the
  waiter bar (`hostRefusesClaim`, A-idle3, 2026-11-25: external's host-refused P4
  claims kept the empty card-2's P4/P5 jobs off it for five minutes, twice).
  Owner: core/control/arbiter.
- INV-arbiter-13 (2026-11-14, operator: "why would we block something on RAM
  that doesn't need RAM"; "yes fix all of that stuff ram budget"): host RAM is
  admitted by an accounted LEDGER, not by INV-arbiter-12's blanket exclusion,
  for every consumer that declares its need. **Declared needs** are peak host-RAM
  anon in bytes, never page cache: a managed runtime declares `host_ram_bytes`
  in models.json (required and nonnegative for every model with a unit — 0 is a
  declaration that the runtime needs no host RAM, the zero-RAM managed spare of
  INV-arbiter-12; 0 or absent without one; provenance in its `_comment`); an UNNAMED borrower declares
  `host_ram_bytes` in its acquire body (both dialects; recorded on its lease row
  and its waiting claim; a request naming a `unit` never carries it). **The
  ledger is derived state**, rebuilt at every decision from: each card's loaded
  runtime and each live managed lease's runtime not yet loaded (one runtime is
  one holder); each excluded runtime whose unit is not positively stopped; every
  live external lease, together one holder (the external runtime, its
  declarations summed against its slice's anon); the external runtime up with no
  lease, counted at its usage only; and host leases (none today).
  Usage is the holder's cgroup `memory.stat` anon. A holder reserves
  max(0, declared − used); an unreadable usage reserves its whole declaration,
  and an undeclared lease inside the external holder makes the slice's anon no
  measure, so its declared leases reserve in full. **Fit:** a request with need
  n fits iff n + Σ reserved(other holders) ≤ MemAvailable − reserve. A holder
  the grant replaces (a swap's or flip's stopped runtime, a held card's loaded
  runtime, the request's own lease, and for an excluded admission the unleased
  external runtime it shuts down) leaves the sum and its usage returns to the
  available figure. The reserve is ONE host fact, cards.json
  `host.ram_reserve_bytes`, with measured provenance. An excluded managed start
  can explicitly identify free headroom already included in its model's
  declaration (`host_ram_free_headroom_bytes`). Its adjusted host deduction is
  `max(0, reserve - included headroom)`. Other requests and declarations without
  this field retain the full host deduction. An unrelated live external lease
  does not fence eviction on the needed card; unreadable authority on that
  card still fences it. Unknown never fits:
  unreadable MemAvailable, no reserve, a runtime with no figure, an unreadable
  lease row or excluded residency. A declared borrower's admission reserves an
  owed excluded turn only if its entry can advance and its request already fits
  without that borrower. An active coder on the excluded entry is not reclaimable
  memory. The undeclared host-lock and per-card waiter laws are unchanged here.
  **Where it replaces the blanket rule:** an
  excluded admission is refused while an UNDECLARED external lease lives or the
  external runtime is being shut down, by GPU work on a card it needs that no
  lease there accounts for or on another card that no live external lease and no
  warm external runtime accounts for, and otherwise only when it does not fit
  (`host_ram_fit`); the unleased external runtime is shut down only when its
  usage makes the fit (the whole runtime: the credit is its whole measured
  anon) or GPU work holds a card the request needs, and then only its services
  computing on the cards the request needs (2026-11-17: found per card from the
  driver's compute processes and their cgroups under Comfy's slice, the an excluded runtime
  preflight's rule, c2bf72c; a process outside the slice is no eviction, and
  anything unreadable stops nothing; `SetCardEviction`). A DECLARED
  external request is refused on a card a live excluded lease, an excluded unit
  not positively stopped or a held card occupies, while the external runtime is
  being shut down, when it does not fit, or when an owed excluded claim
  (CO-66's host turn) would not fit beside it; never merely because an excluded
  lease holds. The ledger weighs a DECLARED external request only where
  INV-arbiter-12 would refuse it (an excluded runtime holding, loaded or owed,
  or the external runtime being shut down); where the blanket rule admits, it
  is granted exactly as undeclared work is, and it still counts as a holder at
  its declared figure when an excluded runtime later asks: declaring is never
  worse than not declaring (external-61, 2026-11-14). Undeclared work keeps
  INV-arbiter-12 exactly, both ways. Managed
  non-excluded requests keep INV-arbiter-12 (the 2026-11-06 spare included: the
  spared runtime is a ledger holder at its declared figure; the 2026-12-04
  zero-RAM spare included: a managed unit declaring `host_ram_bytes: 0` runs
  beside the exclusion on a card it neither serves nor holds, and needs no fit).
  Card-level rules are
  unchanged. **Priority stays pure:** a renewal yields `host_ram_priority` across
  holders for a pair the ledger weighs (an excluded holder and a declared
  external claim, a declared external holder and an excluded claim) only when
  the stronger claim does not fit and this holder's release makes it fit; equal
  priority never interrupts a running generation (an idle excluded holder still
  yields to equal work, as INV-arbiter-12), external renders finish at their
  boundary. **Journal:** a fit refusal's why is `host_ram_fit need=<bytes>
  reserved=<bytes> available=<bytes> credited=<runtime>:<bytes|unread>,…|-`
  (available includes the credited usage; 2026-11-17) (or
  `host_ram_unknown=<fact>`), one
  `managed_claim` / `external_claim` line per change of outcome or of the
  refusing fact, never of the figures. **Grant record:** the start/switch of an
  excluded runtime carries `host_ram_bytes` = need + the growth reserved for
  every other holder, plus any excess host reserve over expressly shared
  headroom; the execution plane copies it onto the unit's start ticket
  (`shared/spec/system-unit-admission-ticket.json`), and the root preflight
  refuses the start unless `MemAvailable` covers it (the an excluded runtime runtime's root
  preflight, `runtime exclusion/admit`, 2026-11-14; retired 2026-12-07 — the class
  is now empty, the mechanism remains). A composition with no host-RAM probe has no
  ledger: every request is undeclared. Owner: core/control/arbiter (the
  ledger), core/config (the declarations and the reserve).
- INV-arbiter-14 (operator directive 2026-12-14, the P0 root lane;
  docs/an internal design note "The P0 root lane", docs/design/GRACE.md §3.1): after the
  operator's P0 turn (rank 0) finishes and RELEASES the card without yielding,
  the card's root-lane keep-warm hold arms (`rootLaneHoldUntil`, one deadline
  per card) for the card's `root_lane_hold_secs` (default 180 s,
  `arbiter cardRootLaneHold`). Inside the window every requester EXCEPT the
  operator's own root lane (rank 0) is refused `busy`
  (`release=root_lane_hold`) with its claim standing and a bounded retry hint;
  the operator's follow-up (rank 0) is NEVER held by it — it takes the card at
  once. The hold REPLACES the external boundary carry for a P0 release (rank 0 is
  never weaker than anyone, so the rank carry after a P0 release is inert — the
  root window is stricter and longer). It ends early when the operator's next
  P0 grant clears it (the grant is the early end) or when the operator releases
  it through the exported `ReleaseRootLaneHold` seam (the explicit hand-off
  verb's gateway wiring is a follow-up); it never outlives its window. P0 is
  the strongest demand end to end: it never waits (rank 0 ranks first, bars
  every claim) and never ages or becomes due in the queue (INV-queue-3 as
  amended). Owner: core/control/arbiter (the hold), core/config (the knob).
- INV-arbiter-15 (2026-12-17, the restart design note): a config-driven
  resident restart is a CODE-CONTROLLED VERB on the execution plane
  (`Manager.Restart` — drain at the job boundary, restore the card's
  CONFIGURED resident), NOT an arbiter decision and NOT gated by the arbiter.
  The arbiter is TOLD: the demand arrival mints a bounded restart window keyed
  on the (card, unit) pair the demand names (the demand's own unit — never the
  lane-resident collapse, or the gate would be vacuous), and under that window
  the card is CLOSED to a model change: a model-changing demand (a different
  model, or a unit-less borrower) is refused `restart_pending` with its
  durable claim standing (INV-arbiter-11) — the hold STANDS across the restart
  instead of being released like a plain stop. A demand for the restarting
  unit's OWN model passes the gate and lands at the warm adopt the moment the
  unit is back. The window ends at the correlated restart result (the primary
  clear), the TTL backstop (restartWindowTTL, 10 min — the verb's drain bound
  plus margin), or a POSITIVE peer-model report on the card (a departure); it
  never clears at "unit inactive" (the stoprecord law's warning). No flip, no
  stop decision and no stop-record is minted for a restart (the drain proof
  belongs to the plane; `stoppedUnits` keys on arbiter stops, and a restart is
  not one). Re-minting the same (card, unit) refreshes the window's `at`,
  never stacks a second entry. Owner: core/control/arbiter (the record + the
  one gate in grant.go), core/execution/lifecycle (the verb),
  core/control/gateway (the demand route). Pinned by
  `core/control/arbiter/restart_test.go` (the hold pin, the three-restarts
  pin, the plain-stop negative, the TTL backstop and the idempotency fold;
  the gate removal, the window-read removal and the TTL removal each proven
  RED here; the unit-inactive law is structural — one mint site).

## Wire / state

Lease acquire (HTTP 200):

```json
{"action":"acquire","card":"<uuid>","client":"coding","priority":1,"ttl_secs":900,"reason":"interactive coding","min_vram_mb":4096,"owner_pid":12345,"active_job_id":"...","unit":"model-coding"}
```

- `unit` is a DISCLOSED optional addition (2026-10-29 parent decision closing
  the acquire-mapping spec gap; the `profile.state` / `profile.demand` /
  `runtime.wake` precedent): the registered model key the request DEMANDS —
  the MODEL/DEVICE axis declared at the source (exact parity with the retired
  arbiter's `target_unit`,). A demand naming the card's own
  configured resident that is LOADED adopts it — nothing loads and nothing
  stops, so no VRAM floor and no flip apply (/
   "residency itself is not activity"). So does a demand
  naming the lane peer the card has loaded (2026-11-17, R1-d: the host-lock
  spare passed such a job as work on the loaded runtime and the flip then
  stopped that runtime, leaving the card-1 empty beside an excluded runtime, 2026-11-13
  17:06-17:15). An absent `unit` is
  borrower admission (the retired borrower surface — external's
  legacy dialect never sets one) and takes the full cold-swap/flip path. It
  is never a card number or a caller model name (INV-config-5).
- `host_ram_bytes` is a DISCLOSED optional addition (2026-11-14, INV-arbiter-13):
  an UNNAMED borrower's declared peak host-RAM need in decimal bytes (anon peak
  plus margin). Present, the lease is admitted by the host-RAM ledger and
  recorded with the figure on its row and its waiting claim; absent, the
  borrower is undeclared and keeps INV-arbiter-12's blanket exclusion. An acquire
  naming a `unit` never carries it (its model's config declares the figure).
- `batch` is a DISCLOSED optional addition (2026-11-27, 
  R3, O33): the caller's batch hint for its own sequence of calls to the same
  model — `{"id": "<string>", "more": true}`, the closed key set (id/more only,
  additionalProperties:false). `id` is the caller's opaque batch identity
  (display/log only, never keyed on; the wire's id grammar: alphanumerics plus
  -._:, 1-128 chars — a wrong shape is the named rejection, never a silent drop).
  `more: true` is the hint the arbiter's more-gap reads (Request.Batch): while
  a batch with the hint is live, its model stays loaded for at most the card's
  `batch_gap_secs` against a STRICTLY weaker waiter (its next call, while the
  model is still warm, never pays a model load); a stronger or equal waiter
  ships at once — the hint is never a rank. Absent or `more: false` = no
  hint: the R2 rule applies at the job boundary (the card goes to the best
  waiter at once). The chat ingress validates the same shape at admission
  (the chat body's `batch` object rides verbatim in the admitted payload,
  which the execution plane's lease acquire reads back — the acquire is where
  the arbiter sees it, since it rides the job's lease, not its admission).

Release-side restore (INV-arbiter-5, 2026-10-29 completion): the restore
decision is the original's `restore_or_defer` rule — a live release defers its
restore while `flip_ts or acquired_ts` is inside `flip_hold_secs` (the
anti-thrash; the released row is the durable debt and a re-grant over the
un-restored card inherits the ORIGINAL anchor so a borrower loop cannot
out-wait the hold); a provably-dead holder and an elapsed hold restore now.
The restore ACTUATION rides the lease-ending decision record: a restoring
release mints a start claiming no job (wire/runtimegrant.go's documented
on-demand resident load form) and the execution plane restores the resident
"however it was stopped" — an mg3 child materializes (the same-port
handover), a legacy mg3-* unit is started through the sanctioned
`sudo -n /usr/local/libexec/mg3-appctl` path (the resident model's own
`unit` for the configured resident, CO-14; the model's
`unit` fact for a managed-unit peer — the class the an excluded runtime runtime occupied
until its retirement of 2026-12-07, docs/contracts/excluded-runtime.md). The flip's stop executor is the symmetric
half (unit stop for a resident the process did not spawn; the child stop path
otherwise) and emits the same contract state evidence
(`phase=stopped`,`drain_proven`). A deferred release keeps the end-of-lease
stop marker (recorded only — "the retired arbiter never unloaded healthy idle
residency at lease end").

Acquire response — granted:

```json
{"ok":true,"state":"granted","lease_id":"<uuid>","stopped_units":[],
 "yield_priority":null,"yield_reason":null}
```

Acquire response — refused (the state name is the refusal bucket):

```json
{"ok":false,"state":"<REFUSAL>","lease_id":null,"retry_after_secs":<int>,
 "reason": "<the arbiter's own words>",
 "wait": {"card":"<card>","position":1,"ahead":0,"waited_secs":12.0,
          "holder": null | {"role":"<role>","priority":1,"phase":"active|parked","idle_secs":0},
          "flip_in_secs": null | <num>, "starvation_in_secs": null | <num>,
          "card_free_secs": {"earliest": <num>, "latest": null | <num>}}}
```

`reason` (2026-12-10, docs/FINDINGS-card-a-flip-wedge-20261210.md) names WHY
the card refused, in the arbiter's own words — the decision's refusal message
("flip: the card's resident is being stopped", "flip hold", ...). A busy
answer used to reach the queue as a bare cause code (`lease_held`) and nobody
could read a wedge off the queue's own view; the legacy dialect already
carried exactly this (`reason` in legacy_lease.go). Absent when the decision
names no refusal detail. Presentational only: the hold ladder keys on the
state alone.
`wait` (2026-11-02) is present when the refused requester has a waiting claim
recorded on the card: its 1-based rank (priority ascending, then original
arrival), the live managed holder it waits behind and that holder's phase
(`parked` = the holder's job ended and it holds the card for its warm idle
hold; its lease still names the LAST job), the seconds until the idle flip
would yield to this claim by priority (same-or-higher; null otherwise), the
seconds until the claim's band window runs out (W(its priority) minus
`waited_secs`, floored at zero; `queue.band_wait_secs`, 
A.3) and makes it strong enough whatever its priority, and the estimator's
claimable-free window for the card. Numbers are the arbiter's facts; null is
"unknown / not applicable", never a guessed zero.
```json
{"_see_above": "the refusal shape with wait"}
```

Refusal-state taxonomy (callers must act on the named state, never retry in a
tight loop):

| state | meaning | correct caller response |
|---|---|---|
| `busy` (higher-or-equal) | live lease held at equal-or-better priority | wait the holder's bounded TTL/batch; do not spin |
| `busy` (short-TTL retry) | live lease held at worse priority; your claim stands for `refusal_fresh_secs` after each ask | ask again no sooner than the retry hint and inside the freshness window; the holder yields at its next job boundary |
| `busy` (higher_priority_waiter) | stronger same-card work waits (or the equal-priority tie is not yours); nothing was stopped for you | retry after the hint; do not reacquire ahead of that waiter |
| `busy` (resident_demand_pending) | resident-lane work waits and outranks you | retry later; never treat as permanent |
| `busy` (resident_demand_liveness_unproven) | equal-priority resident waits; your liveness is unproven | re-send with a live owner PID, or back off |
| `holder_unproven` | you tried to stop a loaded resident with NO live backing | re-send with a live owner PID or real active_job_id; never spin |
| `owner_unproven` | your claimed owner PID is not a live process | do not retry with the same PID; the owner died; fix lifecycle or drop the claim |
| `host_ram_busy` | host-RAM admission for the exclusion class is blocked or unproven | prove host admission or wait out the exclusion holder; the refusal names host admission, never another borrower (the retired dialect's answer names the live exclusion lease that holds the host, see below) |
| `deferred` (flip_hysteresis) | recent flip with pending same-card resident demand of another job that the borrower does not beat (a borrower's flip only; against an external borrower an equal claim counts only when it wins the tie: a coder turn's, or one past its band's wait window) | retry after `retry_after_secs`; do not force |
| `fenced` (drain_unproven) | an expired/abandoned lease is unreaped while the card's VRAM is unobservable | wait for the reaper or manual recovery; never delete lease state |
| `queue_busy` | an active queue job holds the card at any priority | let that job finish; no priority interrupts it |
| `stop_failed` | the lifecycle wrapper did not stop the resident | ops investigation; fail loud |
| `insufficient_vram` | free VRAM below the effective floor after stop-wait, or unreadable/unproven; a wait, so it leaves the requester's claim standing (2026-11-18) | shrink the floor, or retry later; an unreadable value is a fence, never treated as free |
| `resource_mismatch` / `client_mismatch` | wrong card identity or client rule | fix the request; never alias around exact UUID/BDF |

The retry hint and the claim's life are two numbers with two meanings
(2026-11-11):

- `retry_after_secs` is **when asking again is useful**: do not ask before.
  For every answer that leaves a waiting claim (a refusal through the waiter
  bar or against a holder, the cooperative yield) it is the card's
  `managed_idle_flip_secs` (config's default when the field is absent): the
  earliest moment the arbiter's own answer can change for an idle holder —
  and never more than half the claim's life (`refusal_fresh_secs`), so a
  requester that obeys it asks again while its claim stands (2026-12-01: the
  card-2 carries `managed_idle_flip_secs` 3600 against a claim life of 300 since
  2026-11-28; its answers hinted an hour, the requester came back to a purged
  claim, and the queue held its offers to the card for the hint). The specific hints stay: 5 s while the
  resident is being stopped for you (the flip) and for `holder_unproven` /
  `insufficient_vram`, the earlier of the hold's remainder and
  `managed_idle_flip_secs` inside the flip hold, 10 s for `host_ram_busy`, 30 s for `fenced`, the
  earlier of the remaining cool-off and `managed_idle_flip_secs` for a hot
  resident (the cool-off `busy` leaves the requester's claim like the flip
  hold does, CO-66b 2026-11-13), 0 for the non-retryable `owner_unproven`.
- `refusal_fresh_secs` is **how long the claim stands** after the last ask, and
  nothing else. A requester that still wants the card asks again inside it.
  A claim that aged out is purged by the next decision on its card and, with
  no traffic there, by the reaper sweep (30 s): the purge is the reported end
  of its hold (the `wait_claim … event=lapsed` line, the hold-ended wake that
  lifts the queue's entry hold). The display read purges nothing.

Until 2026-11-11 the first number was the second, so a requester that obeyed
the hint always came back to a purged claim and a wait age that started over.
The flip-hold `busy` ("recent flip with pending same-card resident demand")
is a wait like any refusal (2026-11-13, CO-60): it records the requester's
claim and hints the earlier of the hold's remainder and
`managed_idle_flip_secs`. Until then it hinted the remainder, up to
`flip_hold_secs` (600, past the claim's 300 s life), and recorded no claim.
The managed idle-flip threshold's default (30 s) has one owner,
`config.ArbiterBounds.ManagedIdleFlip`, which the slot's park grace reads too.
The resident demand that holds an EXTERNAL borrower's flip is demand that
would take the card itself (2026-11-18): a stronger claim, or an equal one
that wins the tie (a coder turn's, or one past its band's wait window). An
equal job with no session yields to the external claim ("Who gets the card",
rule 4), so it holds no flip: counted, it left the card to nobody (01:07 to
01:15 that night the card-2 stood empty for 8.5 minutes, the claim answered
`flip hold` for the jobs that were answered `higher_priority_waiter` for it).

Lease renew (HTTP 200). Renewal preserves the current lease and reports yield as
soon as stronger same-card work waits:

```json
{"action":"renew","lease_id":"<uuid>","ttl_secs":900,"lease_phase":"active",
 "active_job_id":"..."}
→ {"state":"renewed","yield":true,"yield_priority":2,"yield_reason":"higher_priority_waiter","demand_wait_secs":120}
```

`demand_wait_secs` present only while a fresh demand exists; it is the wait age from the demand's wait-start anchor.

Every yield a renewal reports is provable from the journal (2026-11-11): one
`lease_event card= owner= role= priority= event=yield_advised reason= job=
demand_owner= demand_priority= demand_unit= demand_wait_secs= held_secs=` line
per change of (job, reason, demand owner) on that lease, never one per
heartbeat, for managed and external holders alike. `reason` is the renewal's
`yield_reason`; `job` is the job the renewal names (empty for a park). It
replaces `external_yield_advised`.

The journal names changes, never state (2026-11-12, CO-12). Every decision an
external requester gets (granted, yielded, any refusal, `host_lock` and
`fenced` included) is one `external_claim card= requester= priority= outcome=
holder= holder_priority= holder_idle_secs= host_ram_bytes= why= rule=` line per
change of outcome, of the refusing fact, or of the rule (2026-11-26,
 — a change of regime, a leaver mark cleared,
a cool-off expired, is a line like a change of outcome); a
waiting claim purged for age is one `wait_claim card= owner= job= unit=
priority= event=lapsed withdrawn= stood_from= last_refresh= lapsed_at=` line,
and its requester's next poll logs again. Together they give every wait as
[first poll, last poll + claim life]. A managed requester's acquire that does
not take the card is one `managed_claim card= owner= job= unit= priority=
outcome= why= rule= holder= holder_priority=` line per change of (job, outcome,
why, rule) — the rule (2026-11-26) is the
warm-hold regime the answer was decided under, its first space-word (`release`,
so `release=batch_done` and `release=batch_gap` never split lines on moving
figures) — and one `outcome=granted` line when that wait ends in a grant
(2026-11-13, CO-66); the requester is the (owner, job) pair, so a slot asking
for several queued jobs under one lease logs each job's wait once, and a job
whose claim is withdrawn or lapses starts a new wait; `why` is the fact that refused it where the decision
names one (the host lock's: `held_by=`, `excluded_loaded=`,
`excluded_residency_unreadable`, `external_lease_live`, `external_evicting`,
`gpu_work_observed`, `excluded_claim_owed=`), else the refusal's own message
quoted (`why="flip hold"`, `why="flip cool-off: …"`, 2026-11-17: the bare
`busy` of both read `why=-`); `-` on a grant or a refusal with no message. `rule`
is the decision's RULE (2026-11-26, : a batch
job's end earns no warm hold — the card goes to the best waiter at once unless
its caller said `more: true`, then at most the card's `batch_gap_secs` against
a strictly weaker waiter): `release=batch_done` (the holder left as a batch
leaver — its last job batch, its model's queue empty — and the card's handoff
defers nothing; a holder that PARKS after such a job is a batch leaver for as
long as the park lasts, marked at each of its job-less renewals, so an equal
claim takes the card at the holder's next renewal instead of after the
idle-flip window: until 2026-12-02 the mark was set at a release only and the
claim waited that window, 30 s on the card-1 and the park's whole 300 s on the
card-2), `release=batch_gap` (the holder's `more: true` hint armed the
gap hold: the model stays loaded for at most `batch_gap_secs` against a strictly
weaker flip), `release=interactive_hold` (the interactive regime: an
interactive turn's warm holds — the idle-flip window, the flip hold, the
restore grace, the release-side flip-hold defer — stand; this is also the
record where a holder row is already gone but no leaver mark stands),
`release=cooloff` (a flip cool-off stands for the resident's hot model; a
stronger waiter may take the card through it, the window keeps standing for
its remainder), `release=rank_gate` (the rank gate stands: a unit-less external
requester may not flip the resident over a standing coder claim of strictly
stronger rank, 2026-12-16); `-` where no release rule governs (a free card, a VRAM fence,
the host lock). A grant carries the rule on its Result the same way (`Rule`),
captured before the batch-leaver mark's grant-side clear. The
`external_claim` line's `why=` is the same fact by the same rule
(`decision.go` `decisionWhy`, 2026-11-17: a External claim held by the cool-off or
the flip hold logged `why=-`). On a grant that weighed host RAM the `why=`
carries the admission's fit line (`host_ram_admitted need=… reserved=…
available=… credited=…`; `host_ram_undeclared_need=0` where the request took no
fit), so a grant is as readable as a refusal (2026-12-11, AA-6). A grant whose
runtime decision record cannot be completed is refused `runtime_record_invalid`,
never answered granted-without-record — the grant IS the record (2026-12-11,
AA-6). The record is built and validated ONCE, before the first handoff
mutation (`applyGrant` → `buildGrantRecord`), and the refusal carries the
UNDERLYING validation reason (the card names no mintable runtime; the card is
unregistered; a START/SWITCH runtime the registry cannot mint — not the card's
serve set and not a declared model; or the record's own `Validate`). A refused
grant erases NO prior obligation — the owed restore, the batch-leaver mark, the
flip anchor and the yielded holder all stand — and a failed lease-row persist
rolls the grant's own handoff back (the independent, proven dead-holder store
deletes stand). STOP records are exempt from the membership boundary: a stop
names the runtime that holds the card and carries no start authority
(2026-12-12, review blocker 4). There is no per-acquire or per-reap
classification line (`class_eval`, `reap_eval` are gone); the decision a
classification leads to is its `lease_event` line.

Lease-lifetime ownership (2026-11-01, D5 resolved as actor-owned per the old
system's precedent): the holder owns its lease's lifetime — it acquires,
heartbeats and releases at its own job/batch boundary — and a job-terminal
event never releases a lease the actor still holds (warm/parked standing
leases included). Only a provably dead holder loses its lease to a job-end or
sweep reap (INV-arbiter-8: the recorded identity is gone/reused, or renewal is
stale past the heartbeat-timeout bound). A renewal of a RELEASED row is refused
`owner_unproven` — the named "nothing is held" answer (lane-a D1): a released
row persists only as the flip-hold anchor (INV-arbiter-5) and renewal never
re-animates it or refreshes its TTL; the owner re-acquires (a fresh grant mints
a fresh row). Nor does a job leaving the wait end a lease (2026-11-11): the
queue withdraws an exclusion-class demand row through the demand-only
withdrawal (`WithdrawDemand`, RecordDemand's other half), which withdraws that
(client, job) claim and nothing else. The row's owner is the live excluded
holder, whose next lease can name the very same job; a withdrawal through
release ended that lease and shipped a stop against the start it had just
admitted.

THE ARBITER'S OWN STOP ENDS THE CLAIM AT THE STOP (2026-12-16): the warm-window
law protects a lease a live actor still owns for the warm window — a PLAIN
failed run keeps it. It does NOT protect a lease whose unit the ARBITER ITSELF
stopped: the stop ended the lease's raison d'être, so the job-terminal seam
(`ReleaseJob`) releases the stopped unit's standing lease at its terminal
WITHOUT the provably-dead guard, and the release body withdraws the stopped
unit's (client, job) claim (`withdrawClaim` + `noteHoldEnded`), so the card is
grantable to the waiter the stop was made for AT the stop — never outlived to
a dead-reap (`reap reason=dead`). The key is the arbiter's OWN stop of the unit
(its stop-record, `stoprecord.go`), minted at every actuated stop site and
cleared at the unit's next grant on the card; it is NEVER keyed on "unit
inactive" or "run failed" alone — a plain failed run with no arbiter stop keeps
its warm-park lease (INV-arbiter-8's guard stays verbatim for every
non-stopped unit). The record is bounded state (`stoppedUnits`, cleared at the
unit's next grant, expired at `stopRecordTTL`). The execution half is the
boundary's no-park guard (`core/execution/slot/boundary.go`: a failed run
carrying the stop's grant identity — `wire.Err.IncidentID` — never parks;
docs/contracts/execution.md INV-execution-20a). Owner: core/control/arbiter +
core/execution/slot.

Lease release:

```json
{"action":"release","lease_id":"<uuid>"}
→ {"state":"released","restore":"deferred"}
```

Runtime decision record (the grant — D15 `runtime.grant`, a DISCLOSED wire
addition; `core/wire/runtimegrant.go`). The grant IS the arbiter's
decision record: the start/stop/flip decision the arbiter mints at its
grant/release decisions (INV-arbiter-4/5) and the execution plane's
grant-gated start transactions consume (INV-execution-5/6). It reaches the
execution plane through the production glue — the gateway's lease paths
forward every decision into the listener's outbox (Options.DecisionSink;
`d1cd45a`) — and rides the
control→execution D15 stream (acked like every frame, retained for the
reconnect's retransmit; a sink error is a delivery status, never a lost
decision). Recording demand NEVER mints one — a recorded demand
is not a grant (INV-arbiter-11/12; the demand-only entry point's rule).

```json
{"kind":"runtime.grant","entry":"<chain-entry>","runtime":"<model key>",
 "decision":"start|stop|switch","grant_id":"<uuid>","job_id":"...",
 "expires_at":<unix secs>,"stopped_units":["<model key>"],"host_ram_bytes":<bytes>}
```

- `host_ram_bytes` (optional, 2026-11-14, INV-arbiter-13) is the host RAM the
  ledger admitted an excluded runtime's start/switch against: its need plus the
  growth reserved for every other holder. The execution plane copies it onto the
  unit's start ticket. Absent on every other record.

- `runtime` is the entry's RESIDENT runtime from the registry (config truth —
  never a caller model name); for a peer swap the record names the peer's
  REGISTERED key as `runtime` and the stopped resident in `stopped_units` —
  the an excluded runtime flip: entry = the card-1 chain entry (the card-2's until 2026-11-14),
  `runtime: excluded-runtime-persona-m`, `decision: switch`, `stopped_units: ["card-1-model-q"]` (the card-1's resident), still config truth and
  never a caller model name; `stopped_units` names what a switch stops (the
  flip: stop A, start B is ONE grant family — one grant identity, one
  consumption). Since 2026-12-10 (docs/FINDINGS-card-a-flip-wedge-20261210.md)
  a `stop` record names the runtime that HOLDS the card, not the configured
  resident by reflex: a flip's stop takes the flipWarrants precedence (the
  loaded runtime, else the winner's role, else the resident), the release-side
  stop names the released holder's own row role, and a plain start/switch
  names the runtime the grant lands on (the requester's lane). The 2026-12-10
  wedge: a stop record naming the resident while a loaded peer held the VRAM
  stopped nothing, the peer stayed loaded and the flip re-fired every 5 s for
  ten hours — the decision knew the loaded runtime was the unit to stop; only
  the record disagreed.
- a start/switch record carries its grant identity + expiry (an unexpired
  check needs an expiry; a record without them is authority nobody can hold —
  it is never minted); a `stop` record carries no grant window.
- the cooperative-yield outcome's retry hint is the one every waiting answer
  carries (see "The retry hint and the claim's life" below).

GPU status read (`GET /api/gpu/status`) is the read-only lease status
projection — the switch's idle-boundary evidence (an internal design note §2(c)).
Its response shape is pinned in docs/contracts/gateway.md "GPU status read";
its source is this package's open-lease enumeration
(`core/control/arbiter/status.go`): every persisted lease row that is not
a released one, each carrying its live-owner proof (INV-arbiter-1; unproven
owners are FLAGGED, never hidden and never invented — a released flip-anchor
row is not an open lease, and an expired-but-unreleased row is). The read is
side-effect-free, and a failed store read is an error the caller fails closed
on — never an empty list that would read idle. The same read names the
external claims (`ExternalClaims`, SE-11): every row that names no unit (the
yield law's external requester; the arbiter never asks who it is) — a holding
open lease, or a live waiting claim that holds no lease yet (not withdrawn, not
past the card's refusal-freshness window) — with its priority and the anchor the
arbiter keeps for it (a holder's first take of its current job, `created_at`;
a waiter's original arrival), which no heartbeat or refresh moves.

TTL bounds: `min_ttl_secs`, `max_ttl_secs` (the lease is expired past `max_ttl_secs` and never an open-ended grant).

Card lock surface (D25 in `arbiter/PLAN.md`, an internal design note — the
operator's `mg3-lock` pin): `SetCardLock(card, unit, reason) CardLockView`
pins the card to a registered model key (one lock per card; it replaces a
standing lock, a same-unit re-lock refreshes since/reason),
`ClearCardLock(card) (CardLockView, bool)` releases it (`ok` false when none
stood — the idempotent no-op the gateway answers `released:false`),
`CardLockView(card) CardLockView` reads one card (the zero value, `Card`
empty, when none stands) and `AllCardLocks() []CardLockView` reads every
standing lock in card order; `CardLockSummary() string` joins every standing
lock's reason with `"; "` for the queue overview's `queue_lock` field (the
empty string = none, the overview reports null). `CardLockView{Card, Unit,
Reason string; SinceUnix float64}` is the wire-shaped read; `reason` is the
operator's `<ENGINE>-LOCK` word (display only, INV-config-5). The state is
in-memory (like the standing drain: it ends at a control restart) and an
enforcement state, not a lease (no PID, no TTL, no job; it never appears in
`OpenLeases`), and it is set and cleared ONLY by this surface — the gateway's
`/v1/card/lock` route (docs/contracts/gateway.md) is the one door. Enforcement
points (all under the arbiter's own lock, reading the lock state only, never
the plane's residency profile): the `grant()` gate (after the waiter bar,
before the warm-adopt/flip section) refuses a non-lock unit `card_locked`
(mapped to wire `busy`, `refusalstate.go`) while same-unit and unit-less-on-
the-locked-unit work pass (I9: the lock never deadlocks its own card and never
reaches the other card); `flipWarrants` bars every flip on a locked card
(except to the locked unit, which is the resident's own demand and never a
flip); and the restore paths (`takePendingRestore`, `restoreStart`) suppress
a resident restore whose target is not the locked unit (the suppressed debt
stays pending and fires after the unlock; the lock creates no new restore
debt). A `card_locked` refusal is a standing claim (INV-arbiter-11): its
`why=` names the lock ("card locked: `<unit>` pinned (`<reason>`)"), so the
journal line and the queue's entry-hold `hold_detail` carry the lock's
substance, and the queue overview's `queue_lock` field carries its word.

Restart-window surface (INV-arbiter-15, the restart design note,
`core/control/arbiter/restart.go` — the config-driven resident restart):
`NoteRestartDemand(card, unit, model, epoch, now)` mints the bounded window
(the route's call at the demand arrival — the ONE mint site; a re-mint of the
same (card, unit) refreshes `at`, never stacks), `NoteRestartResult(card,
unit, ok, epoch, now)` clears it at the correlated result (the primary clear;
a mismatched or missing window is a refused no-op), and the read
`restartPending(card, req, now)` answers the grant gate: a model-changing
demand (a different `req.Unit`, or a unit-less borrower) on a card whose
restart window stands is refused `restart_pending` with its claim standing and
`Rule "release=restart_pending"`; a demand for the window's own unit passes.
The window ends also at the TTL backstop (`restartWindowTTL`, 10 min) or a
positive peer-model report (the card is no longer the restarting unit's card —
a departure, the same clear a peer start spends); it never clears at "unit
inactive". Every path is under the arbiter's one lock; the journal carries
`restart_mint` / `restart_result` lines through `leaseEvent`. Pinned by
`core/control/arbiter/restart_test.go`.

## Who gets the card

One rule set, in the order it is applied (operator rulings 2026-10-31,
2026-11-01, 2026-11-09, 2026-11-11). "Claim" is a standing waiting claim on
that card; "external" is a requester that names no runtime (`unit`).
Before the rule set runs, the grant path carries the gates that sit ahead of
it: the waiter bar, the operator card lock, and — ahead of the warm-adopt
cool-off — the restart-pending gate (INV-arbiter-15, the restart design note,
`core/control/arbiter/restart.go`): while a restart window stands on the
card, a model-changing demand (a different model, or a unit-less borrower) is
refused `restart_pending` with its claim standing and the hold STANDS across
the restart instead of being released like a plain stop; a demand for the
restarting unit's OWN model passes to the warm adopt. Pinned by
`core/control/arbiter/restart_test.go`.

1. **A running job is never interrupted.** Every hand-over happens at a job
   boundary: the holder's renewal reports the yield, the holder finishes its
   job and releases.
2. **A stronger band always wins at the job boundary.** A holder whose renewal
   sees a strictly stronger claim of another requester is told to yield
   (`higher_priority_waiter`; `host_ram_priority` for the exclusion class).
   Nothing weaker then takes the card past that claim: a request for a new job
   is refused `higher_priority_waiter` while a strictly stronger external claim
   stands, on a free card, on the requester's own row and behind a flip, and it
   stops no resident. (The queue orders its own jobs; its claims are not
   weighed against its own slot's next job.) One exception (2026-11-17,
   R1-b; operator 2026-11-14: "I never want to have either card idle if
   there's work queued for both of them"): a claim the flip cool-off keeps off
   the card (its work would flip the loaded resident, and stronger work kept
   that model hot inside `flip_cooloff_secs`) does not bar a request that runs
   on the loaded model itself (it adopts the resident and names the loaded
   runtime: nothing loads, nothing stops). That work runs; the claim takes the
   card at a job boundary once the cool-off ends. The cool-off is kept per
   band: weaker work on the hot model never ends a stronger band's cool-off,
   so this exception causes no flip the cool-off would have refused.
   Amendment (2026-12-06, operator: "a p5 has to give much more time cooloff
   (and used to) to a p1 before a p5 takes it after a p1 last turn ended"):
   the R1-b exception is a claim about a FLIP, not a licence for strictly
   weaker work to adopt. A request that ADOPTS the hot resident (names the
   loaded runtime, nothing loads, nothing stops) is weighed against the same
   cool-off as a flip: a strictly weaker requester is refused `busy`
   (`release=cooloff`) with its claim standing while a stronger band kept the
   model hot, and runs when the window lapses. Equal-or-stronger work is never
   held. The live failure (2026-12-06 17:19:46, the card-2): the warm-adopt path
   checked no cool-off at all, so a P5 `root-work` job took the card the second
   a P1 coder turn ended, ran 24 s, and the coder's follow-up waited 23 s and
   paid a 105 s cold prefill (the card-2 has no KV tier: every displaced KV is
   lost). Pinned by `TestTheResidentWorksThroughTheFlipCooloff` (amended) and
   the cool-off's other pins, clock-advanced past the window where the test is
   about a different rule.
   The cool-off an EXTERNAL requester waits out is the coder's (2026-11-18;
   operator 2026-10-29: "a P1 coding job should not yield to a P2 external"):
   only a coder turn (a job that carries a conversation session,
   `coderturn.go`) keeps the model hot against it. A stronger job with no
   session hands the card over at its boundary, so nothing weaker starts past
   the external claim behind it (00:04-00:10 that night: after two P1 market
   reads with no session the cool-off held External's P2 claim and the
   resident's P5 work ran past it for 3.6 minutes). A managed unit that would
   swap the model still waits out every resident activity.
2b. **A cross-runtime handoff waits the cool-off window (the cross-runtime
   grace, operator 2026-12-09).** The flip cool-off bars only STRICTLY weaker
   requesters; an EQUAL-priority job of a DIFFERENT runtime that would flip the
   loaded one gets no wait from it. On the card-2 (OCuLink / PCIe x4) a model
   reload is measured at ~81 s, so a zero-wait flip of a runtime that just
   served interactive work is a cost the switch cannot justify: the 2026-12-09
   00:28 incident had a P1 model-1 job flip the hot P1 model-s resident with zero
   wait, and the coder's follow-up 21 s later (just over the 20 s tool gap)
   paid an 85 s wait and a 67 s reload back. The grace fills exactly that gap:
   a managed request naming a runtime OTHER than the loaded one, at equal-or-
   weaker priority, is refused `busy` (`release=cross_runtime_grace`) with its
   claim standing while the loaded runtime's own last INTERACTIVE activity is
   inside the card's `flip_cooloff_secs` window; the window is the card's own
   cool-off knob (120 s on both live cards — above the measured reload), so a
   wrong flip costs more than the wait. It never holds: the loaded runtime's
   OWN work (a request naming the loaded runtime — an adopt or a flip-back),
   a STRICTLY stronger requester (the model-switch economy switches at once),
   or a unit-less external borrower (external's law: the cool-off above owns
   that case). It defers to a standing cool-off — when the flip cool-off
   already refuses the requester (strictly weaker), its own `why=` line is the
   answer and the grace adds nothing. The anchor is the loaded runtime's own
   last interactive activity (`unitActivity`, per card and runtime), never a
   foreign runtime's: a peer's work never extends the window it waits behind
   (the original's 2026-10-18 ruling). The refusal's `retry_after_secs` is the
   remaining window; the grace is bounded, never a park. Pinned by
   `TestEqualPriorityCrossRuntimeFlipWaitsTheGrace`,
   `TestCrossRuntimeGraceLapseLetsFlipShip`,
   `TestStrongerCrossRuntimeDemandSwitchesAtOnce` and
   `TestExternalBorrowerKeepsTheFlipCooloff`.
 2c. **The rank gate: a unit-less requester never flips the resident over a
   standing coder claim (operator 2026-12-16).** The 2026-12-14 rank model
   (`rank = priority*10 + external*5`, `llmbatch.go`) is enforced on the
   release-carry path but was NOT on the acquire/flip path: a unit-less
   external requester flipped the card's resident over a standing equal-band
   coder claim (live 2026-12-16: twelve external-requested flips in 90 min
   while P1 coders queued; the coder escaped only via the 300 s turn bound).
   The operator's law: a same-priority external never offsets a coder and a
   coder never yields to an external at the same priority — with the queue
   non-empty the decision is priority + grace, not whoever's model is loaded.
   The gate (`grant.go`'s resident-flip branch, after the flip hold and before
   the stop) refuses a unit-less request whose rank is WEAKER than a standing
   coder claim's (`externalFlipBlockedByStrongerClaim`, the claim ledger read
   WITHOUT the freshness filter: a coder claim that still stands is demand the
   flip must not run over, however old — the incident's external requester
   out-polled the coder's claim and the waiter bar failed open on it). The
   refusal is `busy` (`release=rank_gate`) with the external's claim standing
   (INV-arbiter-11) and NO stop decision shipped; the coder proceeds on its
   own dispatch. It is the flip path's backstop: the waiter bar (`tieRefused`)
   already refuses an equal-band external over a FRESH coder claim with
   `higher_priority_waiter` before the flip is reached. A strictly stronger
   external (P1 over a P2 coder claim) and a card with no coder claim are
   unaffected. Pinned by `rank_gate_test.go`.
3. **Inside a band the card stays with the batch it is running.**
   - An external batch: an external holder that goes on to its next job (a
     renewal naming a new job, or one job id ridden past the 300 s turn bound)
     does not yield to equal work. Between two leases of the batch the card
     does not go to equal queue work while an external claim stands on it.
   - An LLM batch: a managed holder whose job is not a coder turn does not
     yield to an equal external claim while another equal claim for its own
     runtime stands (the queue's claim for its next job). Its next job joins
     the lease it holds. With nothing of its runtime queued behind it, it hands
     the card to the equal external claim at its boundary — but ONLY once the
     card's external boundary grace has run since its boundary moment (the
     renewal naming no job or a new job; the card registry's `external_boundary_grace_secs`, 60 s on the card-1 and 120 s on the card-2,
     the operator's 2026-12-13 ruling, `cardExternalBoundaryGrace`,
     `boundary_grace_test.go`) AND no P1 coder/chat claim stands — the
     earlier 2026-11-09 "nothing queued behind it" hand became a grace hand
     (the same 2026-12-13 ruling supersedes the "2026-11-25 band-1" reading
     below: an equal external claim is owed the managed boundary only through
     the coder hand or the grace, never through the band window). A card it
     has released is that claim's: a job of its runtime arriving in the gap
     does not take it back.
4. **A coder turn is the one exception.** A coder turn is a managed job that
   carries a conversation session. At equal priority it takes the card when the
   current job ends (the holder's boundary renewal reports
   `same_priority_waiter`), and an external request does not take the card past
   a coder turn's waiting claim. A running coder turn keeps its grace against
   equal claims. A queued coder/chat claim of ANY managed non-coder holder is
   owed at its boundary AT ONCE — no period check (operator 2026-12-13,
   `managedBoundaryDemand`, `boundary_grace_test.go`): it is the one hand the
   external grace never holds.
5. **An idle card is nobody's batch.** A managed holder that is in no job (its
   warm park) for `managed_idle_flip_secs` yields to a same-or-stronger external
   claim (`idle_flip`), and to any external claim past its band's wait window
   (`W(its priority)`).
6. **A requester's own claims are its batch, never its competitor.** A claim
   whose requester is the holder's own (the client a `gpu-<client>-<12hex>`
   lease id names; any other id is its own requester) arms no yield against
   that holder: not the stronger-band yield, not the boundary yield, not the
   turn bound. It counts against everyone else.

Bounds, each with one owner:

- **How long a claim stands:** `refusal_fresh_secs` (per card) after its last
  assertion, then it is purged. A claim is asserted by an acquire that is not
  granted, by the queue's own signal for each queued job (refreshed every
  60 s), and by nothing else.
- **How long a batch can keep equal work waiting:** the claim's band window,
  W(its priority) from `queue.band_wait_secs` (INV-queue-6, read through
  `config.Registry.BandWaitSecs`; until 2026-11-25 the one starvation bound,
  `starvation_limit_secs`). A claim whose ORIGINAL arrival (`created_at`) is
  older (`claimStarved`) is owed the card at the holder's next job boundary
  like a coder turn, and a queue job that old passes an equal external claim
  — except that an external claim at band 1 is never owed the card against
  managed band-1 work (operator 2026-11-25: "P1 LLM always beats External";
  `externalClaimStarved`). The exception now reaches EVERY managed boundary:
  a managed non-coder holder's boundary owes an equal external claim only the
  coder hand (rule 4) or the external boundary grace (rule 3), never the band
  window — operator 2026-12-13, "the fairness doesn't apply to external"
  (`managedBoundaryDemand`, `boundary_grace_test.go`). The band-window
  starvation stands for the weighings it always stood for: the external
  holder's own boundary (group.go), the idle-flip rule, the host lock
  (hostturn.go) and the held cards (heldcards.go); the acquire waiter bar's
  starvation reading (decision.go externalStarved) is unchanged.
  The host lock does not hide it: an excluded claim that old on ANY card is
  owed the host at an external holder's next job boundary (CO-66).
  A refresh never moves the arrival; a purge loses it.
- **How long one job id can ride a lease:** the 300 s turn bound for an
  external holder (past it, a same-job renewal is a boundary), measured from
  the job's first take on the lease (`created_at`, re-stamped only when the
  row's job changes; a release + re-acquire of the same job id keeps it). A
  renewal naming another job that is answered without a yield records that
  job on the row (CO-66b, 2026-11-13): it is one boundary, and that job's
  later renewals are heartbeats until its own turn bound. A renewal answered
  with a yield records nothing.
- **When a `busy` answer can change:** only when a hold on that card ends — a
  lease released or reaped, a waiting claim withdrawn or lapsed — or at the
  answer's `retry_after_secs`. The arbiter reports each such end to the
  composition (`SetHoldEnded`, CO-9 2026-11-13; a renewal, a claim refresh or
  a grant is not one), and mg3-control's queue holds its offers to the card
  until then instead of re-asking on a clock.

### How an external requester keeps its whole queue visible

mg3 sees of an external queue exactly the claims that stand. To be scheduled
as a batch, and to be owed the card by its band window, a requester:

- keeps **one lease id per pending job per card it wants** and uses it for
  every ask for that job (the claim is keyed by lease id and job id; a new id
  is a new claim with a new arrival time);
- asks again **inside `refusal_fresh_secs` of its last ask** for as long as the
  job still wants the card, and no sooner than the refusal's
  `retry_after_secs` (the hint is the earliest useful moment, not the cadence:
  a queue of many pending jobs need not ask for each at every hint);
- **withdraws** a job that no longer wants the card with a `release` naming its
  lease id and job.

- **names its next job when it releases** (the retired dialect's `release`, see
  below): the arbiter records that job's claim in the same decision as the
  release, so there is no moment at which the card is free and the batch
  invisible.

A claim that goes quiet for `refusal_fresh_secs` is gone, and with it: the
card's protection against weaker work (rule 2), the batch (rule 3: the next
equal queue job takes the card), and the wait already served (the band window
restarts at the next ask).

### The render lane's claims (-C.5, INV-queue-26)

A render job registered with the queue claims its card through the gateway's
render lane (`core/control/gateway/render_lane.go`), in-process, through the
same decision->sink seam as every lease call (`Server.callArbiter`: a grant's
runtime decision, the resident's stop, reaches the execution plane). The
claim is an ordinary external one (it names no `unit`), so every rule above
applies to it unchanged; what it fixes is identity and cadence:

- **Owner `render:<job_id>`**, stable per job: every retry of the job's offer
  asks under that owner, so the job has one claim and one arrival however
  often it is refused, and its band window runs from its first ask. The
  client is the executor (named in the request's reason and the journal; the
  owner carries no mint, so `requesterOf` is the owner itself: one job, one
  requester). `owner_pid` is mg3-control's own process: the lane holds the
  claim on the executor's behalf, and a control restart leaves it unproven
  until the lane re-asks (a progress post renews, and a renewal refused
  `owner_unproven` re-acquires under the same owner).
- **The request** is the legacy route's acquire, filled as: card = the entry
  the queue offers, priority = the job's admitted band, ttl = the card's
  `heartbeat_timeout_secs`, `min_vram_mb` and `host_ram_bytes` = the
  registration's, `active_job_id` = the job id, unit empty.
- **Answers:** granted -> the executor's slot gets the job; `insufficient_vram`
  or `resource_mismatch` -> the job cannot fit there and the queue's walk
  tries its next card; any other refusal -> the job stays queued (the claim
  stands as waiting demand and the queue's next pass asks again).
- **Heartbeat:** each progress report renews the lease (phase active, ttl the
  card's `heartbeat_timeout_secs`, the job named). A job with no report for
  that long is failed `render_stalled` and its lease released.
- **Handover:** at a render job's end the lease is released, or, when the
  queue's next job for the card is a render job of the same executor, kept
  for the card's `managed_idle_flip_secs` and renewed naming that job (a renewal
  the arbiter answers yielded or refused ends the park: the lease is released
  and the job asks under its own owner). A park nobody takes is released at
  its deadline.

### The retired dialect (`POST /api/gpu/lease` with a `resource` block)

The retired arbiter's lease dialect is served as-new for its deployed client
(`core/control/gateway/legacy_lease.go`; the gateway owns the projection,
this contract owns the meaning). Three things are fixed here (2026-11-11):

- **The refusal `state` is the retired arbiter's word, never an internal
  bucket.** One mapping serves both dialects (`arbiter.WireState`): `busy`,
  `queue_busy`, `host_ram_busy`, `insufficient_vram`, `deferred`, `fenced`,
  `holder_unproven`, `owner_unproven`, `stop_failed`, `resource_mismatch`, and
  `other` for an internal error. Until then the route sent `priority_low`
  (the retired `busy`: a live lease at equal-or-better priority), `host_lock`
  (the retired `host_ram_busy`) and `higher_priority_waiter` as a state (the
  retired `busy` with that reason; the `reason` field still carries it).
- **A `host_ram_busy` refusal names who holds the host.** `held_by` and
  `held_priority` are the live exclusion-class lease's runtime key and admitted
  priority, on whichever card that lease sits: a refusal on one card caused by
  the exclusion on the other still names it. With no live excluded lease
  behind the refusal (unproven admission: a unit that kept the RAM past its
  lease, observed GPU work) they are the requested card's own facts, as for
  every other refusal. INV-arbiter-12's "never attributed to another borrower"
  is about not blaming an external borrower; a managed runtime that holds the
  lock is the truth.
- **A release may name the releaser's next job:**

```json
{"action":"release","lease_id":"gpu-<client>-<12hex>","resource":{…},
 "next":{"lease_id":"gpu-<client>-<12hex>","priority":2,"job":{"id":"84098"}}}
→ {"ok":true,"state":"released",…,"next_recorded":true}
→ {"ok":true,"state":"released",…,"next_recorded":false,"next_error":"next_priority_invalid"}
```

  `next.lease_id` is the id the requester will acquire with, `next.job.id` the
  job id its acquire will carry (a JSON string or number: both forms name the
  same job). The claim is exactly the one a refused acquire for that job would
  have recorded: unit-less, standing for `refusal_fresh_secs` after this
  assertion, its arrival kept if it already stood, consumed by its own grant,
  withdrawn by a release naming it. A release never fails because of `next`:
  the release is answered as without it, and `next_error` names why nothing
  was recorded (`next_malformed`, `next_lease_id_invalid`,
  `next_priority_invalid`, `next_card_unknown`, `next_claim_withdrawn`,
  `next_not_durable`). A release that carries no `next` answers neither field.
  The claim is its requester's batch: it never counts against a lease that
  requester holds (rule 6).
- **Three answers have no word in the original, and stay.** `next_recorded` and
  `next_error` (the release's `next`, CO-62, built for this dialect's client)
  and the state `other` (an internal error, never a guess at a retired word).
  The dialect's one client is external's, outside mg3: what it does with them is
  its own to carry, and the route keeps them (verified
  2026-11-13 against the pre-rewrite source: every other state word is the original's).

## Provenance

Derived from the original's (`the pre-rewrite source/`) an internal design note §2 (preemption, refusal-state self-
heal table, flip hysteresis + anchor inheritance, dead-owner reap, cooperative
yield), an internal design note (one ownership contract per
card, Q6/Q4 lifecycle + drain, coder harness routes),
an internal design note (card-local demand, VRAM floor),
backend/gpu_arbiter/README.md (lease API, VRAM-verified grant, deferred
restore, demand signal), an internal design note (strict priority at both
boundaries).

- Amendment (2026-11-02, the external starvation bound): the yield law's
  "lower-priority external demand waits out the park" is bounded by the band
  window the scheduling law allows (the queue's `band_wait_secs`, W(the
  claim's priority), INV-queue-6; the single `starvation_limit_secs` until
  2026-11-25). An external claim whose original arrival (`created_at`) is
  older than its window is strong enough to flip an
  IDLE managed park (the idle-flip rule's same-or-higher clause), whatever its
  priority; ACTIVE managed work is still never taken. Rationale: a P2 render
  waited unbounded behind a P1 park refreshed every ~85 s by a coder session.
  Every external claim decision is logged on outcome change
  (`external_claim …`). Pinned by TestStarvedLowerPriorityExternalFlipsAnIdlePark.

- Amendment (2026-11-09, the coder's grace is the coder's): the 2026-10-31 and
  2026-11-01 rulings ("Coder P1 vs External P1 — coder always wins"; "external
  finishes its job and yields to same prio, but coder keeps grace") belong to a
  CODER TURN: a job carrying a conversation session (the queue's `session_id`;
  `coderturn.go`, wired in `core/cmd/mg3-control`). A managed job without one (external's
  persona-i-vision tagger lane) finishes its current job and yields to an
  equal-priority external waiter at that boundary: its renewal arms the yield,
  and its next job does not take the card back while that claim waits. An
  external request refused against an active managed job is answered
  `queue_busy` (the table's row) with its retry hint, never the unmapped
  `other`. Rationale: a P1 scene-frame render waited behind about 20
  back-to-back P1 tagger jobs, its claims were answered `other`, and external
  stopped asking. Pinned by TestSessionlessManagedStreamHandsTheCardToAnEqualExternal
  and TestCoderTurnKeepsItsGraceAgainstAnEqualExternal.

- Amendment (2026-11-11, a new job never starts past a standing stronger
  claim; operator: "finished whatever it had, yielded to the p1 ... and not
  started again until no p1s"). The waiter bar is one place (`waiterBar`,
  decision.go) and runs before the load gate, so a request it refuses stops no
  resident. A request for a NEW job is refused `higher_priority_waiter` while a
  strictly stronger external claim stands on its card, with no grace: on a free
  card, on the requester's own released or live row, and behind a flip. A flip
  in flight belongs to the job whose stop shipped (the (owner, job) pair, as a
  claim is; CO-18b, 2026-11-13): its own retry keeps the turn-over against
  equal claims and takes the flip's grant family, and nobody else rides it, not
  even another job of the same owner, which is barred only while strictly
  weaker than the flip job's claim (an equal one passes, the amendment of
  2026-11-25) and is then granted its own start, never the flip's
  `stopped_units` (a lease never stops its own runtime for another of its jobs;
  the card-2 slot's P4 jobs rode its P2 an excluded runtime job's flip 49 times, each a stop of
  their own `card-b-q4`; pinned by TestFlipInFlightIsItsJobsNotItsOwners). A resume of the
  requester's own job on its own row stays the idempotent re-acquire. The
  queue's own claims are not weighed against its slot's new job on that row: it
  publishes one for every queued job, the ones it is holding back included, and
  it orders its own jobs. The flip's `busy` answer records the requester's
  waiting claim like any refusal. Rationale: on 2026-11-10 a P1 render's claim
  stood on the card-2 while a P2 reviewer started four more jobs past it, one of
  them five seconds after the card was emptied for the render. Pinned by
  TestNewJobWaitsBehindAStrongerExternalClaim,
  TestRefusedNewJobNeverStopsTheResident and
  TestFlipEmptiedCardStaysWithItsOwner.

- Amendment (2026-11-11, the external batch; operator: "STILL NO FIFO - always
  group the loaded model of same prio", "We NEVER wanna have FIFO causing
  ABABABAB queue processing ... The only exception would be coder"). The
  2026-11-01 boundary yield ("it finishes job and yields to same prio") is now
  owed to a coder turn and to a claim past its band's wait window only; other
  equal work waits for the batch ("Who gets the card", rules 3-4 and the
  bounds). A requester's own claims no longer count against its own holder
  (rule 6). A request over a released row is weighed like one on a free card,
  so the batch's next job cannot take the card back from the coder turn its
  holder just yielded to. Rationale: two queues at one priority alternated job
  by job (74 boundary yields told to external holders and 668 to slots in the
  41 hours of journal read on 2026-11-11), a model load at each switch. Pinned
  by TestExternalBatchKeepsTheCardAgainstEqualQueueWork,
  TestCoderTurnTakesTheCardAtTheBatchBoundary,
  TestEqualQueueWorkWaitsForTheBatch, TestStarvationBoundEndsTheBatch,
  TestStarvedQueueJobPassesTheBatch and
  TestOwnRequestersClaimsNeverYieldItsHolder.
  Amendment (2026-12-13, the external boundary grace): this amendment's own
  band-window reading of the managed boundary is superseded by the next
  amendment — a external claim is owed a MANAGED holder's boundary only through
  the coder hand or the grace. The external-holder boundary weighings (this
  amendment's own case and rule 5) are unchanged.

- Amendment (2026-11-11, the LLM batch; rule M, `llmbatch.go`; operator: "if
  there was a next one in the queue there should have not happened an
  unload"). It narrows the 2026-11-09 amendment above for one case. Read
  together the two rulings are one rule: whoever has the card finishes its
  batch. A running render batch is never cut by an equal refinement stream,
  and a refinement batch already queued is not cut by an equal render. What
  changes against 2026-11-09: a tagger batch ALREADY QUEUED in mg3 finishes
  before the requester's own equal-priority render, up to the render
  claim's band window (W(band); never at band 1, where an external claim is
  never owed the card against managed band-1 work, 2026-11-25). What does not: a tagger job with nothing of its runtime queued behind
  it still hands the card to the render at its boundary, and does not take it
  back. The requester controls the case: it does not queue refinement when it
  wants to render, or it renders at a stronger priority. The rule is one
  predicate (`runtimeBatchStands`) read by the managed holder's boundary
  renewal, so it can be taken out alone. Pinned by
  TestQueuedLLMBatchIsNotCutByAnEqualExternal,
  TestStarvationBoundEndsTheLLMBatch, TestClaimIsDueAtItsBandWindow and
  TestCoderTurnIsUntouchedByTheBatchRule.
  Amendment (2026-12-13, the external boundary grace; operator ruling: "the
  fairness doesn't apply to external"). The amendment above is amended for its
  own boundary hands: the external's band-window cut of a managed batch is
  REMOVED (the ruling 3 removal of the starvation path; `runtimeBatchStands`
  is gone with its only caller), and the 2026-11-09 "nothing queued behind
  it" hand became a grace hand (rule 3's LLM-batch clause): a queued P1
  coder/chat claim is owed at the boundary AT ONCE (rule 4), and an equal
  external claim only once the card's external boundary grace (60 s card-1 / 120 s
  card-2) has run since the holder's boundary moment with no P1 coder/chat
  claim standing. The same shape keeps the acquire-side idle-flip untouched
  (rule 5, INV-arbiter-3). Pinned by `boundary_grace_test.go`
  (TestCoderClaimYieldsAtOnce, TestExternalWaitsTheGrace,
  TestExternalHandNeverFiresMidJob, TestExternalHandWaitsWhileACoderClaimStands,
  TestIncidentCoderClaimWinsTheBoundaryUnderAExternal) and the rewritten
  `llmbatch_test.go`.

- The acquire-side idle-flip and batch-leaver paths apply the same rule to
  equal P1 external claims as renewal. They yield only after the configured
  boundary grace and with a readable claim set showing no P1 coder/chat
  waiter. A waiting P1 coder also bars an external acquire from arming a
  yield against a weaker managed holder.
  `TestEqualExternalAcquireRespectsTheManagedBoundary` exercises real acquire
  on both sides of the grace.

- A live managed WARM-HOLD release (a coder turn, not yielded; a batch end is
  known and carries no grace — the batch-leaver rule stands) transfers the
  original External grace deadline to the card before its lease can be collected,
  with the released holder's band. A fresh acquire inside that interval is weighed
  by priority (llmbatch.go `releaseGraceHolds`): a LOWER band and an EQUAL external
  (external) claim carry `release=external_boundary_grace` and issue no stop; an equal
  managed claim (coder or not), a strictly stronger claim and the loaded runtime's
  own work are the zero-wait exception. If the actor released without first
  parking, release is the observed boundary. A repeated release cannot extend the
  deadline. (Operator 2026-12-14: the keep-warm wait is the standard hand-off wait
  from when the job finishes; the carry is no longer P1-only.)

- Amendment (2026-11-13, the host's turn; CO-66, `hostturn.go`). The band
  wait window (the one starvation bound until 2026-11-25) holds across the
  host-RAM exclusion. An excluded admission
  is refused while an external lease lives on ANY card, but an external
  holder's boundary weighed only its own card's claims, and stronger excluded
  ones across the lock. Now an excluded claim on any card is weighed against an
  external holder as a claim on its own card is: a stronger one at any renewal
  (unchanged), an equal one past its band's wait window at its job boundary (a
  renewal naming a new job, or one job ridden past the turn bound;
  `yield_reason` `host_ram_priority`; the row is not marked yielded, since the
  claim is not for its card). While such a claim stands, an external request
  for a new job is refused `host_ram_busy` on every card; a resume of its own
  job is not. A weaker excluded claim is not promoted. Rationale: on
  2026-11-12 04:01-04:42 one `excluded-runtime-persona-m` P2 job was refused 307 times on
  the card-2 while external's P2 batch held the card-1 on one lease and took each
  next job with no gap; Persona-m cancelled it starved, and its refusals left no
  line saying why. Pinned by TestStarvedProfileSTakesTheHostAtExternalsBoundary,
  TestStarvedProfileSTakesTheHostAtTheTurnBound and
  TestTheHostTurnIsOwedOnlyToEqualStarvedOrStrongerClaims.

- Amendment (2026-11-25, an equal job of the flip's owner takes the emptied
  card; `handoffRefusal`, decision.go). A flip in flight still belongs to its
  job and only that job takes its grant family (CO-18b), but another job of
  the same owner is now refused `higher_priority_waiter` only while it is
  strictly WEAKER than the flip job's claim. An equal one is the queue's own
  order, as every managed tie is (rules 3-4): it takes the card on the offer
  that brings it, with its own start. The arbiter cannot know the queue will
  offer the flip job again, and with an equal bar it waited for it while the
  queue offered another job. Rationale: on 2026-11-25 the card-1 sat empty about
  five minutes six times. Five: the slot's P2 `card-1-model-q` job stopped the
  loaded `card-a-vision` (`arbiter_stop … drain_proven=true`), the queue then
  offered the slot's other P2 `card-1-model-q` job every 30 s (the busy ack's
  `cause=lease_held` held the entry at P2 for the flip job too, so the queue's
  in-band order re-offered the same other job at each lapse), each ask was
  refused with no holder, and the card went to it only when the flip job's
  claim lapsed (`refusal_fresh_secs`, 300 s); the slot's released lease row
  reaped at its TTL in the same minute was the wake, not the cause. One
  (08:18): the same with runtimes differing, a P4 `card-a-q6` flip and the
  slot's P4 inkling and excluded-runtime jobs refused. An equal job of another runtime
  may now restart what the flip stopped; that switch is the queue's order to
  make. Pinned by TestEqualJobOfTheFlipOwnerTakesTheEmptiedCard and
  TestEqualJobOfAnotherRuntimeTakesTheEmptiedCard, with
  TestFlipInFlightIsItsJobsNotItsOwners keeping the weaker job barred.
