# TODO — core/cmd

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Savings review — record-only (2026-11-28, `core/cmd`; ..)

Recorded, NOT fixed (the operator's record-only mode, 2026-11-28: defer all fixes, record every finding for a
later fix plan). Every entry was verified against the code in this chunk before being recorded. The chunk's
boot/shutdown/monitor files (mg3-control `main.go`, `exec_epoch.go`, `healthz.go`, `hostram.go`, `stallwatch.go`,
`unitresidency.go`; mg3-execution `main.go`, `vram.go`, `wire-token-resolution.go`) are once-at-start or
bounded-cadence monitor code and hold no saving by spec §1 — the findings below are in the wiring's hot seams
(`wiring.go`). mg3-control's test files are excluded from savings (spec §1) but were read; `comfycards_test.go`
and `profilefeed_test.go` pin the two seams recorded here.

- [ ]  `wiring.go:202-205 (SetCoderTurnReporter's q.Get)` W4 + W7: the arbiter's same-priority grace gate
      (`managedGrace` — decision.go:679, grant.go:539, release.go:118, renew.go:163, batch_more.go:85/142,
      group.go:43) answers every coder-turn check by having the wiring's reporter do a FULL queue-row read
      (`q.Get(jobID)`, the 13-column `findByID` including the payload/error/result blobs — 2 ms while the row
      holds a megabyte payload, ~0.05 ms light by spec §5.1) even though the check needs only two light
      columns (`SessionID` and `Interactive` are both `scanColumns` members — the `findLightByID` precedent the
      store already has). The gate runs in the arbiter's decision path, which is also the
      pump's dispatch-admit path: per decision, 1 full queue-row read (with the blob's cost when a megabyte
      payload job's id is the one being weighed). Fix: expose a light lookup on the queue
      (`Queue.CoderTurnOf(jobID) bool` over `findLightByID` — or return the light row) and report it through the
      existing `SetCoderTurnReporter` seam unchanged (the seam stays `func(jobID string) bool`; only its
      production body's read class changes). **Acceptance:** a counting pin on the queue store's `fullRowReads`
      (the existing `Queue.FullRowReads()` counter): a decision weighing a job whose row holds a payload makes 0
      full-row reads in the grace path (a light read instead); the gate's answer is unchanged for a coder turn,
      an interactive job, and an unknown job (unknown still reads batch — coderturn.go's 2026-11-26 ruling
      keeps passing).
- [ ]  `wiring.go:472-510 (PublishProfileDemand's OpenLeases + ResidentBusyProof), 590-604 (leaseDemandLedger.LiveOwnerProof's DemandHolder)`
      W7: every profile-demand batch publish (queue/profiledemand.go:359, triggered after every queued-set
      mutation — the `syncDemand` defers on Admit/Complete/Fail/Dispatch/Recover) re-asks the arbiter for its
      whole state: `arb.OpenLeases()` (the arbiter's `mu` + `beginHold` + the full `statusLeaseRows` SQLite read
      of every lease row + per-row holder liveness proof, the `/api/gpu/status` projection) plus, per registered
      local card, `arb.ResidentBusyProof(card)` (one more `mu` + `beginHold` + registry read per card); and the
      waiting-demand rows each call `leaseDemandLedger.LiveOwnerProof` → `arb.DemandHolder()`, which re-runs the
      arbiter's `demandHolder` walk (per-card `holdersOnCard` SQLite reads + liveness proofs) ONCE PER ROW even
      though the live excluded holder is a single process-wide fact. Per demand publish: 1 arbiter status
      snapshot + (card count) residency probes + (waiting exclusion-class row count) full excluded-holder walks.
      Fix: cache nothing — instead have the feed ask the arbiter ONE consolidated projection per publish (e.g. an
      arbiter seam that answers the busy-proof map and the excluded holder in one locked read), and resolve the
      one `DemandHolder` per publish and stamp it into every row (a row whose holder answer differs from the
      publish's is not a regression: `demandHolder` is the process-wide live excluded owner, identical for
      every row in one publish). **Acceptance:** a counting pin on the arbiter's hold-counter seam
      (`SetHoldCounter` — the existing A7 measurement seam) plus a `statusLeaseRows`/`holdersOnCard` call counter:
      one demand publish makes 1 arbiter locked read (not 1 + cards + rows); the published rows' busy proofs and
      live-owner proofs are byte-identical (the profilefeed/residency_proof tests keep passing).
- [ ]  `queue/profiledemand.go:299-391 (syncProfileDemand), 106-141 (profileDemandCurrent), 221-247 (demandPreempts)`
      W9 + W5: a profile-demand reconciliation (on every queued-set mutation, even a stable one) re-walks the
      whole queued set from scratch: `profileDemandCurrent` runs `listQueued` (every queued row) and, for EVERY
      queued row holding a named model on a remote slot, calls `demandPreempts(j, entry, rows, now)` — which
      takes `rankMu` and walks the SAME rows slice AGAIN (an inner loop over all queued rows computing the
      batch age), so the reconciliation is O(queued²) with a lock held over the inner walk. Per queued-set
      mutation (Admit/Dispatch/Complete at the pump's cadence): (queued) × (queued) row visits holding the
      rank lock. The published-set delta logic (profiledemand.go:317-335) already keeps the standing rows' last
      facts — the O(queued²) part is the preemption sharpening, which only matters when a row's facts can
      change. Fix: compute the batch age ONCE per (entry, runtime) per pass (the inner walk's answer is
      identical for every row of the same entry's queue) and drop the `rankMu` from the per-row call (read the
      loaded-runtime fact under the lock once per entry, walk outside), or gate the sharpening re-walk on the
      store's row revision (the  shape: a stable pass reuses the last computed set). **Acceptance:** a
      counting pin on `listQueued`/`rankMu` acquisitions: one stable Dispatch (no queued-set change) does the
      preemption walk 0 times (the standing set is reused); one mutation does it (queued)×(entries) not
      (queued)²; the published rows (their `Preempt` flags) are unchanged.
