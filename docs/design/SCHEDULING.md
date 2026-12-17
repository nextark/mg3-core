# Scheduling: how work gets a card

The mechanism as it runs, in plain words, for the operator and for a coder who has to change it. Who runs
at which band is `docs/an internal design note`. The exact rules are the contracts (`docs/contracts/queue.md`,
`arbiter.md`, `gateway.md`, `execution.md`); where this page and a contract differ, the contract is right
and this page is wrong. The rulings and the evidence behind the rules are `docs/QUEUE_PLAN.md`
(2026-11-25) and `docs/BATCH_RELEASE_PLAN.md` (2026-11-26). Verified against the code on 2026-12-01.

## 1. The parts

| Part | Where | What it decides |
|---|---|---|
| Gateway | `core/control/gateway` | Admission. Everything enters `127.0.0.1:9090` and becomes a queue row. |
| Queue | `core/control/queue` | Order and eligibility. One store (`queue.sqlite3`), LLM rows and render rows alike. |
| Arbiter | `core/control/arbiter` | Who holds a card. One lease per card, the host-RAM ledger, when a model is stopped and brought back. |
| Execution | `core/execution` | One serial actor per card and per remote slot. Starts and stops model units, runs the completion. |
| Render lane | `core/control/gateway/render_lane.go` | The queue's second offer channel: an executor's slots (External's the render backend) instead of an actor. |

A job waits in the queue, is offered to one entry of its chain, takes that card's lease from the arbiter and
runs. Nothing schedules outside the queue; the arbiter never picks a job, and the queue never stops a model.

## 2. Bands and their wait windows

Priority is the band, 1 to 5, as the caller declared it or the persona's default. Each band has one wait
window (`queue.band_wait_secs`): **P1 15 min, P2 15, P3 30, P4 60, P5 120** (P1 was 5 min until
`4fa38658`, 2026-12-10: "we dont change runtime every five minutes"). The window does two things:

- A job that has waited its window is **due**: it ages one band (never into 1; band 2 does not age), ranks
  first in its band and takes the card at the next job boundary.
- Every policy hold below ends at the held job's window, with one named exception: the cross-runtime
  reload-cost hold on a local card (a different-model P1 waiter may not flip an entry that still has a
  P1 active — 2026-12-09, D38) is cost-sized, not window-sized: the due waiter flips the moment the
  entry goes quiet past the reload cost, and its due rank then outranks the loaded model's work in the
  general dispatch.

A stronger band always goes first. A running job is never interrupted.

## 3. Batching: the loaded model first

Inside a band the queue is not first in, first out across models. Work for the model a card has loaded goes
first; a job for another model waits (`runtime_group_deferred`) until one of these:

- it is in a stronger band than the loaded model's queued work;
- it is due (§2);
- the loaded model's batch runs dry. Only work that could really run on that card in this pass counts as
  the batch: work in a correctness hold, in its refusal cooldown, held by a deploy, or bound to a runtime
  the entry breaker demoted there does not (2026-12-01);
- it is a band-1 coder turn (a job with a conversation session), 15 s after the card's last switch or turn
  end.

After a switch the model that lost the card counts its wait from the switch, so batches alternate; they
never ping-pong job by job. First in, first out orders only jobs for the same model.

## 4. Which card: the chain walk

A persona names its cards in order (`card_chain`), each optionally pinned to a model (`card@model`). The
walk offers the job to the first entry that passes all of these, and skips the rest for this pass:

| Check | Skipped when | Hold shown |
|---|---|---|
| Free | the entry runs a job, or its lease is held by someone else | `lease_held`, or none (the job is next) |
| Reachable | a remote slot does not answer | `unreachable` |
| Band-1 demand | a queued band-1 job could run on this entry, and this job is weaker and not due. A band-1 job that can never run there (the card does not serve its model) reserves nothing | none (it takes the next entry) |
| Entry breaker | the last 3 jobs this entry accepted for this runtime all failed `run_failed`; skipped for the breaker's hold | none |
| Fit | the job's prompt estimate plus its output reserve does not fit the entry's context | `context_fit_deferred` when no free entry fits |
| Batch | taking this entry would switch away a model that still has queued work (§3) | `runtime_group_deferred` |

A job that fits no entry of its chain at all fails at once with `context_length_exceeded`; it never waits.
A job whose chain is exhausted stays queued. It is never failed for waiting.

## 5. Conversations: the turn gap and the warm cache

- **Turn gap** (`canary_followup_deferred`): for 7 s after a conversation's job is accepted and 7 s after its
  turn ends, a job of another conversation that is no stronger does not take that entry. The window stands
  on the entry that ran the turn.
- **P1 turn model** (the turn owner, the 20 s tool gap, the KV reservation, the coder/context
  ranking, and the **cross-runtime reload-cost grace** — a different-runtime job waits the card's
  measured reload cost while ANY slot of the entry has a P1 active, the 2026-12-09 fix to the
  rotate path; on a multi-slot card the hold reads the entry's activity across all its slots,
  not the single tracked owner):
  `docs/P1_TURN_MODEL.md` (incl. §6.2 the timing ruleset by same-slot / same-runtime / cross-runtime
  and §6.3 the cross-slot-vs-cross-runtime audit). That page is the shadow doc for
  `core/control/queue/p1turn.go`; it also names the open gap where a smaller-context owner's tool
  gap holds a larger-context coder.
- **Warm cache** (`residency_deferred`): a card that holds a conversation's cache is not handed to a waiter
  whose band does not outrank the cost of rebuilding it (13 s or more: only band 1; over 1.6 s: bands 1
  and 2). A live band-1 chain keeps its card while it is active (300 s window). The hold covers only the card
  that chain uses.

## 6. When a job ends: warm holds are for interactive work only

A request is **interactive** when it carries a conversation session (his coder) or its persona is listed in
`queue.interactive_personas` (his chat: root, persona-th, persona-k, persona-si, persona-n). Everything else is **batch**:
External, the panels, the workers, the renderers, the renders.

- After interactive work the arbiter keeps the model warm: the flip cool-off, the idle-flip window, the
  restore grace and the flip hold apply.
- After batch work none of them applies. With no queued, prepared or running job left for the loaded model,
  the card goes to the best waiter at once. The model load is the accepted cost.
- A batch caller with more coming may say `"batch": {"id": "...", "more": true}`. The model then stays for
  at most `batch_gap_secs` (540 s) against a strictly weaker waiter. A stronger waiter still goes at once.
- An owed restore of the resident does not start while a claim waits for that card.

## 7. External's renders in the same queue

A render job is a queue row (`kind: render`). The executor registers it, mg3 decides when and on which of
its cards it runs, the executor's slots pull their assignments.

1. `POST /v1/render/jobs` registers a job: executor, its own reference, priority, model, media, the cards it
   may use, the VRAM and host RAM it needs. The same reference never makes a second row; a queued row
   takes a changed priority.
2. A slot long-polls `POST /v1/render/next` naming its cards. A render job with no slot waiting is held
   `executor_absent`.
3. The queue offers the job like any other. The lane claims the card from the arbiter under the owner
   `render:<job_id>` (or renews the executor's parked lease). Granted: the poll answers with the card and
   the lease. Refused for VRAM: the walk tries the job's next card. Refused otherwise: the job stays queued
   (`lease_held`, `host_ram_busy`) and the claim stands as waiting demand.
4. The slot posts progress at least every `heartbeat_secs` (the card's heartbeat timeout / 6: 30 s). Each
   post renews the lease. No progress for the heartbeat timeout (180 s): the job fails `render_stalled` and
   the card is released.
5. `POST /v1/render/jobs/{id}/finish` ends it. The executor's lease may park for its next job; a park
   nobody takes ends at its deadline.

Band-1 LLM work always goes before a render (ruling 8). A render row is batch (§6). After a control restart
the lane rebuilds its running jobs from the rows and the `render:` leases and renews each lease at once.

What is on the lane today: External's `generate` (pictures), behind its switch `MG3_RENDER_LANE_KINDS`.
External's other kinds still claim a card directly (`/api/gpu/*`); those show as external claims, not as rows.
Retiring the direct claims is Packet F of the queue plan and waits for his word.

## 8. No idle card with work

At the end of every pass the queue checks each chain entry: is it free for some queued job that is in no
correctness hold and not held by a deploy? If so the entry is **idle with work** and the spell is timed.
A spell longer than `queue.idle_with_work_alarm_secs` (120 s, above every short hold: 7 s turn gap, 15 s
coder grace, 30 s park grace) is logged `entry_idle_with_work entry= secs= priority= hold=`; the standing
spell is `idle_with_work_now` on that entry in `GET /v1/queue/metrics`, the day's total
`idle_with_work_secs_24h`. Both name the best waiting job and the hold that keeps it. Three holds last as
long as the job's band window and so can pass the alarm: `runtime_group_deferred`, `p1_demand_deferred`
and `elastic_deferred`. A line that names one of them is the queue doing what was ruled. `hold=none` means
nothing in the queue's vocabulary explains the wait, which is a scheduler defect.

## 9. Deploys

`mgctl deploy` freezes new work at every priority (`maintenance_hold` on every queued row), lets running
work finish, swaps the planes at the job boundary, verifies and clears the freeze. The freeze is durable
across the control restart and ends by itself after at most 31 minutes if the client vanishes. Since
2026-12-01 the clear is asked again until the restarted gateway answers, and a `fatal error:` line in a
plane's journal fails the verification as a `panic:` does. Undo: `mg3-revert` (`mg3-revert help`).

## 10. The holds

Every queued row that is not simply next in order names one hold (`GET /v1/queue/rows`, `hold`). The wall
shows it in the words of the last column.

| Hold | Kind | Ends when | Wall |
|---|---|---|---|
| `named_model_not_loaded` | correctness | the named model's profile is loaded on the slot | NEEDS MODEL |
| `source_budget_exhausted` | correctness | the source is released, or its cooldown lapses | SRC PAUSED |
| `context_fit_deferred` | correctness | an entry the job fits frees | NEEDS ROOM |
| `maintenance_hold` | policy | the deploy clears its freeze, or the freeze's deadline | DEPLOY HOLD |
| `canary_followup_deferred` | policy | the 7 s turn gap passes | TURN GAP |
| `residency_deferred` | policy | the waiter outranks the cache's cost, or the chain goes quiet | KV KEPT |
| `runtime_group_deferred` | policy | the loaded model's batch is gone, or the job is due | BATCH FIRST |
| `p1_demand_deferred` | policy | the band-1 work queued for the free entry is dispatched or gone, or the job is due | P1 FIRST |
| `elastic_deferred` | policy | the earlier entry of the chain, busy with band-5 work, frees, or the job is due | BETTER CARD |
| `cooldown_held` | retry | the per-job refusal cooldown passes | RETRY WAIT |
| `lease_held` | entry | the card's lease is released or flipped | CARD HELD |
| `unreachable` | entry | the remote slot answers again | (slot) OFFLINE |
| `executor_absent` | entry | a slot of the render executor polls | NO EXECUTOR |
| `host_ram_busy` | entry | the host-RAM ledger has room | RAM HELD |

Correctness holds have no time bound and are not counted as idle with work; policy holds end at the job's
band window at the latest.

## 11. The knobs

| Key | Where | Today | Meaning |
|---|---|---|---|
| `queue.band_wait_secs` | `config/cards.json` | 900 / 900 / 1800 / 3600 / 7200 | the band windows (§2) |
| `queue.interactive_personas` | `config/cards.json` | root, persona-th, persona-k, persona-si, persona-n | his chat (§6) |
| `queue.idle_with_work_alarm_secs` | `config/cards.json` | 120 | the idle alarm (§8) |
| `queue.job_wall_clock_seconds` | `config/cards.json` | 3600 | the longest one run may take |
| `batch_gap_secs` | per card | 540 | how long `more: true` keeps a model against a weaker waiter |
| `managed_idle_flip_secs` | per card | card-1: 30, card-2: 3600 | how long an idle managed lease keeps its card from a claim |
| `restore_grace_secs` | per card | card-1: 60, card-2: 3600 | how long a freed card waits before its resident is brought back |
| `flip_cooloff_secs` | per card | 120 | a model interactive work used this recently is not flipped away |
| `flip_hold_secs` | per card | 600 | after a flip, how long the resident's restore is deferred (the anti-thrash) |
| `refusal_fresh_secs` | per card | 300 | how long a waiting claim lives without being asked again |
| `heartbeat_timeout_secs` | per card | 180 | a lease's life between renewals; the render stall bound |
| `render.executors` | `config/cards.json` | external: both cards, capacity 1000 | who may register render jobs and where |

The card-2's two 3600 s values date from `a prior kernel revision` (2026-11-28) and are an open question for him
(`core/control/arbiter/TODO.md` AA-1). Since 2026-12-01 a waiting claim's retry hint is bounded by the
claim's own life, so those values can no longer strand a card behind a lapsed claim.

## 12. How to watch it (read-only)

```sh
curl -s 127.0.0.1:9090/v1/queue          | jq    # counts, cards, what frees when
curl -s 127.0.0.1:9090/v1/queue/rows     | jq    # every row in queue order, with its hold
curl -s 127.0.0.1:9090/v1/queue/metrics  | jq    # per entry: loaded model, switches, load times, idle_with_work_now; per band: waits against the window; the render lane
curl -s 127.0.0.1:9090/api/gpu/status    | jq    # leases, waiting claims, external claims
journalctl -u mg3-control --since -1h | grep -E 'dispatch_hold|entry_idle_with_work|lease_event|managed_claim|render_stalled'
journalctl -u mg3-execution --since -1h | grep -E 'flip_stop_deferred|flip_stop_superseded|flip_stop_failed'
```

`dispatch_hold` names every reason a job was held in a pass (one line per job per 30 s). `lease_event` and
`managed_claim` are the arbiter's grants, refusals, flips and reaps, each with the rule it used.
`flip_stop_deferred` is a stop that waited for live work; `flip_stop_superseded` is a stop that found a
runtime started after its decision and left it.

## 13. The 2026-12-01 audit

The queue, gateway, arbiter and execution code of 2026-11-25 to 2026-12-01 was read against the contracts
and fixed where it left a card idle, leased for nobody, or stopped under a job. Each fix has a test that
fails without it; `docs/CHANGELOG.md` 2026-12-01 has one entry per package. What the audit found and did
not fix is open work with its acceptance in the package `TODO.md`: queue QA-1..4, gateway GA-1..6, arbiter
AA-1..7, execution E-ack, E-stop, E-more, E-grants, E-cool. `docs/HANDOVER.md` §4 orders them.
