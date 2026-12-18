# core/execution

**Plane:** core
**Owner invariant:** Execution runs each admitted job on a card it holds by lease or on a remote slot's frozen endpoint, owning the running generation but never queue state.
**Status:** live as `mg3-execution`.
**Depends on:** `core/config` (personas, cards, slots, unit specs, execution knobs), `core/wire` (the D15 events), `core/control/arbiter` via the lease API (grants, the start ticket); spec `docs/contracts/execution.md`.
**Process shape:** long-running service (`core/cmd/mg3-execution`), sub-packages `lifecycle`, `plane`, `slot`

A managed resident's cold start checks its configured VRAM headroom at the
unit actuator. Demand start and release restore share the check. Warm
adoption requires no cold-start allocation.

## Charter

The execution plane takes the queue's ordered work over D15, acquires the card lease
through the arbiter (local cards; a remote slot runs on its frozen endpoint with no lease),
selects or switches the model for the admitted job, runs it with cancellation and
quiescence proofs, releases at the job boundary and heartbeats. Model backends are their
own systemd units: execution selects, switches and proves readiness, and never spawns one.
Per-slot actors are serial; one slot holds nothing across slots. `slot` is the per-slot
actor and its run, `lifecycle` the unit, switch and recovery mechanisms, `plane` the
composition that builds them from the registry.

## Sources

| Source | Disposition | Notes |
|---|---|---|
| `docs/contracts/execution.md` (INV-execution-1..20) | spec | the contract this package implements |
| `docs/contracts/device-b.md`, `docs/contracts/device-a.md` | spec | the two remote devices |
| the original `a set of internal design notes`, `an internal design note`, (in `the pre-rewrite source`) | REWRITE-GO | serial actors, job-boundary expiry, cancellation, remote-profile control |
| "Remote-profile design" below | record | the device-b remote model-profile port; code and tests cite its section numbers (§1.2, §2.2, §2.3, §2.4) |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | Models are units, never children of `mg3-execution`; its memory ceiling stays a leak guard | operator ruling 2026-11-03 (INV-execution-5 amended) |
| D2 | A lease expires only at a job boundary; the actor that holds it releases it | INV-execution contract; |
| D3 | A remote slot runs on its frozen endpoint with no lease; switching its profile is a serial transaction with an idle return to the anchor | "Remote-profile design" (INV-execution-12/17/19) |
| D4 | Remote slots answer the whole completion, never live deltas | operator 2026-11-02, "device-a and device-b dont require streaming" |
| D5 | A `card@model` chain pin is the job's runtime on a local card; on a remote slot a pin is held against the identity the slot serves (a profiled slot's loaded profile, a profile-free slot's declared runtime) | operator 2026-11-11 (INV-execution-8 pin clause); served-identity clause 2026-11-25 |
| D6 | Every model unit outlives the plane except a host-RAM-excluded one, whose host lock cannot survive a restart: shutdown drains that one while its lease holds (`plane_shutdown`), boot drains it after a crash, the next plane adopts the rest (`Manager.OutlivesPlane`) | operator 2026-11-03; a restart must not cold-load the residents |
| D7 | A join of a warm (parked) lease renews it naming the offered job first; a renewal that is not held or reports a yield ends the park and the offer takes a fresh acquire. A lease held for one runtime never carries a job naming another; a job of another priority is returned without draining the model | INV-execution-20, INV-arbiter-3/12: no job starts past a yield the arbiter would report, and a P1 lease once carried weaker work for seven hours |
| D8 | Every policy hold of the park (`busy_park`, `busy_grace`) yields at the queue's one starvation bound, carried as `wire.Dispatched.Starved` and read through `parkHoldsAgainst`; a P1 park still holds against strictly weaker work; a running generation is never interrupted | INV-queue-6/7; the slot never re-derives starvation |
| D9 | An accepted completion needs a finish reason AND output (content, reasoning or tool calls), else `result_invalid:<detail>`; an in-band stream error becomes a transient `run_failed` with the backend's message | INV-execution-5/11/15 (`slot.ParseCompletion`, `DecodeStreamFailure`) |
| D10 | The idle-flip threshold has one reader and default (`config.ArbiterBounds.ManagedIdleFlip()`), shared by the arbiter and the slot's park grace | a card without the field must not give 30 s from one side and 0 from the other |
| D11 | The unit's `TimeoutStopSec` covers the shutdown bound (`plane.ShutdownBound` = drain + release-all write + stop = 55 s); `installer/render/stoptimeout_test.go` pins it | a unit killed mid-shutdown strands leases |
| D12 | A busy answer names its branch in the evidence phase (`busy_running`, `busy_unservable`, `busy_identity`, `busy_park`, `busy_grace`, `busy_lease_turn`; `preflight` for a refused lease or dark remote) | the count that led to the queue's entry hold |
| D13 | On a remote slot the run's identity is what the admission probe observed serving (`slot.ServedIdentity`, `servedidentity.go`): a job stating another identity (named model, else pin, else a binding the slot can serve) answers `busy_identity`, one the slot can never serve is refused, and `executed_runtime`/`Timings.Model` carry the observed profile, never the declared anchor | : a `card-b-q4`-pinned persona-n job ran on device-b's model-d labeled `card-b-q4` |
| D14 | A queue demand row marked `preempt` (the queue's band-window verdict, wire.ProfileDemand) is the remote entry's switch target at once, before the idle grace and `demand_preemption_seconds` (`ProfilePolicy.Switch`'s `preempt`); the actor still switches only between jobs | operator 2026-11-25, (INV-execution-18 amendment) |
| D15 | A stop record takes the runtime it names; with that one gone it takes the runtime that is loaded, but only one that was loaded when the record arrived. Decisions are numbered on arrival (`grantTable.seq`) and a backend carries the number current at its start (`Backend.born`); a runtime started later is left and logged `flip_stop_superseded`, and the requester's next decision is a new record | audit 2026-12-01: the arbiter's record names the card's resident whatever is loaded. The stop of a job's own grant family waits on the host lock behind that job's swap and took the runtime the swap had just started ("stopped 4 s after its start") |
| D16 | A job reserves its backend from the moment it has it to its boundary (`Backend.Reserve`/`Unreserve`, taken in `cardClient.Complete` before the readiness wait, released by its `defer`); an instructed stop defers on a reserved backend exactly as on a completion in flight (`flip_stop_deferred`) | audit 2026-12-01: the backend was protected only inside the generation request, so a later decision could stop a runtime during a job's readiness wait (up to 3 min on a cold load). The pair lives in one function: a reservation cannot outlive its job |
| D17 | A stop record is acted on once: `grantTable.put` returns 0 for the record the table already holds, and `RecordGrant` actuates only a numbered one | the grant stream is at-least-once and replays retained frames after a reconnect; a replay inside the lease's term ran the stop again on whatever the card had loaded by then (audit 2026-12-01) |
| D18 | The completion's restart retry waits only for a backend that can come back by itself: not ordered to stop, its unit active or activating (`Backend.comingBack`, the helper's own state word through `UnitState`). A unit that reads inactive or failed ends the wait and the run at once; an unreadable state keeps waiting | audit 2026-12-01: a unit nobody restarts (`Restart=no` on the an excluded runtime profiles, a start limit) held the run, its lease and the card until `job_wall_clock_seconds` (an hour) |
| D19 | The mixed-band join refusal (`ev.priority != st.leasePriority`) does not hold a weaker band when the held lease's admitted priority is 1 (`p1AnchorHeld`): the documented same-model free-slot bypass (ABC — "C can bypass B as long as A prio1 same model"). Same-model and free-slot are the gates above the check (capacity, sameRuntime), so the bypass is model-based (coder AND chat), never capability-based; a full slot, a different model or a non-P1 anchor keeps the refusal (fail closed) | operator 2026-12-05/06/07 (docs/contracts/execution.md INV-execution-1 amendment): the P3 coder `63fd8cc7` refused 294× `ack=busy` at this gate while a P1 512K coder chain held the card-1 with free same-model slots (2026-12-06). Mutation-proven: `tests/contracts/execution/same_model_p1_bypass_test.go` |
| D20 | Boot residency: an autonomous resident load happens at boot only when the queue is PROVEN empty (`plane.Options.QueueRows` — `GET <gateway>/v1/queue/rows`' row count at the single ingress). A nonempty boot queue is served first (the actors start unchanged; the first offer's demand-start materializes the resident it targets) and the configured resident returns via the deferred warm (the profile tick re-reads the queue; when it empties, `cardClient.WarmResident` warms once — `boot_residency applied late`) or the ordinary restore-grace path. A persistent queue-read failure fails CLOSED (defer — the warm runs only on a PROVEN empty queue; an unprovable queue is never an empty queue, the boot-residency path never starts a unit on an unproven state — the live bring-up smoke's fence contract — and a queued job's demand-start loads the resident regardless; the deferred re-check warms on the first proven-empty read). A read failure is never an empty queue | operator 2026-12-10 boot-residency policy. Mutation-proven: `tests/contracts/execution/bootresidency_test.go` (gate deleted → the nonempty-queue case warms) |
| D21 | The drain's reach-gated remote abort: a remote entry whose endpoint is positively unreachable cannot hold `Plane.Drain` — while the drain waits (50 ms loop) the remote entries with running jobs are probed every 1 s (2 s bounded ctx, parallel); 3 consecutive probe failures abort the entry's running generations through the existing cooperative cancel seam (`actor.Cancel` → `stepCancel` → `runCancel` drops the stuck POST → typed cancelled terminal → `router.finish`), one `drain_abort entry=… job=… reason=endpoint_unreachable probes=3` line per job; the drain returns nil. A local card entry is never probed or aborted here | the 2026-12-10 11:39 incident: a black-holing remote endpoint gated the whole plane's shutdown to the 30 s drain bound (`remote-device-b` unreachable, one Device-A generation in flight). Mutation-proven: `tests/contracts/execution/drain_remote_gate_test.go` (gate deleted → the unreachable-generation case returns the timeout error) |
| D22 | The profile loop's per-entry switch tick is single-flight and non-blocking for the loop: an entry whose switch attempt is already in flight (the device wait runs to the device's own ready-timeout, up to 300 s) is skipped this tick; the attempt runs in a goroutine from the loop context, and its completion flag clears when it lands. Evidence publishing unchanged; the loop ctx cancel at `Stop` still kills in-flight attempts | audit 2026-12-10 (O14): the sequential profile loop could be blocked up to 300 s by ONE Device-A switch ready-wait — every other entry's idle/switch ticks stalled with it. Unit-proven: `core/execution/plane/tickprofiles_stall_test.go` |
| D23 | A cooperatively aborted run's OWN transport outcome IS the cancel's outcome and lands the typed cancelled terminal — never `result_invalid` (`slot.abortResult`, D1's INV-execution-2/3 amendment). The abort is the run's last real-execution moment: once the actor recorded the cooperative cancel, the run's transport answer is the cut's artifact, not a run failure — an empty body (no payload, no error), ANY ParseCompletion incomplete the abort cut before the backend answered (finished, unfinished or a body that is not a completion), or the exact `context.Canceled` of the aborted request. The 2026-12-10 17:15 incident: an ESC aborted a generating run; the transport answered an empty body, which `ParseCompletion` names as an incomplete (`unfinished=false` — the cut's artifact), and the old read accepted only an UNFINISHED incomplete, so the run terminalized `result_invalid` and the cancel observation was discarded by the failure branch. A real BACKEND failure that raced the cancel (a typed `RunError` the decode owner classified — a capacity refusal, an auth failure, a backend error body) is NOT the abort's outcome and keeps its own error terminal (INV-execution-5: the cancel observation never reclassifies a failed run); an untyped error fails closed to its own terminal. Applies to both the serial floor (`stepComplete`) and the concurrent run set (`completeConcurrent`) — one gate, two paths. Pinned by `abortterminal_test.go` (`TestAbortedEmptyBodyLandsTheTypedCancelledTerminal` — mutation-proven: the old unfinished-only read terminalizes `result_invalid`; `TestAbortedPartialCompletionLandsTheTypedCancelledTerminal`, `TestAbortTransportErrorLandsTheTypedCancelledTerminal`, `TestRealFailureRacingTheCancelKeepsItsErrorTerminal` — the INV-execution-5 contrast) | the operator's 2026-12-10 17:15 incident: an ESC of a generating P1 run terminalized `result_invalid` instead of `cancelled`, discarding the cancel |
| D24 | The stop-coalescing gate's `confirmed` state is a CLAIM, re-proved before it may skip: `unitStopGate` reads the unit's own is-active answer (the liveness source of record, the same `Backend.Alive` reads) when a confirmation would skip a stop record — an ACTIVE unit invalidates the confirmation (`unit_stop_confirm_invalidated`) and the record actuates; an unreadable answer stands (fail closed, `unit_stop_confirm_unreadable`). A start outside the manager (a raw `appctl restart`, a `Restart=always`/`on-failure` resurrection after a crash) reaches no `unitStopReset`, and the re-proof covers every such path without enumerating them. INV-execution-24 amended accordingly | the 2026-12-15 wedge: the arbiter's stop confirmed the card-2 model-s unit stopped at 19:08, a raw restart + a crash resurrection at 19:13–19:15 left the claim stale, and every stop record for 50+ minutes was a log line while the live unit held the card (the 2026-12-12 B1 fix covered three manager start paths, not starts outside the manager). Pinned: `unitstop_coalesce_test.go` `TestAnExternallyRestartedUnitInvalidatesTheConfirmedStop` (RED under the old confirmed-skip behavior, GREEN after) |
| D25 | The arbiter stop-grant's ID is the interruption identity, recorded on the racing-completion `run_failed` (the queue-fixes design note, the 2026-12-11 review line 48). The lifecycle records the stop grant's `GrantID` at the stop (`actuateStop` sets `b.stopGrantID` beside `b.stopInProgress`, cleared with it); `beginCompletionID` — the identity-carrying twin of `beginCompletion` — reports the id ONLY while a stop is IN FLIGHT: a completion racing the in-flight stop loses and carries the grant's id; a completion on an ALREADY-stopped backend (no in-flight stop) or a healthy win reads the EMPTY id — never a stale grant (the single correctness boundary the design names). The id rides `slot.RunError.IncidentID` (additive, opaque; `WithIncident`/`RunErrorf` keep the closed constructors' signatures) and `wire.Err.IncidentID` on the SAME `job.error` (no new event, no new route, never a new code, never sniffed from the message — INV-execution-15b). The REJECTED alternative — a broader per-fault cause token (a unit restart epoch, so an OOM-kill also dedups) — is deferred to the parent as a follow-up row. Pinned by `incidentidentity_test.go` (racing-completion carries the grant id; no-stop completion carries none; stopped-backend reads empty — mutation-proven) | the 2026-12-11 review's exact scenario; the grant-ID shape is the minimal identity that satisfies it and needs no new mint |
| D26 | The boundary's no-park guard (the queue-fixes design note, part 2b; `slot/boundary.go`'s park branch, INV-execution-20a): a FAILED run whose failure carries the arbiter stop's grant identity — D25's `IncidentID`, set ONLY while the arbiter's stop is in flight (`runFailure.incidentID` <- `RunError.IncidentID`) — never parks its lease at the job boundary; it releases outright (`endLease`). The run the stop interrupted is over, and a claim parked past the stop outlives it to the dead-reap while the stop was made for. A PLAIN failed run (empty `incidentID`, no armed yield) keeps the D5 warm-park — the standing lease outliving the job is the law. The boundary has NO direct arbiter-stop knowledge: the stop fact reaches it ONLY through its own run's `incidentID` (or the armed yield), so the guard keys on the arbiter's OWN stop and never on "unit inactive" or "run failed" alone. The arbiter half (the job-terminal seam's release-on-stop + the stop-record) is `core/control/arbiter/PLAN.md` D28 / docs/contracts/arbiter.md | the dead-reap lines: the park branch had no `b.failure` guard, so a failed run whose unit the arbiter just stopped parked its lease for the idle-hold window while the card sat empty and grantable to the waiter the stop was made for. Pinned by `stopclaim_boundary_test.go` (`TestAFailedRunWithTheStopIdentityDoesNotPark` + `TestAPlainFailedRunKeepsItsWarmPark` the D5 negative; mutation-proven: the guard's removal fails the pin) |
| D27 | The config-driven resident restart is a CODE-CONTROLLED VERB (2026-12-17; the restart design note; `restart.go` `Manager.Restart`/`restartLocked`, the unit grammar at the lifecycle boundary, not the wire): the demand `{entry, unit, epoch}` names the CARD's configured resident (the registry's identity, INV-config-5 — never a model), and the verb drains at the job boundary under ONE host-lock acquisition (the Swap shape) and restores the SAME unit. The refusals are RESULT values (err==nil, correlated `restart.result`): `restart_resident_mismatch` (the demand's unit is not the card's configured resident), `restart_unit_active` (a peer unit on the card is still active — the departure check reads active peer units, `managedPeersOf`), `restart_unit_failed` (the unit could not be stopped or started), and `switch_not_idle` past the drain bound (`restartDrainBound`, 200 s, `m.restartBound` the test seam). The drain's in-progress state rides the existing `CodeRunFailed` shape (`b.stopInProgress` + `stopGrantID="restart:<epoch>"`; cardclient.go untouched) — the verb is NOT gated by the arbiter (the ruling); the arbiter is TOLD through its bounded restart window (`core/control/arbiter/PLAN.md` D29 / INV-arbiter-15) and never releases the interactive hold. The route is `POST /v1/runtime/restart` (`core/control/gateway/restart.go`, docs/contracts/gateway.md) | the row's defect: a config edit + a raw appctl restart read as a plain resident stop, the arbiter released the interactive hold and a queued different-model job flipped the card seven times in 25 minutes (14:34-14:59), cutting three live generations. Pinned by `restart_test.go` (`TestRestartDrainsThenRestoresTheSameModel`, `TestRestartRefusesWhileAGenerationIsLivePastTheBound`; mutation-proven: the drain collapse fails the first) |

## Target interface

- `slot.New(...)` — one serial actor per card or remote slot; run errors typed
  (`RunError`, `ClassifyRefusalCode`).
- `lifecycle` — `NewManager`, `NewSwitcher`, `NewRemoteSlot`, `NewRecoverer`,
  `NewDeviceRecoverer`, `NewIdleRuntime`, `ColdStart`, `GuardedLease`, `DemandPreemptionFrom`.
- `plane.Build(...)` — composes the actors and their seams from the registry for `core/cmd/mg3-execution`.
- Boot residency (D20): `plane.Options.QueueRows` reads the queue's row count at the single ingress;
  `plane.bootResidency` (launched by `Start`, aside the actors) warms the configured residents only on a
  proven-empty queue, else defers to the profile tick's `deferredBootResidency`; the warm is
  `cardClient.WarmResident` (the proven start/adopt transaction, never a second start path).
- Drain (D21): `Plane.Drain` keeps its 50 ms wait loop and adds a 1 s reach-probe ticker — remote entries
  with running jobs (`router.runningOnRemote`) are probed in parallel (2 s bounded ctx); 3 consecutive
  probe failures abort the entry's generations through the cooperative cancel seam and the drain returns
  nil. Local entries are never probed or aborted.
- Profile tick (D22): `tickProfiles` starts each entry's switch tick single-flight and non-blocking
  (`tickSwitchAsync`, per-entry in-flight flag on the Plane; the seam `DrainSwitchTicksForTest`).
- On the wire: consumes `job.dispatched`/`job.cancel`, emits `job.offer_ack`, `job.progress`,
  `job.result`, `job.error`, `job.quiescent`, `profile.state` (`core/wire`). A
  `job.quiescent` names the one job whose run ended (`job_id`, with its non-empty capability);
  only the drained plane's shutdown sends the empty release-all.
- The start ticket (`lifecycle.UnitTicket`) carries the admitted `host_ram_bytes` the arbiter's ledger sent on the
  grant record (`wire.RuntimeGrant.HostRAMBytes`, `shared/spec/system-unit-admission-ticket.json`).

## Remote-profile design

Reduced from the 2026-10-28 device-b design record to what code cites. Section numbers stay.

### 1.2 device-b device facts (read 2026-10-28)

The device runs a fixed-argv controller (serve`, hardcoded `/usr/bin/llama-server`) under a forced-command
ssh key. A profile is a model file with a pinned whole-file sha256, a context and a `gpu_kv` flag; selection is
`{"profile": <name>}`; a transition refuses when busy, saves and restores the KV slot with receipts, stops, writes
the selection, starts, waits ready and rolls back fully on failure. mg3 reads the device through the registry's
`slots.<entry>.profiles` (INV-config-8/14); the live profile set is in `docs/contracts/device-b.md`. The device pack and
provisioning belong to `installer/`.

### 2.2 INV-execution-17/19: the remote profile switch transaction

1. The remote entry's serial actor is the ONLY switcher (INV-execution-9). Preconditions, all positive (any missing
   refuses): no running job on the actor; offers answered busy for the whole transaction; no unresolved ownership;
   the endpoint positively idle (`busy: false`, physical identity verified); the latch permits
   (`SwitchLatch.MaySwitch`, `recovery.go`). Transaction: select, device-side atomic transition with KV save/restore
   receipts and rollback, host-side post-verify (fresh status plus the advertised-model probe), re-report
   `profile.state`. A failure latches (60 s; clears when no demand remains or the loaded profile satisfies the
   request) and is never blindly retried; receipts are retained (`SwitchReceipt`). A switch is not execution
   authority: dispatch still requires the INV-queue-14 hold to clear on the EXACT reported profile (fail closed,
   `core/control/queue/namedmodel.go`).
2. INV-config-8 carries the optional `profiles` block and `idle_grace_seconds`; INV-config-14 pins every profile
   artifact's whole-file sha256 (a mismatch refuses the artifact by name).
3. INV-queue-17: the queue publishes named-profile demand per entry (`profile.demand`); demand is never authority.
4. INV-execution-12 (rules 3/4) is unchanged; the demand-driven switch and preemption are INV-execution-17's inputs.

### 2.3 INV-execution-5 reconciliation (decision ownership)

INV-execution-5 governs local backends (units started on the arbiter's `runtime.grant`; the grant gate exists for the
host-RAM exclusion class, INV-execution-6). A remote slot is lease-free and its backend is the remote host's own unit,
so its profile switch is governed by INV-execution-17 (the serial actor's exclusive entry ownership plus positive idle
evidence plus the INV-execution-12 policy). `runtime.grant` is NOT extended to remote entries.

### 2.4 Switch decision, demand feed, idle-grace owner

- Decision (pure, `lifecycle`): target = the highest-priority pending explicit profile demand naming a registered
  profile, else the chat anchor; idle return to the anchor after the grace with no demand (`profile.go`); the grace is
  honored on every switch; a bounded named-demand preemption (default 75 s,
  `execution.demand_preemption_seconds`; 0 = disabled, INV-config-15); cold path when unreachable (`ColdStart`
  evidence gates). All clocks are the actor's monotonic activity clock. ACTIVITY = a real generation start (the
  dispatch commit; a preflight failure never reaches it) + a physical identity change + a successful switch.
- Demand feed: `profile.demand` `{entry, profile|null, source: "queue"|"operator"}`, a wake-class
  control-to-execution event that mints no authority, routed only to the named entry's actor (`plane/router.go`).
- Idle-grace restore owner: the remote entry's serial actor's idle-wait tick in this package; nothing in the queue or
  gateway may switch a model.
- Integrity: every profile artifact digest is verified at registration and at publish/transfer (pinned whole-file
  sha256, exact size, five distributed 1 MiB range hashes before a rename publishes the final name), by `installer/`.

## Non-goals

- Ordering and admission: `core/control/queue`, `core/control/gateway`.
- Who gets a card: `core/control/arbiter`. Rendering units: `installer/`.
- The Device-A launcher's argv: `host supervision`.

## Acceptance

- `go test ./core/execution/... ./tests/contracts/execution/` green.
- Live: a job dispatched over D15 runs on its granted card and its result lands on the
  durable row with telemetry (INV-execution-13).

## Provenance

Decisions come from `docs/contracts/execution.md` and the operator rulings dated in the rows (2026-11-02 to
2026-11-18); D6-D12 are each one incident's fix, named. The remote-profile section is the
2026-10-28 device-b port design (packets P1-P6, all landed).
