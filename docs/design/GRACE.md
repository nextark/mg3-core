# Grace: what holds a request, a flip, or a restore — and for how long

The one named home for the core's "not now" decisions. Read this when you ask any of:

- what happens when a runtime is **not running** and **another request already occupies the card**;
- why a job is **held**, and what ends the hold;
- how long a **grace** is, who owns it, and where its value is configured.

If this page and a contract differ, the contract is right and this page is wrong. The deep rules are
the owning contracts (`docs/contracts/queue.md`, `arbiter.md`, `gateway.md`, `execution.md`) and the
package `PLAN.md`s; this page is the map, not the law.

---

## 1. The core's one job

A small number of physical GPUs are **exclusive, switchable, scarce**. The control plane
(`mg3-control`: gateway + queue + arbiter) decides, for every request, one of three things:

1. **run now** — the request takes the card's lease and executes;
2. **wait** — the request is queued and **held** by a named reason until the hold ends;
3. **refuse** — the request is answered with a typed refusal code and a retry hint.

Nothing runs outside the queue; the arbiter never picks a job, the queue never stops a model. **Grace
is the mechanism that governs decision 2 and the flip/restore half of decision 1**: the bounded
windows that decide when a busy card frees up, when a model may be flipped away, and when a freed card
gets its resident back. Every grace exists to stop one of two failures — **thrash** (flipping a model
back and forth) or **starvation** (a waiter never getting its turn). Each is sized from a measurement
or an operator ruling, never a magic constant.

---

## 2. The card's states (the "another request occupies the card" answer)

A card is in exactly one state. When a request arrives, the arbiter reads the state and applies the
rule. This is the table that answers "runtime not running, another occupies the card":

| Card state | What it means | What a new request gets |
|---|---|---|
| **free** | no lease, no resident loaded | loads its model (after a positive VRAM floor + drain proof), then runs |
| **loaded-idle** | a resident is loaded, no job running | runs on the resident if it matches; else may flip (see §3 flip cool-off / cross-runtime grace) |
| **loaded-busy** | a resident is loaded AND a job holds the lease | **waits** behind the holder; a strictly stronger band may yield it cooperatively at the job boundary, never mid-generation |
| **flipping** | a resident is being stopped/started | waits; a stop with no live backing is refused (`holder_unproven`) |
| **fenced** | an expired/abandoned lease is unreaped, VRAM unobservable | refused (`fenced`); fails loud, never silently deleted |
| **down** | the backend unit is not running | the request waits for the slot to answer (`unreachable`) or the model is loaded by the slot actor before it can run |

The two questions the operator's killed session could not answer map to two rows: **"runtime not
running"** is the **down** / **loaded-idle-with-no-resident** state — the slot actor must load the
model first, and a request for a model that cannot load waits (`named_model_not_loaded` / `unreachable`).
**"another occupies the card"** is **loaded-busy** — the request waits behind the holder, named
`lease_held`, until the lease is released or flipped.

---

## 3. The graces (every bounded window, one row each)

A **grace** is a bounded window that holds a requester, a flip, or a restore against a state. Each
names what it protects, who it holds, how long, and where the value lives. Values are the live
registry (`config/cards.json`, `config/personas.json`) with the compiled fallback in the reader; an
absent or non-positive config value **never silently zeroes a grace** — the reader returns its
default.

### 3.1 Arbiter graces (who holds a card)

| Grace | Value (live) | Fallback | Owner / reader | What it answers |
|---|---|---|---|---|
| **flip cool-off** `flip_cooloff_secs` | 120 s (both cards) | 120 s | `arbiter cardFlipCooloff` | A model that served interactive work recently is not flipped away by a **strictly weaker** requester. Sized above the measured 81 s OCuLink reload. |
| **cross-runtime handoff grace** | = `flip_cooloff_secs` (120 s) | — | `arbiter crossRuntimeGrace` | An **equal-or-weaker** request for a *different* runtime waits out the card's cool-off against the loaded runtime's own last interactive activity, before it may flip the card. Bars the flip, never the runtime's own work. Zero for a unit-less borrower, a strictly stronger requester, or no recorded activity. |
| **managed idle-flip** `managed_idle_flip_secs` | card-1: 30 s, card-2: 3600 s | — | `arbiter cardManagedIdleFlip` | How long an idle managed lease keeps its card from a claim. The card-2's 3600 s is an open question (`arbiter/TODO.md` AA-1). |
| **external boundary grace** `external_boundary_grace_secs` | card-1: 60 s, card-2: 120 s | 120 s | `arbiter cardExternalBoundaryGrace` (helpers.go; operator ruling 2026-12-13, AMENDED 2026-12-14) | The card's keep-warm hand-off wait. It runs from WHEN THE JOB FINISHES (the release) on EVERY release — managed and external alike — and is weighed by one internal rank (`arbiter` rank: `priority*10 + (external ? 5 : 0)`, lower = more urgent; `docs/an internal design note` "One rank, one comparison"). A request whose rank is weaker than the finished holder's waits the window out; a strictly stronger one, an equal MANAGED one, and the loaded runtime's own work take the card at once. The ONE exception: an equal **P1** external does NOT hold a P1 LLM — the LLM takes the card at once after a external P1 finishes. A live WARM-HOLD release (not yielded) carries the remaining grace on the card; a yielded holder and a batch end (its end is known) carry none (the batch-leaver rule stands). A renewal naming no job or a new job anchors the clock; a same-job heartbeat clears it; grant/reap/release drop the entry. The old external/LLM special cases (coder-at-once hand, equal-external-waits table, P1-only carry) are REMOVED — the rank comparison is the whole rule. |
| **root lane hold** `root_lane_hold_secs` | 180 s (both cards) | 180 s | `arbiter cardRootLaneHold` (helpers.go; operator 2026-12-14) | The P0 operator lane's automatic keep-warm hold after a turn finishes: for 180 s the card stays warm for the operator's own follow-up and nobody else takes it. P0 (rank 0) is the strongest demand — nothing waits for it and it never waits. The hold ends early when the operator tells the coder to release the card (the explicit hand-off). Admitted only from the operator's authenticated route; never a persona default. |
| **restore grace** `restore_grace_secs` | card-1: 60 s, card-2: 3600 s | 60 s | `arbiter cardRestoreGrace` | How long a freed card stays free before its owed resident is brought back. Sized so a freed card is not restored into a waiting job's way. |
| **batch gap** `batch_gap_secs` | 540 s (both cards) | 540 s | `arbiter cardBatchGap` | How long a batch that said `more: true` keeps its model loaded against a **strictly weaker** waiter after its job ends. Measured p90 507 s, rounded to 540. |
| **abandoned idle** `abandoned_idle_secs` | 420 s (both cards) | 420 s | `arbiter cardAbandonedIdle` | The G2 abandoned-idle fence: a lease idle this long without a live job is reaped. |
| **flip hold** `flip_hold_secs` | 600 s (both cards) | — | `arbiter cardFlipHold` | After a flip, how long the resident's restore is deferred (the anti-thrash). |
| **refusal freshness** `refusal_fresh_secs` | 300 s | — | registry | How long a waiting claim lives without being asked again. |
| **lease heartbeat** `heartbeat_timeout_secs` | 180 s | — | registry | A lease's life between renewals; the render stall bound. |

### 3.2 Queue graces (who gets the entry next)

| Grace | Value | Owner / reader | What it answers |
|---|---|---|---|
| **session FIFO / canary** `sameModelCanaryGrace` | 7 s | `queue ordering.go` | A session's next message keeps the model warm ahead of other work for 7 s after its turn end. The shortest window; supersedes the old 12 s. |
| **turn-end grace** `turnEndGrace` | 7 s | `queue ordering.go` | The follow-up window after a turn end (a finished tool call or an ESC). For its duration the session's next message ranks ahead. An ESC keeps exactly this grace — the interrupt keeps the model warm, only the generation stops. |
| **P1 coding tool-follow-up grace for render** | 20 s from a coding tool call | queue `render_batch.go` | The card stays available for the follow-up. A due render or direct borrower waits through this gap and while any P1 is generating on the card. |
| **continuation claim** `p1ToolGapSecs` | 20 s (tool) / 7 s (ordinary) | `queue p1turn.go` (D47, 2026-12-13) | A protected P1 coder turn ending with a tool follow-up reserves ONE generation slot for its continuation across the existing grace — the SLOT half of the tool-gap grace, independent of the rotation's single byEntry owner (a peer conversation replaces it on a multi-slot card). The capacity decision (`queue.go hasSlot`) counts live claims against the entry's registry cap on the busy clause, the free branch of `entryHasRoom` and both branches of `capacityRoom`; the claim's own attempt is never counted (the two skip clauses). Released at its owner's accept, its cancel/fail/reroute terminal, or its lazy expiry sweep (deadline, runtime flip, 1 h bound). Knob: `Options.P1Claims` (wired under `MG3_P1_TURNS`); the zero value keeps the old behavior. |
| **cross-model P1** `crossModelP1Grace` | 15 s | `queue ordering.go` | A band-1 coder turn for another runtime waits behind the loaded runtime's band-1 work for 15 s after the switch or last turn end ("coder p1 can interrupt a batch"). |
| **cross-runtime reload-cost** `reloadCostGrace` | max(measured median switch, 45 s floor) | `queue p1turn.go reloadCostGrace` | A different-runtime P1 waiter may not flip an entry that still has a P1 active; it waits the reload cost. The self-adjusting grace — the measured median can only raise it. The grace is the FRESH side's release of the cross-runtime wait window (D46, 2026-12-12): `held = graceTerm && (st.live || !waited)` — a challenger that has WAITED its band window W(1) releases the grace term over a still-warm, non-live incumbent (the waited side's release, the 21:17 starvation fix); a live generation is held at any grace and any wait (no mid-generation interrupt). The fairness batch release no longer zeroes the grace for a fresh challenger (BUG 2, the 20:31 incident). |
| **mid-sequence liveness** `p1SeqHoldSecs` | 60 s (cap) | `queue p1turn.go` | While a conversation is mid-sequence (generating, or a pending tool round within the bound), an established peer does not take the entry mid-sequence. The tool-round bound caps at 60 s; a generating turn holds at any age. |
| **liveness fallback** `p1SeqLiveFallbackSecs` | 420 s | `queue p1turn.go` | The no-config fallback for the mid-sequence bound (a card with no configured `abandoned_idle_secs`). |
| **idle park** `idle_hold_secs` | 300 s (per persona) | `config/personas.json` | How long a persona's idle lease holds its entry before a same-or-higher external request may take it (warm join, INV WORKSTATE-3). |

**The free-slot proof releases the serialization holds on an idle entry** (PLAN D44,
2026-12-11): the queue's free-slot predicate (`capacityRoom`, queue.go) proves parallel
capacity on BOTH a busy-but-capable entry and an IDLE entry of a concurrent model whose
reported runtime equals the candidate's runtime with the KV budget holding — an idle
multi-slot entry has every slot free, so the canary follow-up defer, the residency holds
and the P1 rotation's `tool_gap`/`ownerLive` must not treat it as single-slot (the
2026-12-11 multi-slot stall: a model-q4 card-1 entry with three free slots held a ready P1 job
behind a silent owner's tool gap, 18 s). A serial model, a full entry, an over-budget join
or a different model keeps every hold exactly as before; the budget stays the ceiling (the
owner's KV reservation is charged for foreign joiners).

### 3.3 Band wait windows (the fairness ceiling)

Every band has one wait window, `queue.band_wait_secs` — **the one table, one owner** (`core/config/bandwait.go`). A job that has waited its window is **due**: it ages one band (never into 1; band 2 does not age), ranks first in its band, and takes the card at the next job boundary. Every policy hold below ends at the held job's window at the latest.

**The managed boundary exception (operator 2026-12-13, "the fairness doesn't apply to external"):**
a queued external claim is NEVER owed a managed non-coder holder's card through its band
window — the managed boundary owes it only the coder hand (at once) or the external boundary
grace (§3.1). The band window's starvation stands for the other weighings: the external
holder's own boundary, the idle-flip rule, the host lock and the held cards
(`docs/contracts/arbiter.md` "Who gets the card" rule 3 + the starvation bound; pinned by
`boundary_grace_test.go`).

| Band | Window (live) | Operator's words |
|---|---|---|
| P1 | **900 s** (15 min) | "we dont change runtime every five minutes" — raised from 300 s, `4fa38658`, 2026-12-10 |
| P2 | 900 s (15 min) | |
| P3 | 1800 s (30 min) | |
| P4 | 3600 s (60 min) | |
| P5 | 7200 s (120 min) | |

The cross-runtime reload-cost hold is the one **cost-sized** exception: it is not window-sized, and a
due waiter flips the moment the entry goes quiet past the reload cost. AMENDED 2026-12-12 (D46, the
cross-runtime wait window): the hold is composed as `held = graceTerm && (st.live || !waited)` — the
challenger's band window W(1) is the WAITED side's release of the grace term ("grace expired OR
waited its band window — whichever comes first", the operator's 2026-12-12 ratification). A waited
challenger flips over a still-warm, non-live incumbent at W(1) (the 21:17 starvation fix); a fresh
challenger flips when the entry goes quiet past the reload cost (the grace release); a live
generation is never interrupted at any grace or wait (PARENT DECISION 1). The window is a RELEASE,
never a new hold; same-runtime work is never held (the model bypass); a no-cost entry keeps the
pre-grace rotate path; a candidate that cannot prove its wait is never window-released.

---

## 4. The hold vocabulary (what a queued row names)

Every queued row that is not simply next in order names one hold (`GET /v1/queue/rows`, column
`hold`). The wall shows it in words. **Correctness** holds have no time bound and are not counted as
idle with work; **policy** holds end at the job's band window at the latest; **retry** and **entry**
holds end on their own condition.

| Hold | Kind | Ends when | Wall |
|---|---|---|---|
| `named_model_not_loaded` | correctness | the named model's profile is loaded on the slot | NEEDS MODEL |
| `source_budget_exhausted` | correctness | the source is released, or its cooldown lapses | SRC PAUSED |
| `context_fit_deferred` | correctness | an entry the job fits frees | NEEDS ROOM |
| `context_budget_exceeded` | correctness | the job's context budget is met | (typed failure) |
| `capacity_held` | correctness | the entry's capacity frees | (capacity) |
| `model_held` | correctness | the model's hold ends | (model) |
| `maintenance_hold` | policy | the deploy clears its freeze, or the freeze's deadline | DEPLOY HOLD |
| `canary_followup_deferred` | policy | the 7 s turn gap passes | TURN GAP |
| `residency_deferred` | policy | the waiter outranks the cache's cost, or the chain goes quiet | KV KEPT |
| `runtime_group_deferred` | policy | the loaded model's batch is gone, or the job is due | BATCH FIRST |
| `p1_demand_deferred` | policy | the band-1 work queued for the free entry is dispatched or gone, or the job is due | P1 FIRST |
| `elastic_deferred` | policy | the earlier chain entry, busy with band-5 work, frees, or the job is due | BETTER CARD |
| `concurrency_rank_deferred` | policy | the concurrency rank frees | (rank) |
| `cooldown_held` | retry | the per-job refusal cooldown passes | RETRY WAIT |
| `lease_held` | entry | the card's lease is released or flipped | CARD HELD |
| `unreachable` | entry | the remote slot answers again | (slot) OFFLINE |
| `executor_absent` | entry | a slot of the render executor polls | NO EXECUTOR |
| `host_ram_busy` | entry | the host-RAM ledger has room | RAM HELD |
| `park_wait_no_victim` | policy (DECLARED) | a safe victim or parking room appears, or the elastic packet's producer lands | PARK WAIT |

`park_wait_no_victim` is the §4C park-before-eviction named wait ("no safe victim or parking
room") — DECLARED, NOT LIVE on three slots (no producer exists yet: the engine cannot park;
the elastic packet is the producer). The queue-side state model is shipped (`queue/parkstate.go`:
only a positive park acknowledgement credits capacity, and only tokens — never a slot, never a
claim; a duplicate credits once, keyed by operation ID). The row exists so the elastic packet
builds against the name; until its producer lands, no row names it.

`hold=none` on an idle entry means nothing in the queue's vocabulary explains the wait — that is a
scheduler defect, logged `entry_idle_with_work ... hold=none`.

---

## 5. The arbiter refusal vocabulary (what a refused request is told)

The arbiter answers a request it cannot run with a typed refusal bucket. The lease API's wire form
maps each bucket onto `shared/spec/lease.json`'s closed `RefusalState` enum at the wire boundary
(`arbiter/refusalstate.go` — one vocabulary owner, the spec). Every new bucket must land in
`refusalStateTable`/`refusalStateGaps` or it leaks onto a caller's wire unmapped.

| Internal bucket | Wire `RefusalState` | What it means |
|---|---|---|
| `priority_low` | `busy` | a higher-or-equal requester holds the card |
| `higher_priority_waiter` | `busy` | a strictly stronger claim waits (`waiterBar`) |
| `queue_busy` | `queue_busy` | an active queue job holds the card |
| `host_lock` | `host_ram_busy` | the host-RAM ledger fences this card (D19 naming) |
| `holder_unproven` | — | you tried to stop a loaded resident with no live backing |
| `owner_unproven` | — | the holder's identity is unproven |
| `insufficient_vram` | — | free VRAM below the effective floor after stop-wait |
| `not_ready` | — | the slot is not ready |
| `no_card` | — | no card serves this request |
| `still_expiring` | — | a lease is still expiring |
| `deferred` | — | the request is deferred |
| `fenced` | — | an expired/abandoned lease is unreaped; VRAM unobservable |
| `stop_failed` | — | the stop failed |
| `other` | — | anything else; fails loud |

---

## 6. Where the deep detail lives

| If you are working on | Read |
|---|---|
| the queue's holds, ordering, band windows, P1 turns | `core/control/queue/PLAN.md`, `docs/SCHEDULING.md`, `docs/P1_TURN_MODEL.md`, `docs/contracts/queue.md` |
| the arbiter's leases, flips, card demand, graces | `core/control/arbiter/PLAN.md`, `docs/contracts/arbiter.md` |
| the gateway's admission, wire, refusal mapping | `core/control/gateway/PLAN.md`, `docs/contracts/gateway.md`, `arbiter/refusalstate.go` |
| execution, backends, readiness, drain | `core/execution/PLAN.md`, `docs/contracts/execution.md` |
| the registry data the graces read | `core/config/PLAN.md`, `docs/contracts/config-registry.md`, `config/cards.json` |
| the batching rule behind the band windows | `docs/BATCH_RELEASE_PLAN.md`, `docs/an internal design note` |

The knobs themselves are one table in `docs/SCHEDULING.md` §11 and the per-card values in
`config/cards.json`. This page never records a value the registry owns; it names the grace, its owner
and its question, and points at the registry for the number.