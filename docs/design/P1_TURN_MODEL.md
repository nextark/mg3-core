# P1 turn model — the shadow doc

> **What this is:** the plain-English model of how the queue orders P1 (interactive) work on one
> card entry — the turn owner, the tool gap, the KV reservation, and the concurrency admission. It
> exists because `docs/SCHEDULING.md` §5 still describes the retired 7 s canary gap and never
> mentions the P1 turn model, so anyone changing or debugging P1 ordering has to reverse-engineer
> `core/control/queue/p1turn.go`. This doc shadows that code.
> **It changed no code and no runtime state.** Every claim carries the file or constant that
> produced it. Where this doc and a contract differ, the contract (`docs/contracts/queue.md`) is
> right and this doc is wrong.

**Baseline:** `the kernel tree` `main` @ `6a44a75b`, worktree dirty with other sessions' work.
**Owner code:** `core/control/queue/p1turn.go` (`chooseP1`, `p1Turns`), `queue.go`
(`budgetRoom`, `entryHasRoom`, `personaContext`), `ordering.go` (grace constants).

---

## 1. The shapes

- **Entry** = one card (`card-GPU-…`). One model is loaded on it at a time.
- **Runtime** = the loaded model key (`card-1-model-q4-35b`).
- **KV budget** = the entry's shared context budget (`kv_budget_tokens`, 768000 on the card-1,
  `config/models.json`). Every live session's committed context counts against it.
- **Conversation** = a session-bearing job (the operator's coder; `conversationOf(j) != ""`).
  **Sessionless** = a External QC / batch job (`conversationOf(j) == ""`).
- **Owner** = the last conversation the entry accepted (`p1Turns.accept`). The entry protects the
  owner's follow-up.

## 2. Concurrency — can two streams run at once?

Yes, when the model declares it. `max_concurrent_jobs` on the card-1 is **3**
(`config/models.json`). The engine-side proof is the dual-256K verdict
(`a model-benchmark verdict`): two independent 256K
sessions admitted and batched at ~449 t/s total. The actor admits up to `Capacity(runtime)`
generations on one card (`core/execution/slot/actor.go`, wired in `core/execution/plane/plane.go`).

A job joins a **busy** entry only when all of these hold (`entryHasRoom`, `queue.go`):

1. the entry's live load is under `max_concurrent_jobs`;
2. the occupant runs the **same** model (no swap under a running generation);
3. the KV budget holds: every live occupant's committed context + this job ≤ `kv_budget_tokens`
   (`budgetRoom`).

A serial model (capacity 1) takes nothing on a busy entry. This is the **only** path to
concurrency; the turn rotation below never *creates* it — it only chooses among jobs that
genuinely contend.

## 3. The turn owner's facts

The entry remembers, per accepted conversation (`p1Turn`, `p1turn.go`):

- `start` — when its turn began (a follow-up queued inside the grace keeps the ORIGINAL start);
- `end` — when its turn ended;
- `tool` — whether it ended in a **tool follow-up** (the model finished a tool call and will come
  back);
- `reserve` — its context ceiling (`personaContext`: the persona's `max_context`, else the route's
  default), stamped at accept.

The owner is **protected** while `now - start <` the P1 band window (**15 min**,
`queue.band_wait_secs[1]`, `config/cards.json`; raised from 5 min by `4fa38658`,
2026-12-10, "we dont change runtime every five minutes").

## 4. Who runs next — `chooseP1` decision order

For the P1 candidates queued on this entry (`p1turn.go` `chooseP1`), in order:

1. **due** — a candidate that has waited its band window (and is not the owner) wins. A due
   candidate for the SAME runtime wins at its window (the fairness ceiling for same-model work).
   A due candidate for a DIFFERENT runtime is still subject to the cross-hold (D38): it may not
   flip an entry that still has P1 active (a live turn, or activity within the reload cost) — it
   holds as `cross_ready` and flips the moment the entry goes quiet, where its due rank in the
   general path gives it the card (worst case its aging through the bands, W(2)=900 s).
2. **family** — a same-family exempt candidate (parent/subagent handover, `familyExempt`).
3. **continue** — the owner's OWN contending work, while the owner is protected.
4. **tool_gap** — the owner's turn ended in a tool follow-up, its grace is live, and NO owner-work
   candidate is contending → **the entry is held for the owner's follow-up. Everyone else waits.**
   This is the only branch that returns an EMPTY winner on purpose.
5. **rotate** — the best-ranked CONTENDING candidate that is not the owner, EXCEPT that a
   candidate for a DIFFERENT runtime (a cross-runtime flip) is held while the entry's
   **cross-runtime reload-cost grace** stands over the incumbent (the `cross_ready` state): it
   waits the full stop+load it would force, and the incumbent's follow-up can still `continue`
   back onto the warm model. Same-runtime work is never held by it (no reload to pay).
6. **uncontended / empty** — the owner's own work with no contender, or nothing.

**The cross-runtime reload-cost grace (2026-12-09, operator: "chooseP1's rotate path is complete
trash. It needs to differentiate what is same model different slot and what is different
model/runtime"; "cross runtime grace needs to be long enough to justify a full model reload"):**
`chooseP1` takes the entry's reload cost (`crossGrace`, the LARGER of the entry's MEASURED median
switch time from the switch log, floored at 45 s — `reloadCostGrace`; CORE_REQUESTS
2026-12-10 L315: the card's `flip_cooloff_secs` is NOT a term of this grace (it
remains the arbiter's own per-card flip cool-off, untouched); the 45 s floor is
the operator's 2026-12-11 ruling over the measured switch evidence — every card-1
runtime's median is 0.57-0.58 s with a 1.1 s max, so on the card-1 the floor IS
the grace, and the card-2 reads its measured 53-64 s medians above the floor);
while the entry has P1 ACTIVE (a live turn, or P1 activity within that cost), a queued job for a
DIFFERENT runtime does not rotate over it — `reason` `cross_ready` on the `p1_turn_plan` line —
whether or not the job has already waited its band window (D38: the due branch reads the same
hold, so a due flip waits for the entry to go quiet, not the other way around). The flip pays a full model reload the incumbent's next
generation is likely to need back; same-runtime work (and same-model free-slot, the `concurrent`
flag) never pays that and is never held by the grace. The grace is read per entry
(`p1Turns.crossReady`); a remote slot or a hand-built orderer reads 0, which is exactly the
pre-grace rotate path (no reload cost, no grace). It is a per-LOCAL-CARD mechanism — it keys on
`reg.Card(entry)`, so it can never leak onto a remote entry.

**Multi-slot: the hold reads the entry's activity, not the tracked owner (2026-12-09, operator:
"the same model bypass, different-model prio as long as any slot has P1 active").** A capacity-N
entry (model-q4: 3 slots) runs several P1 conversations at once, but the rotation tracks ONE
conversation per entry (`byEntry`): a second conversation's accept REPLACES the record, and a
non-owner's turn end was ignored — so a peer slot's live generation went invisible and the entry
read cold, letting a different-model P1 flip the card while another slot was still generating.
The fix aggregates the entry's P1 activity across all of its slots and conversations
(`p1Turns.entryState`, recorded by `noteP1Activity` at every P1 accept and cleared at every P1
terminal — keyed by JOB id, so a sessionless P1 and several conversations each hold their own
mark; pruned at the same 1 h bound as the turn-end map). Every terminal write — done, cancelled
AND error (`Queue.Fail`, D43, the 2026-12-10 17:15 incident: an error terminal left the mark
and the hold stood until the 1 h prune) — lands the turn-end anchor in the same critical
section as the terminal write: a flip is held while ANY slot has a P1
active — a live generation (the strongest: it would interrupt a running turn) or activity within
the reload-cost grace — and never a same-runtime candidate. The rotation's tracked owner stays the
PICK (continue / tool_gap / due); the entry's activity is the HOLD. The 512K-vs-256K distinction
and the same-model bypass already stood (the `(coder, context)` rank; the `concurrent`/
`capacityRoom` exemption) — this adds only the any-slot-active cross-hold.

**Ranking within a step** (`ranked`): a **coder beats a sessionless** job; a **larger context
ceiling beats a smaller** one; **age breaks ties within a rank**. (Operator ruling 2026-12-06:
"a 512k p1 is always higher prio than 256k p1 and coder is always higher p than anything.")

**Concurrent candidates are exempt from the rotation** (`contending = cohort && !c.concurrent`): a
job with proven spare concurrency + budget room runs in parallel and is never held behind the turn.
Only genuinely contending jobs take the continue/tool_gap/rotate path.

## 5. The tool gap and the reservation

- **Tool gap** (`p1GapGrace`, `p1turn.go`): **20 s** after a turn that ended in a tool follow-up
  (`p1ToolGapSecs = 20`); **7 s** after an ordinary ending (`turnEndGrace`, `ordering.go`). This is
  the window the owner's follow-up is expected to arrive in.
- **Reservation** (`reservedFor`, charged by `budgetRoom`, `queue.go`): while the owner's grace is
  live, the owner's next generation's context charge is reserved, so a parallel join cannot fill
  the room the follow-up needs. A job from the owner's OWN conversation is never charged against
  its own reservation. Released when the grace lapses without a follow-up.
- **Continuation claim** (`contClaim`, `p1turn.go`; D47, 2026-12-13): a protected P1 coder turn
  ending with a tool follow-up reserves ONE generation SLOT for its continuation across the
  existing grace — the SLOT half of the tool gap, independent of the rotation's single byEntry
  owner (a peer conversation replaces it on a multi-slot card; the claim is per-conversation).
  The capacity decision (`queue.go hasSlot`) counts live claims against the entry's registry
  `max_concurrent_jobs` on the busy clause, the free branch of `entryHasRoom` and both branches
  of `capacityRoom`; the claim's own attempt is never counted (the two skip clauses). The claim's
  TOKENS stay charged by `reservedFor` (the reservation above, unchanged). Released at its
  owner's accept (consumed), its cancel/fail/reroute terminal (`ReleaseContinuation`), or the
  lazy expiry sweep (deadline, runtime flip, 1 h bound); reconciled from the durable terminal
  rows on restart (`ReconcileClaims`, recorded deadline). Knob `Options.P1Claims` (wired under
  `MG3_P1_TURNS`); the zero value keeps the old `load < cap` arithmetic byte-identical. The
  incident it pins: 04:40 2026-12-13 — a freed slot went to a foreign job while the coder's
  tool-gap grace was live (`capacity_held load=3 cap=3` accepted 40 s late). Pinned by
  xslot_grace_test.go (the knob-off sub-test is the non-vacuous mutation proof).

## 6. Where this diverges from the ruling — the open gap

The ruling is **rank-relative**: a 512K coder outranks a 256K job always. But step 4
(**tool_gap**) is **owner-relative**, not rank-relative:

> If the owner is a smaller-context coder whose turn ended in a tool follow-up, the entry is held
> for 20 s for THAT owner's follow-up — and a larger-context coder queued in that window is held
> with it, even though the ruling says the larger-context coder outranks the owner.

The ranking in step 5 only orders candidates WITHIN the rotation; it never overrides the tool_gap
hold in step 4. So a smaller-context owner's grace can block a larger-context coder, and a
sessionless External QC job that holds the owner slot can stall a coder behind it. This is the
defect the operator watched live on 2026-12-06 ("external-qc still holds you", "coder cannot start
when external-qc is present", "it is preventing 256k coder also").

**Fix direction (not yet implemented, needs operator sign-off):** the tool_gap hold must yield to a
candidate that strictly outranks the owner on the (coder, context) rank, or the grace must be
re-checked against the ranked pick before it holds the entry. Do not bandage this with a phrase
rule or a longer timeout — the owning layer is `chooseP1`'s tool_gap branch and the reservation's
interaction with it.

### 6.1 The budget-side half is fixed (2026-12-06)

The other half of the watched starvation — non-coders filling the KV room a queued coder needs —
is fixed at the budget gate (`budgetRoom` / `hasQueuedCoders`, `queue.go`; contract
INV-queue-22 amendment, PLAN D27): on a concurrent entry, a non-coder (no `llm.coding`
capability) may take AT MOST ONE SLOT when any coder is QUEUED on the entry. The cap counts the
entry's RUNNING non-coders: a non-coder join is refused when one already occupies a slot AND
coders are queued. Two 256K coders (512K) leave exactly 256K — one External slot — so the 3rd lane
runs (2 coders + 1 External = 768K, the full budget); a SECOND External is refused. A coder is never
gated by the cap. Pinned by `p1_concurrency_rank_test.go` (mutation-proven). Observability: the
budget/capacity gate's refusals NAME themselves (`reason=concurrency_rank_deferred` /
`context_budget_exceeded` on the `dispatch_hold` line and the on-demand `WaitHolds()` read), so a
held job can be seen to WAIT and WHY. The tool_gap hold in step 4 is a separate, still-open
defect: it holds the ENTRY (the rotation), not the budget.

## 6.2 The timing ruleset — same slot / same runtime / cross runtime

The 2026-12-09 audit (operator: "we need to update ALL the code to differentiate cross-slot and
cross-runtime/model/device") pinned every per-entry window in the queue to the KIND of switch it
is protecting. A **slot** is one engine generation (a model with `max_concurrent_jobs > 1`,
currently only `card-1-model-q4-35b`); a **runtime** is the loaded model; a **device** is a card
or remote entry. The three kinds of hand-over and their rules:

| Kind | Cost | What protects it | Values (code) |
|---|---|---|---|
| **Same slot** (same model, free slot, fits budget) | 0 — no reload, no KV displacement | **Nothing may hold it.** The `capacityRoom` predicate releases the canary defer AND the sole-P1/KV-hot residency hold; the `concurrent` flag exempts it from the P1 rotation. Since 2026-12-11 the proof covers the **idle-but-loaded** entry too: an idle entry of a concurrent model whose reported runtime equals the candidate's runtime has every slot free, so the serialization holds must not treat it as single-slot (PLAN D44 — the 2026-12-11 multi-slot stall: a model-q4 card-1 entry with three free slots held a ready P1 job behind a silent owner's tool gap). (operator 2026-12-06: "why is it picking it OVER instead of assigning in parallel") | `entryHasRoom`/`budgetRoom` (queue.go), `capacityRoom` (queue.go, idle + busy-but-capable branches) |
| **Same runtime, no free slot** (the model is loaded; the job queues) | KV prefill only | The canary windows + the owner's turn gap + the P1 rotation — all SMALL, since the model is warm | canary keep-ahead 7 s (`sameModelCanaryGrace`), turn-end 7 s (`turnEndGrace`), tool gap 20 s (`p1ToolGapSecs`), cross-model P1 15 s (`crossModelP1Grace`) — ordering.go |
| **Cross runtime** (a different model: a full stop+load) | the card's reload cost — the entry's MEASURED median switch time (`switch_secs_24h`: card-1 model-q/model-q4/q6 under 60 s, card-2 model-1 62.2 s), floored at the 45 s absent-cost floor (`p1CrossRuntimeReloadSecs`; a card with no measured switch yet reads the floor). The card's `flip_cooloff_secs` is NO LONGER a term of this grace (CORE_REQUESTS 2026-12-10 L315) — it stays the arbiter's own per-card flip cool-off (120 on both live cards), untouched | The **cross-runtime reload-cost grace** over the entry's P1 activity ACROSS ALL ITS SLOTS (§4 `cross_ready`: a flip is held while ANY slot has a P1 active — a live generation or activity within the cost; the tracked owner is the pick, the entry's activity is the hold; PLAN D37). AMENDED 2026-12-12 (D46, the cross-runtime wait window): the hold is `held = graceTerm && (st.live || !waited)` — the challenger's band window W(1) RELEASES the grace term over a still-warm, non-live incumbent ("grace expired OR waited its band window — whichever comes first"); a live generation is held at any grace and any wait. On the lease side, the arbiter's `crossRuntimeGrace` (`core/control/arbiter/helpers.go` — the arbiter's seat, its own `flip_cooloff_secs` knob) | `chooseP1`/`crossRuntimeHeld`/`reloadCostGrace` (p1turn.go, 2026-12-09, amended 2026-12-12); arbiter `crossRuntimeGrace` (helpers.go, 2026-12-09) |
| **Cross device** (fall through to another card) | that card's own rules apply | The chain walk never forces a runtime switch to batch work it does not own (`runtime_group_deferred`, entrygate.go) | `runtimeGroupDeferred` (entrygate.go) |

**Priority differentiation:** a STRICTLY stronger band always displaces at the boundary (no grace
outranks priority — `coolOffUntil`'s stronger-band clause, `runtimeStickyRank`'s due branch, the
band window `dueReleases`). Only EQUAL-or-weaker work waits a reload-cost grace. The operator's
2026-12-09 sizing — "60-120 s for p1 … higher cost for lower prio" — is met by the band windows
already doing the priority-differentiated bounding: a P1 waiter is due at W(1)=900 s (so a P1
cross-runtime waiter never waits past 15 min behind the grace), a P2 at W(2)=900 s, and so on —
the weaker the band, the longer its OWN ceiling, and the grace never EXCEEDS the wait it protects
(it is cost-sized, and the measured cost already scales with the model's reload). The grace is a
per-priority-neutral cost floor; the band window is the priority axis. D38 (2026-12-09): the
band window no longer grants a cross-runtime flip over an active incumbent — a P1 job that has
waited its window is still held by the reload cost while the entry has P1 active, and flips the
moment the entry goes quiet (its due rank in the general path then outranks the loaded
runtime's work; worst case the aging to band 2, W(2)=900 s). A P5 job pays the same cost-sized
grace but ages out of the P1 rotation itself at W(5).

**The D38 supersession (2026-12-12, D46):** the band window DOES grant a
cross-runtime flip over a warm, NON-LIVE incumbent — the challenger's W(1)
release (`held = graceTerm && (st.live || !waited)`). A P1 job that has waited
its window flips at W(1) even while the incumbent keeps re-arming the grace
(the 21:17 starvation fix: it no longer starves until the entry goes quiet).
The live half of D38 stands absolutely: a live generation is never interrupted
at any grace or wait (PARENT DECISION 1). The 19:02-class protection (a due
flip over a warm incumbent paying two cold prefills) is preserved by the grace
term for every challenger that has NOT waited its window.

**The fairness exception (2026-12-11, CORE_REQUESTS 2026-12-10 L314):** a
fairness-driven batch — the walk's own pick under reason=`due`/`family`, or
`rotate` OVER an incumbent — releases the entry AT COMPLETION: `p1Turns`
stamps `batchCompleted[entry]` at the pick-carrying job's end, and the
post-turn grace anchors (the batch's own turn-end anchor) and the residency
defer read QUIET-PAST-GRACE for the entry's tail — zero post-completion
residency hold, the next candidate offerable on the pass right after the last
completion (PLAN D45; `batchrelease_test.go`, mutation-proven). AMENDED
2026-12-12 (D46, BUG 2 — the 20:31 incident): the release does NOT zero the
cross-ready reload-cost grace for a challenger — the release was ruled for jobs
that FAIRNESS-ENDED (waited their window; the window clause releases them) and
a freshly-arrived cross-runtime challenger keeps the reload-cost floor from the
entry's `lastActive` (the 20:31 hole: the zeroing let a 12 s old job flip). A
same-runtime tail peer is offered immediately (never cross-held); a waited
cross-runtime challenger is dispatched on the pass right after the last
completion (`TestBatchReleaseOffersAWaitedChallenger`); a fresh one is held
`cross_ready` until the grace lapse (`TestBatchReleaseKeepsTheFloorForAFreshChallenger`).
A bare
first-candidate arrival (the entry taking its FIRST work) is NOT a fairness
pick — its completion keeps its grace (the keep-ahead law, 2026-10-30). A
natural turn end (no fairness pick) keeps its grace exactly as before. The
live-generation cross-hold is NEVER touched: a still-LIVE generation is never
interrupted by a due peer.

**Where each window is read:** the canary + residency + runtime-group holds run in the chain walk
(`entrygate.go` `deferred`); the turn gap, the reservation and the cross-runtime grace run in the
P1 rotation (`p1turn.go` `chooseP1`/`planP1`); the band windows cap all of them (INV-queue-6/7,
`dueReleases`). Nothing outside a band-1 coder turn is a cross-runtime clock: outside those the
runtime sticky rank is the only grouping (the 2026-11-11 ruling removed the 30 s cross-runtime
window — "we NEVER wanna have FIFO causing ABABABAB queue processing").

### 6.3 The cross-slot vs cross-runtime audit (2026-12-09)

Operator impression, verified mechanism-by-mechanism in code: "some things that were supposed to
ONLY apply to card-1-model-q4 cross-slot seem to be applying wildly to the whole queue."

| Mechanism | Scoped? | Verdict |
|---|---|---|
| `entryHasRoom` capacity (spare-concurrency join) | **general, config-driven** — any model with `max_concurrent_jobs > 1` | Correct as general. Serial models (cap ≤ 1) refuse at the capacity floor, so today only model-q4 reaches the busy-but-capable branch. Not a leak: a second concurrent model would work the same day it is configured. |
| `budgetRoom` KV budget + `hasQueuedCoders` concurrency rank | **general, structurally scoped** — fires only where a model declares `kv_budget_tokens` (today only model-q4) | Correct. The within-P1 rank is model-q4-only in PRACTICE (no other model declares a budget), not in CODE. |
| `concurrent` flag / `capacityRoom` (rotation exemption, canary + residency bypass) | **general, structurally scoped** — the predicate reads the model's `MaxConcurrentJobs` | Correct. A serial entry can never prove `concurrent`, so the exemption is inert there. |
| `p1Turns` rotation (turn owner, tool gap, reservation, ranking) | **per-LOCAL-card general** — `p1.local = reg.Card(entry)` enables it on EVERY card (`MG3_P1_TURNS=1`) | NOT model-q4-only, by design (it has been per-card since 11-28). This is the one mechanism the 12-06 card-a-motivated work (512K ranking, KV reservation) enriched on a card-by-card basis — the enrichment is data (context ceilings, budgets), the mechanism is general. |
| **`chooseP1` rotate path (the 2026-12-09 fix)** | was **per-entry, runtime-blind** — it rotated a different-runtime job over a warm incumbent the instant the owner had no queued job (the card-2 model-s→model-1 12:07 thrash, the card-1 model-q↔512K flip-flop) — and, on a multi-slot card, it tracked ONE conversation per entry, so a peer slot's live P1 went invisible when another conversation's accept replaced the record | **THE leak.** Fixed 2026-12-09: the rotate path now carries the cross-runtime reload-cost grace (§4, `cross_ready`), and the grace reads the entry's P1 activity ACROSS ALL ITS SLOTS (PLAN D37: a flip is held while any slot has a P1 active; the multi-slot second half of the same ruling). Same-runtime and same-slot (concurrent) are untouched. |
| canary / residency / runtime-group / band windows | **per-entry general** — runtime-blind on purpose (they protect a loaded model's KV regardless of WHICH model, and their windows are cost-class based, `residencyCostBand`) | Correct as general. They are the cross-slot rules in their own right: the `capacityRoom` bypass (same slot, free) is their same-model escape hatch, and the cross-runtime cost is now their arbiter-side sibling. |
| arbiter `crossRuntimeGrace` | **per-card, cross-runtime** — the lease-side twin of the queue-side fix | Correct (2026-12-09, `ef451a45`); its live-trigger gap on the park-join/lease-reuse flip shape is open (arbiter TODO R17). |

**Net:** the only place the cross-slot machinery genuinely applied to the wrong thing was
`chooseP1`'s rotate path — which is now cost-differentiated. The model-q4-only mechanisms are scoped
structurally (by `max_concurrent_jobs` / `kv_budget_tokens` declarations, never by a hard-coded
card id), so adding a second concurrent model re-uses them correctly. **Remaining open gap:** the
arbiter-side grace does not see the park-join/lease-reuse flip (R17) — the queue-side grace now
covers the dominant P1 shape, but a non-P1 cross-runtime flip that reuses a standing lease still
bypasses both. Owner: the arbiter.

## 7. How to read it live

- `p1_turn_plan entry=… owner=… eligible=N winner=… reason=…` — one named decision per winner/hold
  interval. `reason=tool_gap winner=` (empty) means the entry is held for the owner's follow-up and
  **everyone else is waiting on it**. `reason=cross_ready winner=` (empty) means a queued job for a
  DIFFERENT runtime is waiting out the entry's reload-cost grace over a recent protected incumbent
  (2026-12-09) — the flip will not rotate over a warm model; the incumbent's follow-up can still
  `continue` back onto it.
- `p1_turn_accept … queue_wait_s=… conversation=…` — a conversation's turn was accepted;
  `queue_wait_s` is how long it waited.
- `dispatch_hold job=… persona=… priority=1 chain_ok=false … reason=<name>` — a P1 job is held;
  `reason=<name>` is the hold the pass recorded for it (a named correctness/policy hold, or a
  budget/capacity refusal: `concurrency_rank_deferred`, `context_budget_exceeded`, `capacity_held`,
  `model_held`). When `reason=` is
  empty and every named flag is `false` and only `chain_ok=false` is set, the hold is the planner
  (the turn/tool_gap gate), not a named hold. The same reason is readable on demand via
  `Queue.WaitHolds()`.

Pin a cause from the RAW lines of the same window before naming it; do not infer from a single
`queue_wait_s`.