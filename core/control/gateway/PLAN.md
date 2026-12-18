# core/control/gateway

**Plane:** core
**Owner invariant:** Every LLM request enters through this one door on :9090 and is admitted exactly once under a stable identity, with no GPU, lease or backend port owned here.
**Status:** live in `mg3-control` (`0.0.0.0:9090`, LAN-trusted, WAN-blocked) with the control side of the D15 stream on `127.0.0.1:9101`.
**Depends on:** `core/config` (personas, priorities), `core/control/queue` (admission, rows), `core/control/arbiter` (the lease API it fronts), `core/wire` (every shape it speaks); spec `docs/contracts/gateway.md`.
**Process shape:** library composed into `mg3-control`

## Charter

The single ingress for all LLM traffic. It speaks the OpenAI-compatible chat surface and
the async receipt surface, admits each job exactly once under a stable identity (a retry
mints no second generation), hands it to the durable queue and answers status, receipt and
generation reads. It fronts the arbiter's lease API for out-of-tree callers (the spec
dialect and the retired arbiter's legacy dialect) and hosts the control side of the D15
stream to `mg3-execution`. It owns no GPU, lease or backend port: callers never reach a
model except through it.

## Sources

| Source | Disposition | Notes |
|---|---|---|
| `docs/contracts/gateway.md` (INV-gateway-1..10), `docs/contracts/device-b.md` | spec | the contract this package implements |
| the original `an internal design note` §1/§4, `an internal design note` (in `the pre-rewrite source`) | REWRITE-GO | single ingress, receipts, admission semantics; the legacy lease dialect keeps the retired arbiter's words (`legacy_lease.go`) |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | No authentication on :9090; LAN-trusted, WAN-blocked, per-route auth deferred to the trigger "a caller outside the LAN" | operator ruling 2026-10-28, amended R1 2026-11-09 (`docs/contracts/gateway.md` §Purpose) |
| D2 | A caller-gone stream cancels the run; interrupted work survives only by the INV-gateway-8 successor resume | (operator law): never detach job lifetime from the caller socket |
| D3 | The declared priority 1-5 is honored as-is; absent it, the persona's `priority.default` | pure priority (DOMAIN_SHAPE, `docs/an internal design note`); never a job class or model label |
| D4 | `GET /api/gpu/status` is a real read of the pinned `GpuStatusResponse`, never the lease action decoder; an unreadable store answers 503, never an empty list | |
| D5 | Only the D15 stream and the optional pprof door bind loopback | R1: the public door is LAN-wide by design |
| D6 | A `job.quiescent` releases only the job it names; a capability-only frame releases nothing; the empty frame is the release-all | the durable `released` flag is boot recovery's proof a run is over, so it must be true per job |
| D7 | The restart rule runs at boot and again at every execution reconnect (`recovery.go`, `stream_reconcile terminalized job=… code=worker_restarted`): a running row the new execution does not carry is terminalized | no zombie running rows after an `mg3-execution` restart (863155eb) |
| D8 | A frame is acked and marked seen only after it routed; an offer answer names its frame (`offer_seq`, `offer_epoch`) and resolves the offer once; a reconnect's first frame is its hello | a rejected frame must never be lost silently; a retransmitted or stale answer must not settle a fresh offer (`core/wire` D6) |
| D9 | Error bodies are dual-emitted: the reference `{"error":{...}}` plus the same members flat | `mg3_shared.wire.client._error_from` reads the flat `code`; the flat half is deletable once that parser unwraps `error` |
| D10 | `result.model`/`result.service` project the row's executed-runtime key and telemetry; provenance is never invented; a run on a remote slot is served by the device, never by a local unit of the same key | `resultview.go`; the executed runtime of a remote run is the observed profile |
| D11 | The render lane (`render_lane.go`, `render_routes.go`; INV-queue-26): the render executors' offer channel, built by `New` over the same queue and arbiter. The stream listener (the pumps' seam) delegates `queue.RenderAdmit` to it, so the existing per-card lanes run render jobs too; a slot's long poll (`POST /v1/render/next`) waits for an assignment; the lane claims the card through `callArbiter` (the one decision->sink seam) under the stable owner `render:<job_id>` with mg3-control's pid, delivers the job to the oldest waiting slot of its executor that lists the card, renews the lease at each progress post, fails a job with no beat for the card's `heartbeat_timeout_secs` `render_stalled` (its sweeper, every heartbeat_secs = timeout / 6), and at a finish parks the lease for the card's `managed_idle_flip_secs` when `Queue.NextFor` names a render job of the same executor, else releases it. While it runs or parks a job on a card it is that card's loaded runtime (`ReportedProfiles.SetRenderRuntime`) and the LLM channel reads the card busy. Boot recovery and the reconnect rule skip render rows; the lane rebuilds from the running render rows and the arbiter's `render:` leases | operator 2026-11-25 rulings 2, 3, 5 and 6; "no caps": a stall is missing heartbeats only |
| D11a | The lease gateway checks the exact job and card of each queue-backed acquire against the queue's active offer. Waiting receipts reach the arbiter as waiting demand. A receipt read error refuses admission. | Render and managed offers share the authority check and decision sink. |
| D11b | A direct unit-less acquire honors the same live P1 and coding follow-up hold as a queued render offer. The gateway derives the hold from the queue's card state. | `TestDirectExternalLeaseHonorsCodingToolFollowup`. |
| D12 | The render lane holds for a poll, a park and a restart only what stands (2026-12-01 audit). A poll that ends while its card is being claimed is answered by that offer and its slot leaves the line; a park whose lease an offer is renewing is marked claimed and the sweep leaves it; a stall the sweep found is ended only while the lane still records the run; a park nobody takes is released by a sweep at its deadline; after a control start `Rebuild` renews every adopted lease under the new process and is repeated by the sweeper until it has succeeded once. Rebuild and sweeper start in the serving boot (`wireGateway`), never in the composition `--dry-run` shares. | Each was a way to leave a card leased or "busy" for nobody, or a job running with no lease: a refused claim put a dead slot back in line (the handler never returned, every pass claimed the card again); a lapsed park was released after its renewal for the next job was granted; a rebuilt lease named the process that died; a dry run released the live store's render leases. |
| D13 | The async route answers one body: the replay for a streaming request whose generation is completed, the receipt for every other request (`handleChatAsync`, `streamReplayIfReady`). | It wrote the receipt and then, for `stream: true`, polled the generation for up to 300 s and appended SSE to the JSON already sent; the contract says the route never blocks. |
| D14 | A late accept is adopted on the entry its offer went to: the frame the offer bound drops keeps its entry by job (`dropped`, consumed by its answer, removed when the job ends), and an entry's mark is cleared only by the job that holds it (`dropMarkLocked`) | 2026-12-01 audit (execution E-ack): an admission that swaps a model in can outlast the 90 s bound; the accept was adopted with no entry, the card read free for the whole run and every queued job was offered there and answered busy. The bound and the admission's order stay as their contracts pin them |
| D17 | The deploy drain route journal-lines EVERY POST and DELETE: an entry line before the queue call (`queue_drain method=POST/DELETE … received`, POST adds `freeze_all=` and `until=`) and an outcome line after it (`outcome=start` with the deadline, `outcome=refused code=<the queue's code>`, `outcome=error error=…`, or `released=true/false` for DELETE), each with `elapsed_ms` for the queue call's wall-clock span. GET stays line-free (the deploy tooling polls it; a line per poll is journal noise). The queue's own `queue_drain start`/`release` lines stand unchanged (they are the queue package's record). No behavior, wire shape, or refusal changes — observability only | the 2026-12-12 freeze incident: the freeze POST and the named DELETE TIMED OUT with no record at all while GET stayed responsive — the cause stayed unproven for days because nothing on the write path left a line. With the entry+outcome pair, a hang in the queue names itself (received, never returned), a refusal names its code, and a named no-op release names `released=false`; recurrence needs no live observation. Pinned by `drain_journal_test.go` `TestQueueDrainJournalLinesEveryOutcome` (every outcome line asserted, entry-before-outcome ordered, GET asserted line-free; serial: it captures the process log) |
| D18 | The legacy lease route (the retired dialect, `serveLegacyLease`) journal-lines the READBACK the clockwatch row owed: `legacy_lease action=status card=… client=… leased=<bool> lease_id=… owner=… prio=… remaining_s=…` on every status read (the owner is the holder's own client; a render-lane claim resolves to its executor), and one line per acquire/renew/release naming the arbiter's wire answer (`outcome=granted/released/renewed/busy/…` + the lease id; the release-with-next adds `next_recorded=`), the two named early refusals, and the unsupported action. The D15 decision record still crosses the arbiter→sink seam separately (the gateway's record of the DECISION); this line is the LEGACY client's view — the one the old-dialect caller's comparison keys on. Frequency is bounded by the client (its startup probes, its release-with-next, its renews — never a per-tick poll; the retired dial's status was a startup gate). No behavior, wire shape, or refusal changes — the projections are byte-identical; observability only | the 2026-11-28 clockwatch row: the acceptance owed the canonical-vs-legacy lease comparison on a due assignment (did the legacy `action=status` read see the render lane's lease, and to whom), which could only be observed live. With this line, the next due assignment self-records the readback in the control journal next to the render lane's own lines (the canonical half, already journaled) — the comparison is a grep. Pinned by `core/control/gateway/legacy_lease_test.go` `TestLegacyLeaseJournalLinesTheReadback` (free-card status, leased status naming the owner, a refused acquire, the release-without-next; serial: it captures the process log) |
| D19 | The config-driven resident restart route (`POST /v1/runtime/restart`, 2026-12-17; the restart design note; `restart.go`, INV-arbiter-15): the operator's own sanctioned door for a resident restart — OPEN like every other route (operator ruling 2026-10-28, no auth). The body names `{entry, unit, epoch}`; the route validates the grammar (a malformed body, a unit no model names, an ungoverned entry — all named refusals, never a seam call), resolves the unit's model from the registry (`modelForUnit` — the route is the one place that knows the unit it announced), MINTS the arbiter's restart window at the demand arrival (the ONE mint site — the verb is NOT gated by the arbiter, the ruling; INV-arbiter-15), and forwards the demand to the execution plane's `Manager.Restart` as the disclosed `runtime.restart` event (`SendRuntimeRestart` seam — the lifecycle family's outbox discipline). The correlated `restart.result` frame (`wire.RestartResult`, the same {entry, unit, epoch} plus ok/reason/detail) is read bounded (`restartResultBound`, 210 s — the verb's drain bound plus margin): the caller reads `restored` or `blocked` with the verb's named refusal (`restart_resident_mismatch` / `restart_unit_active` / `restart_unit_failed` / `switch_not_idle`), never only a submission receipt. A silent plane reads `restarting`; an unwired seam reads `restart_seam_unwired`; a refusing seam reads `restart_refused` (fail closed — never a fake restored). The arbiter's window clears at the correlated result (`NoteRestartResult`), the TTL backstop, or a positive peer-model report (INV-arbiter-15); the interactive hold STANDS across the restart | the row's defect: a config edit + a raw appctl restart read as a plain resident stop, the arbiter released the interactive hold and a queued different-model job flipped the card seven times in 25 minutes (14:34-14:59), cutting three live generations. The RECEIVE-SIDE REQUIREMENT (a live-window finding): the demand crosses the control<->execution stream as `runtime.restart`, so the execution side's inbound decoder (`core/wire/streamclient.go` `decodeInbound`) MUST consume `EventRuntimeRestart` — the first cut left it out of the consumed set, the frame hit the default branch, was counted unrouted, and `Manager.Restart` never ran while the arbiter's window stood (the route answered `restarting`, never `restored`). A control->execution lifecycle demand that the router's `handleEvent` routes MUST appear in `decodeInbound`'s consumed set; the receive path is pinned by `core/wire/streamclient_restart_test.go` (drives the real `readLoop`, mutation-proven: dropping the kind fails it) |

The arbiter's `higher_priority_waiter` offer refusal records the retry hint for
the offered job on that entry. Other jobs at the same priority can still be
offered, including jobs that qualify for the coder tie-break. Entry-wide
lease refusals use the existing band hold.

## Target interface

- Chat: `POST /v1/chat/completions` (sync and streamed), `POST /v1/chat/completions/async`.
- Jobs: `GET /v1/jobs/{jobID}`, `POST /v1/jobs/{jobID}/resume`, `POST /v1/jobs/{jobID}/cancel`,
  `GET /v1/generations/{genID}`.
- Queue reads: `GET /v1/queue`, `GET /v1/queue/rows`, `GET /v1/queue/metrics`; the deploy drain: `GET|POST|DELETE /v1/queue/drain` (INV-queue-24).
- Render surface (D11): `POST /v1/render/jobs`, `POST /v1/render/next`, `POST /v1/render/jobs/{jobID}/progress`,
  `POST /v1/render/jobs/{jobID}/finish`; Go: `Server.RenderLane()` (`Rebuild`, `Run`, `Sweep`, `RenderRuntime`),
  `StreamListener.SetRenderLane`.
- Leases: `/api/gpu/lease` (spec and legacy dialects), `GET /api/gpu/status`.
- Runtime: `POST /v1/runtime/{slot}/wake`; prepared jobs: `/v1/prepared/{prepare,replace,release,abandon,wait}`.
- Go: `New(reg, q, a, opts) (*Server, error)`; `StreamListener` (D15 control side, `BootRecover`, `entryhold.go` offer holds).
- `GET /api/gpu/status` reports `remote-device-b` under its anchor profile name `card-b-q4` (the plane's identity match; `docs/contracts/device-b.md` §3 records it as deliberate, do not fix the artifacts into agreement).

## Non-goals

- Ordering and holds: `core/control/queue`. Card ownership: `core/control/arbiter`.
- Running a job: `core/execution`. The Python client: `shared/py/wire`.
- Edge callers' adapters: the edge plane.

## Acceptance

- `go test ./core/control/gateway/... ./tests/contracts/gateway/` green (also under `-race`).
- Live: every LLM caller reaches a model only through:9090.

## Provenance

From `docs/contracts/gateway.md` §Purpose, the route table (`authz.go`) and /O25.
The 2026-10-28 operator ruling stripped admission to pure priority (no auth, no job class, `model` names a
persona; superseded invariants are recorded in `an internal design note`). D7 is commit 863155eb.


Batch-release F4: interactive admission requires native/fork session provenance.
Persona membership, including configured chat persona names, is insufficient:
timer and background work can use those names. Sessionless real chat currently
falls back to batch classification until its caller carries session provenance;
no synthetic purpose/class marker is accepted as proof.

F6 compatibility: a hintless lease acquire omits `batch` entirely (`*wire.Batch`),
so an older strict-decoding control can receive it during rolling deployment.
