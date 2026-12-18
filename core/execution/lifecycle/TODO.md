# TODO — core/execution/lifecycle

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] (unit-stop coalescing): the unit-stop path actuates ONE
      `unitControl.Stop` per unit per stop-completion. A per-unit gate (`unitStopGate`/`unitStopFinished`/
      `unitStopReset` over the `unitStops` map, INV-execution-24) lets the first record for a unit own the
      `appctl stop`; later records for the same unit observe the in-flight/confirmed stop and skip the redundant
      round-trip but still emit their own `phase=stopped` line (the arbiter/demand ledger read is unchanged). A
      failed stop does not confirm; the confirmed state resets on start. `unitstop_coalesce_test.go` (N records
      → one stop; already-stopped issues no stop but emits; failed stop does not confirm; confirmed resets on
      start; three mutations proven RED). Commit the stop-coalescing commit.
- [x] Release blocker B1 (2026-12-12, operator-ordered): the release-side restore's start
      (`RestoreUnitResident`) now resets the unit-stop coalescing state — the confirmed-stopped state must not
      outlive ANY start that brings the unit back (INV-execution-24); the restore was the third start path and
      the only one without the reset, so a stop → restore-start → next stop skipped the actuator and reported
      `drain_proven=true` on a LIVE resident (one stop call across two grants, the operator's repro).
      `TestARestoreStartResetsTheConfirmedStopState` (RED before the one-line fix, GREEN after). Folded in:
      the `countingUnitControl` test double gained the mutex its sibling `fakeUnitControl` has — the
      operator's "one lifecycle test failed in the candidate suite and passed in isolation" was a DATA RACE on
      the unlocked double (`go test -race` reproduced 5/5), not a production defect.
- [x] The confirmed stop is re-proved before it may skip (2026-12-15, D24):
      `unitStopGate` reads the unit's own is-active answer when a confirmation
      would skip a stop record — an ACTIVE unit invalidates the confirmation
      (`unit_stop_confirm_invalidated`) and the record actuates; an unreadable
      answer stands (fail closed). A start outside the manager (a raw
      `appctl restart`, a `Restart=always` resurrection) reaches no
      `unitStopReset`, and the re-proof covers every such path. Pinned by
      `unitstop_coalesce_test.go`
      `TestAnExternallyRestartedUnitInvalidatesTheConfirmedStop` (RED under the
      old confirmed-skip behavior, mutation-proven).
- [x] The arbiter stop-grant's ID is the interruption identity (2026-12-11,
      D25): `actuateStop` records the grant's `GrantID` (`Backend.stopGrantID`);
      `beginCompletionID` reports it ONLY while a stop is in flight; it rides
      `slot.RunError.IncidentID` and `wire.Err.IncidentID`. Pinned by
      `incidentidentity_test.go` (racing-completion carries the grant id;
      no-stop completion carries none; stopped-backend reads empty).
- [x] The config-driven resident restart verb (2026-12-17, execution PLAN
      D27): `Manager.Restart`/`restartLocked` (`restart.go`) — drain at the job
      boundary under ONE host-lock acquisition, restore the card's CONFIGURED
      resident; the named refusals `restart_resident_mismatch` /
      `restart_unit_active` / `restart_unit_failed` / `switch_not_idle` past
      the 200 s drain bound (`restartDrainBound`; `restartBound` the test seam)
      ride as correlated `restart.result` values. The verb is NOT gated by the
      arbiter; the arbiter is TOLD through its bounded restart window
      (arbiter D29/INV-arbiter-15). Pinned by `restart_test.go` (the drain-then-
      restore pin + the past-the-bound refusal, mutation-proven).

## Savings review — record-only (2026-11-28, `core/execution/lifecycle`; ..)

Recorded, NOT fixed (the operator's record-only mode, 2026-11-28: defer all fixes, record every finding for a
later fix plan). Every entry was verified against the code in this chunk before being recorded. All 23 production
files were read (manager, switchtransaction, complete, switchwire, grants, recovery, leaseclient, unitmanaged,
probe, timings, idleruntime, consumerwait, remote, wakerecover, refusalclass, selector, hostram, heldcards, auth,
state, profile, unitcontrol, doc). The event-bounded start/stop/swap/restore machinery (the manager's host-lock
transactions, unitcontrol's bounded appctl polls, unitmanaged's tickets and peer drains, heldcards' floors,
grants' grant-table consumption) and the G4-paced switch-refusal storm (switchwire's precondition backoff — the
measured 3,740 + 3,296 refusals are already paced to the 5 s cap — and recovery's 60 s latch) hold no standing
loop by spec §1. The findings below are the per-lease-verb client construction (the heartbeat cadence) and the
per-generation payload handling on the serial actor's admission/completion path.

- [ ]  `leaseclient.go:293-295 (call's `&http.Client{Timeout: leaseHTTPTimeout}` when `Client` is nil; the production wiring core/cmd/mg3-execution/main.go:192-206 leaves `Client` unset)`
      W3: every lease HTTP call (acquire, renew, release — `LeaseClient.call` is the one door of all three
      verbs) constructs a fresh `http.Client` when the caller passed none, and production passes none: the
      per-call client is the W3 "set up again" shape. The cost is modest and honest — a nil-`Transport` client
      still shares `http.DefaultTransport` (no new connection pool), so it is one client allocation plus the
      per-request `Client.Timeout` timer machinery per call, not a fresh transport. Per lease round trip: 1
      client construction; renewals run on the actor's heartbeat tick (plane.go:31 `DefaultHeartbeat` 5 s,
      slot/lease.go:120) for as long as each entry holds a lease — 12 renewals per entry per minute of
      lease-hold — plus one acquire and one release per job. Fix: construct the bounded client ONCE for the
      lease client's life (a lazily-filled field, or the wiring's `LeaseFor` factory builds it at entry
      construction) and reuse it for every verb. **Acceptance:** a counting pin on client constructions at the
      lease seam (a lazy-fill counter on the client; the seam's verbs keep their answers): N sequential renewals
      on one `LeaseClient` construct 1 client (old: N); the verbs' answers are byte-identical (the lease client's
      acquire/renew/release tests keep passing).
- [ ]  `complete.go:62 (estimatePayloadTokens' full payload decode), 76-79 (withServedModel → withManagedSession → withStreaming, each a full `json.Unmarshal` + re-marshal of the payload), 489-530 (the estimate's tree walk)`
      W1 + W10: a swappable-peer generation's request body is fully decoded and re-encoded several times on the
      serial actor's goroutine before the call goes out: `estimatePayloadTokens` decodes the whole payload and
      walks the message tree (the chars/4 admission heuristic, gated on the model's configured context), and for
      a managed backend the stamping chain `withServedModel` → `withManagedSession` (unitmanaged.go:213-241) →
      `withStreaming` (complete.go:205-217) each does a full `json.Unmarshal` into `map[string]json.RawMessage`
      and a full re-marshal of the body (a W10 encode-then-decode between functions of one process), so a body
      that is kilobytes for text and up to 2.4 MB for a live image job (spec §5.1) is decoded up to 3 times and
      re-encoded up to 3 times to stamp 2–3 keys (`model`, the session cache key, `stream`/`stream_options`).
      Per swappable-peer generation: up to 3 full body decodes + 3 full body encodes (a resident/adopted backend,
      `managed == nil`, pays only the estimate's decode; the remote-slot path does none of this — the body passes
      through verbatim, remote.go:161). Fix: decode the payload ONCE (one map read shared by the estimate walk
      and the key stamps — stamp `model`/session key/`stream_options` into the one decoded object and marshal it
      once). **Acceptance:** a counting pin on full payload encode/decode rounds in the admission path (a test
      seam that counts unmarshal/marshal calls over the request body): a streaming managed generation makes
      1 decode + 1 encode (old: 3 + 3); the outgoing request bytes are unchanged (the stamped keys are
      identical — the completion tests that assert the wire body keep passing).
- [ ]  `complete.go:157-158 (ParseCompletion's full body decode) + 196-197 (ExtractTimings' second full decode of the same body), 42/197 (the streaming variant's two decodes of the synthesized body); remote.go:183-193 (the remote slot's same double decode); slot/execution.go:276-283 (ParseCompletion's json.Unmarshal); timings.go:109-120 (ExtractTimings' own json.Unmarshal)`
      W1: a generation's completion body is fully decoded TWICE on the actor's goroutine: `slot.ParseCompletion`
      unmarshals the body for the finish-reason/output check, then `ExtractTimings` unmarshals the SAME body
      again for `timings`/`usage` — the same body (a completion can be megabyte-scale, like the request) twice
      per generation; the streaming variant repeats the pair on the synthesized body (complete.go:195-197) and
      the remote-slot path does the identical pair (remote.go:183-199). Per generation: 2 full body decodes.
      Fix: decode ONCE — `ParseCompletion` already decodes the body; hand the decoded object (or one shared
      struct carrying both the completion fields and the raw `timings`/`usage` members) to `ExtractTimings` so
      the body is parsed a single time. **Acceptance:** a counting pin on completion-body decodes (a test seam
      that counts unmarshals over the result body): 1 per generation (old: 2); the retained payload, finish
      reason, tool calls and the extracted `Timings` record are all unchanged (the ParseCompletion and
      ExtractTimings tests keep passing).
- [ ]  `manager.go:215 (Start's `m.reconcileUnitResident()` → unitmanaged.go:195-205's `b.Alive()` → the appctl `is-active` process spawn), the same shape at heldcards.go:73 (restoreHeld's `reconcileUnitResident`) and grants.go:207-212 (RecordGrant's stop-scan `cand.Alive()` per candidate)`
      W11 + W5: while a host-RAM-excluded runtime is resident (the an excluded runtime class), every Start transaction spawns
      an appctl `is-active` process (5–8 ms each, spec §5.1; bound `unitAliveProbe` 5 s, manager.go:503) under
      the host lock (`hostMu` — Start holds it for the whole transaction, manager.go:200), because
      `reconcileUnitResident` re-reads from the OS the liveness of the excluded unit — a fact that only moves
      when the unit dies (units outlive the plane and have no reaper, unitmanaged.go's `OutlivesPlane` rule) —
      and the restore path (`restoreHeld`) and a stop-decision grant with no live backend record pay the same
      per-candidate spawn (`RecordGrant`'s scan calls `cand.Alive()` on the entry's candidates, grants.go:208).
      The spawn runs under the host lock, so it blocks every other backend start/stop/swap on the manager for
      its duration (up to the 5 s bound). Per start transaction while an excluded resident is live: 1 appctl
      process under the host lock; per release-side restore: 1; per stop-decision grant with no live record:
      (candidate count) spawns. Fix: latch the excluded unit's liveness on its own state changes (the
      `emit`/`emitUnitState` transitions already fire on start/stop/restore — the residency fact could be
      latched there, the  shape) and let `reconcileUnitResident` read the latch; spawn only when the latch
      is stale. **Acceptance:** a counting pin on the `UnitControl.IsActive` seam (the tests' fake counts — the
      / precedent): a start transaction with the excluded unit's state unchanged since the last
      observation makes 0 `IsActive` calls (the latch answers); a unit that dies between observations is still
      reclaimed (the `reconcileUnitResident` regression — a dead unit's host-RAM claim is cleared on the next
      start — keeps passing).
