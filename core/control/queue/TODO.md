# TODO — core/control/queue

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] Idle-with-work PAUSES during a flip (2026-12-16, D52): `idlework.go`'s
      tracker accumulates nothing and raises no alarm while its entry is
      flipping (`ordering.go flipInFlight()` over its own `idleProfile`
      bookkeeping). Pinned by `idlework_test.go`
      (`TestIdleWithWorkPausesDuringAFlip`, mutation-proven).
- [x] The entry breaker dedups a common identified incident by its identity
      (2026-12-11, D53): `lastIncident` per key; a terminal whose
      `wire.Err.IncidentID` equals the key's last counted id is absorbed
      regardless of timestamps. Pinned by `entrybreaker_incident_test.go`
      (the 5-case matrix, mutation-proven).
- [x] P0 root lane queue-side law (2026-12-14, operator-named core work, D48;
      INV-queue-3 as amended): a declared priority 0 is the operator's root lane,
      admitted ONLY from a `root_lane_personas` persona (named terminal refusal
      otherwise, never a downgrade, never a persona default); `Admit` +
      `validatePreparedFacts` are the single gate owners. P0 never ages and is
      never due (`ordering.go` guards) and ranks FIRST in dispatch order. A P0
      queue-demand row publishes its priority fact as ABSENT (omitempty).
      Pinned by `tests/contracts/queue/rootlane_test.go`, `rootlane_guards_test.go`,
      `config/queueknob_rootlane_test.go` (mutation-proven).
- [x] The cross-runtime wait window (2026-12-12, operator-named core work, D46):
      the ratified rule — a cross-runtime P1 challenger takes the card only when
      the incumbent's cross-runtime grace has expired OR the challenger waited
      its band window (W(1)), whichever comes first — composed as ONE predicate
      in `crossRuntimeHeld` (`held = graceTerm && (st.live || !waited)`); the
      window RELEASES the grace term, never adds a hold. BUG 2: the fairness
      batch release no longer zeroes the grace for a fresh challenger (the
      20:31 hole). BUG 3: the `concurrent` flag is same-runtime by definition
      at both its sites (the stamp and the choices override). The D38
      supersession: a due cross-runtime job flips at W(1) over a warm, non-live
      incumbent (the 21:17 starvation fix); a live generation is never
      interrupted. The `cross_ready` trace names the held challenger's wait and
      window-release second. Pinned by `crosswindow_test.go` (INV-W1..W8,
      mutation-checked) + `batchrelease_test.go`'s end-to-end pins. Deploy gate:
      `TestGateRefusesARedQueuePackage`.
- [x] Release blocker B3 (2026-12-12, operator-ordered): `RequeueLaunch`'s turn-end bookkeeping
      is keyed on the attempt's ORIGINAL entry — the re-queue CAS clears `executed_entry`, so the
      re-read row reads empty and `recordTurnEnd` would (a) early-return `p1.end` (the attempt's
      live P1 mark on the original entry is never retired — a stale mark holds a different-runtime
      job via `crossRuntimeHeld` reading `st.live`) and (b) fall the session anchor back to
      `slotFor` (the job's first chain entry, the wrong entry). New `recordTurnEndOn(j, entry,
      now)` variant; only `RequeueLaunch`'s call changed (the five terminal writers preserve
      `executed_entry`). `launchrequeue_test.go`
      `TestARequeueRetiresTheLiveMarkOnTheOriginalEntry` (RED before, GREEN after) + place
      preserved. INV-queue-30.
- [x] (launch-timeout re-queue): `Queue.RequeueLaunch`
      (CAS running→queued on executed_entry=entry, PRESERVE queued_ts, clear started_ts/
      executed_entry, recordTurnEnd, heap.remove, noteEntryOutcomeOn(launch_budget_exceeded),
      notifyWakes) + `LaunchRetryLimit()` + the entry breaker counts launch_budget_exceeded
      (INV-queue-25). `launchrequeue_test.go` (re-queue not terminal + place; bounded-retry
      demotes; mid-run death terminal no re-queue; three mutations RED). INV-queue-30.
- [x] Per-conversation continuation claims + ONE capacity decision (2026-12-13,
      D47, — the 04:40 incident): the `contClaim`
      machine (create at the turn-end funnel, bind at Admit, consume at the
      authoritative accept, release at the terminal/cancel/reroute sites or the
      lazy expiry sweep), `hasSlot` as the ONE capacity decision on both gates
      (the busy clause + free branch of `entryHasRoom`, both branches of
      `capacityRoom`), claim facts on CapacityHeld refusals, restart
      reconciliation (`ReconcileClaims`), the `MG3_P1_TURNS`-gated knob
      (`Options.P1Claims`, zero value = old behavior). Pinned by
      `xslot_grace_test.go` (23 tests; the knob-off sub-test is the mutation
      proof). INV-queue-15 amendment; docs/design/GRACE.md §3.2 row;
      docs/design/P1_TURN_MODEL.md §5; docs/contracts/queue.md. The gateway half (the
      serialized per-entry transition + the reconcile gate) landed in
      `core/control/gateway/xslot_transition_test.go` (D3/D5) and
      `docs/contracts/execution.md`.

## Open
- [x] Measured-context budget gate — SHADOW shipped (`budget_shadow.go`,
      `MG3_BUDGET_SHADOW=1`, commit `8c4df25d`, flag `07305cee`, deployed
      2026-12-09 03:14) and GO-LIVE implemented (D39, `MG3_BUDGET_MEASURED=1`:
      `budgetRoom` charges the measured context as the admission authority,
      ceiling fallback when unmeasured, growth guard unchanged). The shadow's
      observation record proved correct (575+ disagreements across 7 personas,
      zero unknowns); operator "lets implement it" 2026-12-09. Pinned by
      `budget_shadow_test.go`. Rollback: unset the flag.
- [~] Hot-runtime slot spillover: a pending higher-priority job that needs a
      DIFFERENT model (a runtime swap) must not hold the hot runtime's free
      slots. Operator ruling 2026-12-06 (two parts, one rule): with a hot Model-Q4
      entry holding free engine slots — a P1 coder active (one slot), or two
      256K coders at 256K context — a P2 phantom/external job that wants a
      different model waits for its swap, and P3-P5 jobs that FIT the loaded
      Model-Q4 spill into the free slot and run instead of queueing behind P2.
      The coder is never blocked; when the P1 coder clears, yield to P2. Same
      rule for the P2-different-card-on-the-card-1 case. Belongs with the 512K
      coder-only ceiling work (an internal design note
      addendum; card-1 Model-Q4 routing row) — design with
      the operator before implementing. Acceptance: queue test — hot entry,
      P1 occupant, P2 different-model pending, P3 fitting queued: the P3 runs
      while P2 waits; nothing holds the free slot. SLICE SHIPPED 2026-12-06
      (PLAN D28): the SAME-MODEL half — a same-model joiner with a
      free slot + budget room is no longer held by the residency / sole-P1 gate
      when a P1 is present (the 63fd8cc7 2h starvation; operator ruling: bypass
      only for same model with a P1 present). SECOND HALF SHIPPED 2026-12-07
      (core/execution PLAN D19): the MIXED-BAND JOIN GATE — the
      actor's `ev.priority != st.leasePriority` refusal no longer holds a
      weaker band under a P1 anchor in a free same-model slot (the 294×
      `ack=busy` that followed the residency fix; operator ruling: "C can
      bypass B as long as A prio1 same model", "not just for coder, also
      chat"). The remaining slice is the different-model (runtime-swap) case
      above.
- [~] KV-grace addendum (offline slice, operator ruling 2026-12-05 recorded in
): per-session grace. The orderer stored one canary
      conversation + timestamp per entry, so two conversations' grace shared one
      anchor set. Make the grace state per-conversation (only a conversation's own
      accept/turn-end advances its window); controlled-clock acceptance: alternate A
      and B through short gaps and a tool return, B never refreshes A's deadline,
      expiry alone triggers zero parks. Live card-1 KV measurement stays open
      (separately authorized operator window).
- [~] D38 live verify — DEPLOYED 2026-12-09 20:19 (the scoped deploy, installer
      D15: `mg3-control` -> 1b07c1c only; `mg3-execution` kept its live bytes and
      actors through it). Left: the operator's 512K/model-q test — a different-model
      P1 waiter that reaches its W(1) window while the other side still has P1
      active holds `cross_ready` (the journal line now reads `reason=cross_ready`
      with a growing `queue_wait` instead of the flip's `reason=due`), flips only
      after the entry goes quiet past the reload cost, and `switches_1h` over the
      test window drops against the 14/hr of 2026-12-09 18:40-19:10.
- [ ] Verify the FLUX.3 / Krea 2 card-2 handoff live after the fix lands. Compare
      the order of ready same-band photos, lease reuse, and finish-to-next-progress
      timing against the [render handoff rules](PLAN.md#render-model-handoff).
- [ ] D23 (leftover): the default freeze path ran live on 2026-12-01 (`mgctl deploy` of `c81241ce`, 23:18-23:28): nine queued rows (P3, P4, P5) read `maintenance_hold` for the ten minutes the deploy waited on a running P5 job, the planes restarted at the boundary, `boot_recovery rederived=0 lost_result=0`, the freeze was cleared and the rows dispatched. No band-1 row was queued in that window and no deployment was refused. Left: see a queued P1 row wait through a freeze and resume, and see a refused deployment (its deadline) leave dispatch available.
- [ ] Compare the three-P1 baseline and opt-in turn policy on a named live
      window. Record per-session waits, tool-gap arrivals, KV prefill cost and
      switch durations before tuning the grace. Evidence format and rollback:
      [queue plan](PLAN.md#measured-p1-handoffs-on-local-cards).
- [ ] Q-cooldown A job in its refusal cooldown leaves the line and weaker work takes the card it waits for.
      2026-11-11 04:37:36 a band-2 `excluded-runtime-persona-m` job's offer was refused at the lease acquire and one second later
      a band-3 job took the freed card-2; the an excluded runtime job ran at 04:56:39. The entry hold (`entryhold.go`) covers
      refusals that name a cause; the per-job cooldown (INV-queue-8) still removes the job from the walk.
      **Acceptance:** a queue test: a stronger job in cooldown on an entry keeps it against a weaker job.
      **Owns:** `core/control/queue/backoff.go`, `core/control/queue/dispatch.go`.

- [ ] QA-3 Two plausible findings of the audit, unproven: a released prepared row keeps `queued_ts` = its mint
      time (`prepared.go` `ReleasePrepared`), so its prepared time counts toward its band window; and
      `demandPreempts` (`profiledemand.go`) counts loaded-runtime work whose chain does not contain the entry
      and applies none of the A.2-9 exclusions. Measure how long prepared rows live (the store's
      `updated_at - queued_ts` of released rows) and whether any persona binding matches a remote profile
      without that entry in its chain, then fix or close each.
## Waiting on a live observation
- [ ] live acceptance comes with Packet D (the External session registers its jobs): a
      registered render-model job runs on the card-2 while the card-1 is busy and it fits; two render-model jobs in a row keep one lease
      (no LLM reload between them, one `render_handover … outcome=parked` line); the wall header shows
      `EXTERNAL · model-render` and its it/s; a killed render backend turns its job `render_stalled` within 180 s and the card
      serves the next job. Until then `POST /v1/render/jobs` has no caller (external's executor block is in config).
      Owner: the core session with the External session.
- [ ] live: after the deploy `curl -s 127.0.0.1:9090/v1/queue/metrics` answers every
      entry and five bands; the wall's QUEUE title reads `RELOADS 1H n`; `mg3-sentinel health` lists `queue_idle`
      with `error: ""`; the first midnight writes one `queue_daily` line. A week of `switch_secs` and band waits
      is the evidence R7 asks for before any cost-aware exemption is proposed. Owner: the core session.
- [ ] R15a Weaker work with no session waits for his coder: `dispatch_hold ... residency_deferred=true` (or
      `canary_deferred=true`) on the weaker rows while a P1 coder session is live on the card-1, and no weaker job
      started inside five minutes of his last turn. Expected at his next coder run with background work queued
      (P1 is the operator's, so a session cannot test it).
- [ ] D47 live proof (2026-12-13, the 04:40 incident's fix): confirm a real P1 coder continuation alongside a
      External peer in the live journal after the authorized deployment — the continuation's claim reserves its
      generation slot through the tool-gap grace (a third peer is held `capacity_held` with `claims=N` while the
      claim stands), the serialized per-entry transition keeps the slot from a foreign job across the terminal,
      and the restart/reconnect reconcile gate recreates the claim with the recorded deadline. The packets ship
      the code + offline proofs (P1+P2+P4); the live verification is a separate authorized window (no deploy from
      the coder session). Owner: the operator's authorized window.

## Deferred / open
- [ ]  `core/control/queue/estimator.go:303-330,376-384` W3: the gateway builds a FRESH `Estimator` per request (`core/control/gateway/receipts.go:331`, `lease.go:133`), and each instance's memos (rank, rows, card telemetry, starts, durations) are empty until its first read — so every request re-runs `sortedAged` (the dispatch-order rank: 177 µs and 20 allocs on a 100-queued queue, its O(n²) chain fan-out already memoized by ) plus `listAllCached`, and a held estimator re-reads them again when the clock second moves (`memoKey`'s `sec` field — aging moves the rank, so the second invalidation is intentional; measured 2026-11-25: without the per-view pin a busy queue reset the memos between rows and re-read the rank/telemetry/arbiter facts per (job, entry), ~50 min of lock starvation). Fix: one shared, revision-gated estimator (the store's `rowsRev`/`telemRev`, not the clock second — the aging band is recomputed from `now` at rank time, so the rank memo can key on the revision alone and the second-granular invalidation is the only thing the `sec` field buys) held by the gateway for the queue's life; a request reads the shared view. **Acceptance:** a counting pin (the estimator's `storeReads`/`rankCalls` counters already exist): two back-to-back gateway requests on a stable store make one `sortedAged` + one `listAllCached`; the A2 overview pin (one rank per request) keeps passing on the shared instance.
- [ ]  `core/control/queue/demand.go:157-163,228-256` W10: `syncDemand` (deferred on all 13 mutating Queue calls: 8 in `queue.go`, 4 in `prepared.go`, 1 in `render.go`) re-scans the queued set on EVERY call, even a stable pass: `syncProfileDemand` and `syncWaitClaims` each run a full `listQueued`, and `syncWaitClaims` walks every queued job × chain entry × `demandUnit` registry lookup to rebuild the desired-set — measured 17–21 allocs per stable 40-queued-job Dispatch pass (the pass's demand-seam share; the ledger's `SignalWait` traffic is 0 steady-state, the scan is the cost). The scan is bounded (queue depth ~100-160) and the refresh cadence (`waitSignalRefresh`, 60 s) already skips the re-signal, so it is a record, not a fix; the queued set is the same function of the store revision the / memos now key on. Fix: gate the desired-set rebuild on the store's `rowsRev` (rebuild only when a job-row write moved it; steady passes read the last computed set), keeping the `waitSignalRefresh` cadence as the only other re-signal trigger. **Acceptance:** a counting pin of `syncWaitClaims`' `listQueued` reads: a stable Dispatch (no store write) makes 0, a pass after an admit makes 1; the `profiledemand_evidence` pins (publish/withdraw the same rows) keep passing.
- [ ]  `core/control/queue/store.go:912-915 (scanLight), 655 (scan)` W3+W10: every scan row rebuilds its own `dest []any` (the scan's shared fact-mapping destinations — ~18 pointer entries + a `renderScan.dest()` slice) and the scan's `out` slice grows row by row, so a fresh 60-row queued scan is ~2054 allocs (~34/row, measured 2026-11-26; ~7000 allocs at the live 110-160-row depth). A steady pass pays nothing (the / generation caches hold), so the cost lands once per store write per lane, amortized over the passes between writes — a bounded, low-frequency cost, which is why it is a record and not a fix in this chunk. Fix: pool one `dest` (and pre-size `out` to the row count) per scan call — the `dest` entries are the scan's own named locals, stable across rows; a per-store or per-call pool would make a full 110-160-row scan a single `dest` build + one `out` allocation. **Acceptance:** an allocation pin on a fresh `listLight` scan (the store's scan path): 110-queued rows allocate ~2-3 (the scan's `out` slice + the pooled `dest`) instead of ~3700; the existing pins (`TestQueuedCacheServesItsBackingArray`, `TestTerminalRetentionEvictsPayloads`) keep passing.
- [?] The starved-job rule: a weaker job no longer breaks a live stronger session's hold (R6, `8895009`). Does he
      want the 30-minute turn back? Meanwhile the new rule stands (D8). Owner: operator. Expiry: his ruling.
- [?] Reservation vs residency: mg3 splits RESERVATION (actor-owned lease) from RESIDENCY (warm/KV state that
      survives lease end; `the pre-rewrite source`), mg3's standing lease conflates them. Any
      KV-size-aware residency work must decide the split. Owner: operator's core session. Expiry: the next
      residency redesign.
