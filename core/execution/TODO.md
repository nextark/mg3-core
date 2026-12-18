# TODO — core/execution

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] (config-driven resident restart verb): `Manager.Restart`
      (`lifecycle/restart.go`) — drain at the job boundary under ONE host-lock
      acquisition, restore the card's CONFIGURED resident (the registry's
      identity), the named refusals `restart_resident_mismatch` /
      `restart_unit_active` / `restart_unit_failed` / `switch_not_idle` past
      the 200 s drain bound as correlated `restart.result` values. The verb is
      NOT gated by the arbiter; the arbiter is TOLD through its bounded
      restart window (arbiter D29/INV-arbiter-15). Pinned by
      `lifecycle/restart_test.go` (mutation-proven) + the plane's restart seam
      (`plane.go`'s `runtime.restart` dispatch off the receive loop).
- [x] (boundary no-park guard): a FAILED run whose failure carries the arbiter
      stop's grant identity (`runFailure.incidentID` <- `RunError.IncidentID`)
      never parks its lease at the job boundary; it releases outright
      (`endLease`). A PLAIN failed run (empty id, no armed yield) keeps the D5
      warm-park. INV-execution-20a. `stopclaim_boundary_test.go`
      (`TestAFailedRunWithTheStopIdentityDoesNotPark` +
      `TestAPlainFailedRunKeepsItsWarmPark`, mutation-proven).
- [x] (per-model readiness ceiling): `cardClient.waitReady`
      resolves the per-model ceiling (`lifecycle.Manager.ModelReadyWaitSecs` → `config.Model.ReadyWaitSecs()`,
      0 → the `backendReadyWait` fallback), anchored at the launch; the deadline arm is the typed
      `launch_budget_exceeded`. `cardclient_readinessceiling_test.go` (declared arm succeeds,
      no-declaration arm fails the fallback, real-path registry read mutation-proven). Commit the readiness-ceiling commit.

## Open
- [ ] E-boot-residency The boot-residency gate's queue read (D20) is the gateway's display read
      (`GET /v1/queue/rows`): a boot with a down gateway stays deferred until the gateway answers or the first
      job lands (fail-closed, ruling 2026-12-10 — an unprovable queue is never an empty queue and never a
      license to start). The gate is correct as designed; the residual is the degraded state itself: the card
      stays dark until the demand-start or the gateway's return.
      **Acceptance:** the live smoke's deferral-line assertion (the dead-gateway port logs the deferral and
      warms nothing) + case (d)'s down-then-up warm (the deferred re-check warms once the queue proves empty).
      **Owns:** `core/execution/plane/bootresidency.go`.
- [ ] E-drain-probe The drain's reach-gated remote abort (D21) probes the entry's `/v1/models` URL during
      the wait: a remote entry that is dark but whose generation COMPLETES on its own before the
      3-consecutive-failure threshold keeps its receipt (no abort); an entry that stays dark is aborted at
      ~3 s. The probe cadence/threshold constants are drain-local (no knob yet); the abort rides the
      cooperative seam only — never a device-side stop. Not observed beyond the 2026-12-10 11:39 incident.
      **Acceptance:** a journal line `drain_abort … reason=endpoint_unreachable` names the entry and job
      the abort dropped; no local entry is ever named.
      **Owns:** `core/execution/plane/plane.go`.
- [ ] E-peer After a restart with an ORDINARY peer still loaded, `cardClient.Loaded` reports the resident
      (`ResidentUnitActive` answers true for any active peer) and a release-side restore refuses
      `restore_floor_unproven` until the next decision for the card swaps the peer out. Same after a crash since
      2026-11-03.
      **Acceptance:** `Loaded` names the peer that is loaded; a plane test restarts over a loaded peer and the
      restore proceeds or names its real floor.
      **Owns:** `core/execution/plane/cardclient.go`, `core/execution/lifecycle/grants.go`.

## Audit 2026-12-01 — verified against the code, not fixed

Each is a traced path, not an observed incident. Fixed in the same audit: the job's backend reservation, the
once-only stop record, the stop that never takes a runtime started after it, and the dead-unit wait (PLAN
D15-D18).

- [ ] E-ack The admission of a job whose runtime must be swapped in runs the grant wait (up to 30 s) and the swap
      (`runtimeDrainBound`, 200 s) BEFORE the offer is acknowledged; control gives an offer 90 s. The harm of a
      late accept is gone since 2026-12-02: control adopts it on the entry the offer went to
      (`core/control/gateway/PLAN.md` D14). What is left is the lane: between the bound and the accept the card
      reads free, and an offer sent to it waits for an actor that is still swapping. Not seen in a day of journal
      (no `late_accept` line since 2026-12-01 00:22). The swap stays in admission: a failed start answers busy
      and returns the lease (`slot/admission_failed_start_test.go`).
      **Acceptance:** a slot test drives a 120 s swap and control never sends that entry a second offer while
      the first is being admitted.
      **Owns:** `core/control/gateway/stream_listener.go` (the offer bound), `core/execution/slot/admission.go`.
- [ ] E-turn A job of another priority than the parked lease returns that lease and acquires its own (two calls,
      `slot/admission.go`). Between them the card has no live lease: a waiting claim that asks in that moment is
      granted, even one weaker than the arriving job, and the job then waits for it. Traced, never observed.
      **Acceptance:** one arbiter call hands the warm lease to the job at the job's admitted priority (a join
      the arbiter weighs at that priority, read from the queue's row), and a contract test that lets a claim ask
      between the two present calls sees the stronger job keep the card. It amends the 2026-11-15 pin
      (`tests/contracts/execution/warmjoin_sameruntime_test.go`), so both halves land together or not at all.
      **Owns:** `core/execution/slot/admission.go`, `core/control/arbiter/renew.go`.
- [ ] E-stop `Plane.Stop` waits for its actors with no bound, and an actor inside an admission swap runs on
      `context.Background()` (`slot/admission.go`, `slot/lease.go`): a shutdown that meets a swap waits for it and
      is SIGKILLed at the unit's `TimeoutStopSec` (55 s), mid-swap.
      **Acceptance:** the swap's context ends with the actor's run context; a plane test stops during a swap and
      returns inside `ShutdownBound` with the lease released.
      **Owns:** `core/execution/slot/admission.go`, `core/execution/slot/lease.go`, `core/execution/plane/plane.go`.
- [ ] E-more A job that joins a warm (parked) lease renews it without its batch hint (`slot/lease.go` joinHeld;
      the arbiter reads the hint at the grant only): the last job of a batch joins, its `more:false` is lost and
      the earlier `more:true` arms the 540 s batch gap. Latent: no caller sends `more` yet.
      **Acceptance:** a join whose batch hint differs from the lease's ends the park and acquires; an arbiter test
      reads no batch gap after a `more:false` job.
      **Owns:** `core/execution/slot/lease.go`, `core/control/arbiter/renew.go`.
- [ ] E-grants The runtime grant table (`lifecycle/grants.go`) keeps every stop record and every expired,
      unconsumed start record for the life of the process; every `AwaitGrant` and `ensure` scans it under its
      lock. A few hundred bytes a grant, cleared by each deploy's restart.
      **Acceptance:** records past their expiry leave the table without changing the named refusals
      (`grant_expired` for a claim that names an expired record it still holds, `host_ram_busy` for none); a test
      puts 10,000 expired records and reads a table that does not grow with them.
      **Owns:** `core/execution/lifecycle/grants.go`.
- [ ] E-cool The crash cool-off of a self-died backend reads the crash time recorded before the death was detected
      (`plane/cardclient.go`), so the first detected death respawns at once instead of after the cool-off. Minor.
      **Acceptance:** a plane test kills the unit and reads no start before the cool-off has passed.
      **Owns:** `core/execution/plane/cardclient.go`.

## Waiting on a live observation
- [ ] E-R6a A `card-a-q6` job beside an excluded runtime is refused `host_lock` with the resident still loaded and no `switch_to=` on
      the card-1 while the lock is held: `managed_claim ... unit=card-a-q6 ... outcome=host_lock`. Next an excluded runtime window
      (CO-18c/d; the arbiter's A-excluded-runtime row watches the same window).
- [ ] E-R6b `yield_advised` on a slot's lease is followed by no new `"phase":"running"` on that slot until the claim
      is served or lapses (844 `yield_advised` lines since 2026-11-14, one read per case).
- [ ] E-q6 A switch between two sessions on the `card-a-q6` unit is still unrecorded: look for two sessions served in
      one Q6 window with no stall (the unit's loads are proven, 14-19 s ready).

## Deferred / open
- [?] Trace the two Device-A bugs of 2026-11-02 by reading the code, since the Device-A no longer shows them: a wake answered
      `ready` while :8081 refused, and a queued job not pinning against the idle return. Inside the lock. Owner:
      operator (names a core session). Expiry: his ruling.
