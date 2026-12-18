# TODO — core/control/arbiter

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] The operator card lock (2026-12-13, D25/I9): `cardlock.go`
      `SetCardLock`/`ClearCardLock`/`CardLockView`/`AllCardLocks`/`CardLockSummary` +
      the grant gate, the `flipWarrants` belt and the restore suppression; the
      gateway `/v1/card/lock` route + the queue overview's `queue_lock` field.
      Pinned by `cardlock_test.go` (arbiter) + `cardlock_test.go` (gateway).
- [x] The rank gate on the acquire/flip path (2026-12-16, D27):
      `externalFlipBlockedByStrongerClaim` + `grant.go`'s resident-flip gate
      (`release=rank_gate`). Pinned by `rank_gate_test.go`.
- [x] The arbiter's own stop ends its claim at the stop (2026-12-16, D28):
      `stoprecord.go` + the stop-aware `ReleaseJob` rule + the mint sites.
      Pinned by `stopclaim_test.go`.
- [x] The config-driven resident restart is TOLD, never gated (2026-12-17,
      D29/INV-arbiter-15): `restart.go`'s bounded restartWindow record —
      minted at the demand arrival (the route's one call), the ONE
      `restart_pending` grant gate (a model-changing demand stands with its
      durable claim; the hold stands across the restart), cleared at the
      correlated result / the 10-min TTL / a positive peer-model report,
      never at "unit inactive". Pinned by `restart_test.go` (5 tests,
      mutation-proven; the plain-stop release negative is the critical pin).

## Open
- [ ] P0-ROOT-RELEASE The P0 root lane's explicit early-release verb (operator 2026-12-14: "nobody
      else takes it unless he releases it early"): the arbiter seam `ReleaseRootLaneHold(card)`
      (release.go) is LIVE; the gateway verb wiring (the operator route that calls it) is the
      follow-up. Until then the hold ends early when the operator's next P0 grant clears it
      (grant.go) or the 180 s window lapses (release.go arms it; decision.go holds everyone but
      rank 0 inside it).
      **Acceptance:** an operator verb reaches `ReleaseRootLaneHold` through the sanctioned
      gateway surface; a test asserts the hold is cleared and reported.
- [ ] A-anonbatch The host-RAM ledger forks `systemctl show` once per loaded runtime (the cmd `unitAnon`, hostram.go): with two loaded runtimes the ledger's anon reads are 2 forks + the external slice's. A6's per-hold memo already dedupes same-unit re-asks, so this is one fork PER UNIT, bounded by the runtime count. Batch it with an optional `AnonBatch func(units []string) (map[string]int64, error)` seam on `HostRAMProbe` (nil = fall back to per-unit `Anon`), the cmd impl filling it from one `showUnits` call; buildLedger collects the unit names and asks once. Part B finding 2 (2026-11-25, §9 01:58 line), left cross-package (arbiter interface + cmd impl), owner's call.
- [ ] A-vramchurn The queue's refusal cool-down (INV-queue-8) does not see an `insufficient_vram` ack.
      Observed 2026-11-18 09:42: eight managed asks in 3 s (`offer_nacked … cause=` with no entry hold) while the
      card emptied. Small churn, not a wrong grant (the claim now stands, D7).
      **Acceptance:** an `insufficient_vram` answer paces the refused job like any other named refusal; a queue test.
      **Owns:** `core/control/queue/backoff.go`, `core/control/queue/dispatch.go`.
- [?] AA-1 The card-2's `managed_idle_flip_secs` and `restore_grace_secs` are 3600 since `a prior kernel revision` (2026-11-28;
      `config/cards.json`), with no record of why: his 2026-11-02 ruling is a 30 s idle flip, the card-1 keeps 30/60,
      and `docs/contracts/arbiter.md` described 30. An idle managed model on the card-2 keeps the card an hour
      against a render claim, and the resident returns an hour after a render batch leaves. Intended for render
      runs on the card-2, or a leftover of the winter FLUX run? Meanwhile the values stand and the retry hint is
      bounded by the claim's life (D19). Owner: operator. Expiry: his ruling.
- [ ] AA-2 The more-gap cannot keep an excluded runtime loaded (2026-12-01 audit, test in the audit's notes):
      a `more: true` release of a an excluded runtime profile still ships an actuated stop (`release.go`, and `slot/lease.go`
      `endLease` drains a RuntimeLease runtime before it releases), so the case
      (mv_script on an excluded runtime, 2.5-minute starts) is unserved. The design question: for an excluded runtime
      `more: true` has to keep the lease parked, since its host lock ends with the lease.
      **Acceptance:** an arbiter test: a `more: true` release of an excluded peer keeps it loaded for the gap
      against a weaker waiter and stops it at once for a stronger one.
- [ ] AA-3 An acquire for another job under the owner's own live lease runs the flip and can stop the runtime
      the lease's current job runs on (`decision.go`: the idempotent re-acquire reads the own row as no winner;
      2026-12-01 audit). Not changed: the re-acquire exists so a missed release never exiles an actor from its
      card (the 2026-10-31 ghost row), the slot actor is serial, and no caller was found that sends it with a job
      still running. **Acceptance, if a caller turns up:** an acquire that names another job while the row's job
      still heartbeats is refused by name.
      Two things the audit listed beside it are not defects (checked 2026-12-02). A lease's priority is fixed at
      its grant, and that is right: the slot never lets a job of another priority ride a held lease (it returns
      the lease and acquires at the job's own priority, `core/execution/slot/admission.go`, pinned by
      `tests/contracts/execution/warmjoin_sameruntime_test.go` since 2026-11-15), so a joined job always has the
      lease's priority. A change made here on 2026-12-02 to move the priority at a join (`4f3859ce`) could never
      run and was reverted (`434511a0`). And the flip's pre-clear needs no engine-activity check of its own:
      execution defers every instructed stop of a backend that serves or is reserved by a job
      (`core/execution/PLAN.md` D15-D17).
- [ ] AA-4 The rule vocabulary mislabels two cases: `holderHandoffRule`
      (`batch_more.go`) calls a `more: true` holder whose model still has queued work `interactive_hold` though
      its release will be `batch_gap`; `applyGrant` (`grant.go`) labels every grant `interactive_hold` while the
      flip tracker's hold is open, and `noteRestore` re-arms that hold at every restore.
## Waiting on a live observation
- [ ] R18 Observe expiry of the released-lease External grace on the card-2 with
      no coder claim standing. Build `874b94f` blocked P1 External after Model-S
      released at 16:25 CET without a stop. Offline coverage verifies that
      the selected render can stop the resident at the original deadline.
- [ ] R17 The cross-runtime handoff grace (D22, `crossRuntimeGrace`, commit `ef451a45`) has fired ZERO live
      refusals since its binary went live 2026-12-09 04:48, across ~6.5 h of targeted probing (2026-12-09
      11:04–11:38). It is unit-proven (5 pinning tests in `crossruntime_grace_test.go`, mutation-proven) and
      confirmed present in the live `bin/mg3-control` (`strings … cross_runtime_grace` = 1). Live-trigger
      findings (2026-12-09): (1) the only real cross-runtime flip since deploy (10:52, a card-2 model-s→model-1
      swap, `switch_ms=62371`) produced no `cross_runtime_grace` line and no fresh `managed_claim` — its
      acquire reused the standing model-s-lane owner lease (park-join / idempotent re-acquire), and the last
      model-s interactive release before it (10:47:02) was ~325 s earlier, past the 120 s window, so the grace
      correctly returned zero and the flip shipped. (2) Synthetic equal-band probes against a FRESH anchor
      (a real interactive model-s turn, "ready", released 11:17:50) never reached the flip-path grace: the
      card-2's model-s lane holds/ re-acquires a lease within milliseconds, so the no-live-holder window is a
      millisecond race a poll-then-act probe cannot win cleanly — every probe hit `priority_low` /
      `yielded` / `higher_priority_waiter` against a live holder, or caught the no-holder gap only to find
      the anchor lapsed (flip correctly shipped). **Open question for the next live cross-runtime flip:**
      does the dominant real flip shape (lease reuse / park-join, the 10:52 shape) reach the arbiter's
      flip-path gate, or does the slot's park-join (`core/execution/slot/admission.go` admitOffer) bypass
      the arbiter acquire entirely? If the latter, the grace — correct at the flip gate — does not cover the
      operator's actual incident shape and needs a second seat (queue `crossModelP1Grace` is ranking-only,
      15 s). **Acceptance:** one `managed_claim … why="cross-runtime grace…" rule=release=cross_runtime_grace`
      in `journalctl -u mg3-control`, OR a traced confirmation that the lease-reuse flip shape reaches
      `grant()`'s resident-flip path. Until then the grace stands unit-proven, live-untriggered.
- [ ] R16 A claim told `insufficient_vram` keeps the card: the next `external_claim … outcome=insufficient_vram` is
      followed by that requester's grant, with `managed_claim … outcome=higher_priority_waiter` for weaker work in
      between (about three times a day, External's handoff between two renders).
- [ ] R15b A stronger job with no session hands the card to External: `external_claim … outcome=granted` at that job's
      boundary, no `why="flip cool-off…"`, and `managed_claim … outcome=higher_priority_waiter` for the weaker work
      behind it. Next P1 Persona-m read while External has work.
- [ ] R3 A parent with a background subagent on his own sessions: no flip-flopping between parent and child; inside a
      family only a conversation in a tool loop waits (queue D7/D9). His next such session.
- [ ] R6 The core fixes, each on its next occurrence: a starved job releasing a hold only at the holder's band; a
      refused claim naming its reason (`external_claim … outcome=` with a `why`); a Comfy stopped on that grant's cards
      alone (`comfy_shutdown_for_profile_s units=<one service>` at a an excluded runtime start with Comfy warm on both cards); a
      `card-a-q6` job beside an excluded runtime refused `host_lock` with no `switch_to=`; `yield_advised` followed by no new
      `"phase":"running"` on that slot while an `external_claim … priority=1` requester waits (and no
      `arbiter_stop grant=<slot lease>` for a job that never started); a cancelled queued job leaving no claim (after
      `job_cancel status_before=queued`, no `managed_claim` for that job).
- [ ] A-excluded-runtime The next an excluded runtime window: one `arbiter_stop` per an excluded runtime start, none with `grant=<the card-2 slot's own
      lease>`, no `card-b-q4` restart while a `excluded-runtime-*` job waits, no `run_failed` right after a an excluded runtime job enters
      `running`; `host_lock_spared` lines for spared work. The measured set is recorded in one place
      (`runtime exclusion/TODO.md`).
- [ ] A-persona-m Persona-m's next review while External renders starts inside the starvation bound: read the
      `yield_advised … reason=host_ram_priority demand_unit=<excluded-runtime>` and `managed_claim` lines (the lines seen so far
      name another an excluded runtime job, not her review).
- [ ] A-beside A declared External render beside a live an excluded runtime lease, and an excluded runtime admitted beside a declared render
      (External sends `host_ram_bytes`; INV-arbiter-13): not yet seen. Look for `external_claim … outcome=granted`
      with the ledger's `credited=` fit line while a an excluded runtime lease lives.

## Deferred / open
- [?] Admit managed loads and swaps beside a live excluded lease by fit instead of the blanket rule (INV-arbiter-12),
      now that the ledger weighs declared work. Meanwhile the blanket rule refuses them. Owner: operator.
      Expiry: his ruling.
      PARTIAL (2026-12-05, operator ruling "model-1 does not require RAM afaik"): the zero-RAM managed spare
      landed — a managed unit declaring `host_ram_bytes: 0` runs beside a live exclusion on a card the exclusion
      neither serves nor holds (`zeroRAMSpares`, hostlock.go; INV-arbiter-12/13 amended; card-b-model-1 declared 0).
      A NON-ZERO declaration still keeps the blanket rule; the general "by fit" ruling above remains open.
- [?] A host CPU/RAM lease for RAM-light CPU work on x3 (operator 2026-11-14 in the Persona-m session: "anything that
      needs CPU and not much RAM can run during non external/excluded-runtime windows ... a second queue in mg3 for RAM"). Not
      built; core is locked. Proposed spec: request `{client, threads, mem_max_mb, ttl_secs <= 1800 renewable, band
      4/5}`; granted only while no host-RAM exclusion holder (an excluded runtime class) is active, starting or queued, no Comfy
      lease is active or queued, and MemAvailable >= the cap plus an excluded runtime's 34 GiB start floor; the work runs in a scope
      mg3 creates (MemoryMax = cap, MemorySwapMax = 0, nice 19, low CPU/IO weight, pinned CPUs, pool about 16 threads
      and 8 GB); revoked before any exclusion or Comfy grant and on memory pressure (SIGTERM, scope stopped with
      SIGKILL 10 s later, the excluded grant waits at most 15 s); clients renew every 60 s and lose nothing on
      SIGKILL. Options: lift the lock for it, or leave Persona-m's self-guard (reads `GET /api/gpu/status` and
      MemAvailable, works only with no an excluded runtime or Comfy lease and MemAvailable >= its cap + 34 GiB). Owner: operator.
      Expiry: his ruling.
- [?] Whether a running band-5 job should be cut and re-queued when something stronger waits (his rule 1 says no:
      a running job is never cut). Meanwhile no cut. Owner: operator. Expiry: his ruling.
- [?] `ram_reserve_bytes` (3 GiB in `config/cards.json`, cut from 4.25 GiB for the eval window) is subtracted from a
      MemAvailable that already excludes the services it was measured from: margin or double counting? Meanwhile 3 GiB
      stands. Owner: operator. Expiry: his ruling (then a one-line config change).
- [ ]  `core/control/arbiter/decision.go:585 (handoffRefusal), 498 (holderHandoffRule on the queue_busy path), 652-660 (hostRefusesClaim), 739-803 (hostRAMDecide), 375 (purgeExpiredClaims); grant.go:657,676 (nextFlipHold); batch_more.go:81-108 (batchLeaverFree, holderHandoffRule's claim read); heldcards.go:165-189 (heldClaimOwed); hostturn.go:36-48,75-81 (owedExcludedClaim, hostTurnBars); requester.go:41-59 (claimAgainst)` W1: one Acquire re-reads the request card's waiting claims 2-3 times over (the purge read at decision.go:375; the handoff read at 585 on the free-card path; the flip-gate demand read at grant.go:657 or 676 on the grant path — and the queue_busy path's handoff-rule read at batch_more.go:95, holderHandoffRule via decision.go:498) and every NON-excluded request pays two all-cards claim walks (heldClaimOwed at decision.go:747 and hostTurnBars' owedExcludedClaim at 728/hostramdecide.go:41 — each M purging `waitClaims` reads through claimAgainst, M = the governed-card count, 2 on this host) plus M holder-row scans (hostLockHolder at the top of hostRAMDecide, decision.go:742); and every external (unit-less) standing claim that would bar the request re-enters hostRAMDecide (hostRefusesClaim, decision.go:652-660) — repeating the 2M claim walks + M holder scans + the RAM-ledger rebuild (buildLedger, hostramdecide.go:33/70) + the host-probe forks (review 2026-11-25: "dozens of weaker render claims each paid a full host decision on every acquire"; the A-idle3 guard at decision.go:600 already limits the re-entry to claims that would otherwise bar). ~16/s dispatch + per-lease renew. Fix: read the request card's claims once per decision and hand the set down (the flip gate and the handoff reweigh it in memory — the display path's  shape), and ask the host decision once per (owner, job, need) pair per decision: the queue publishes one claim per queued job, so a standing owner's claims share the answer. **Acceptance:** a counting pin on the store's `claimReads`/`holdersOnCardReads` counters (added this chunk for /): one non-excluded Acquire on the free-card path makes 1 request-card claim read (not 3) and ONE all-cards walk pair (not 2); host decisions run once per distinct (owner, need) per decision; the handoff-bar and host-lock suites keep passing. Decision path — within-decision read-once only (no reordering, no answering from a previous decision, the spec's arbiter rule); a bigger move than the display-path fixes, which is why it is a record.
- [ ]  `core/control/arbiter/grant.go:736 (noteWorkActivity); decision.go:201 (Acquire wrapper), 283 (acquireInner candidate)` W1: one job-bearing Acquire/Renew reads the requester's owner row TWICE — noteWorkActivity's role-clasSing read (grant.go:736, the G2 activity gate: an external unit-less row is claim-backed, never job-backed) and acquireInner's candidate reconstruction (decision.go:283, INV-arbiter-9's "reconstruct the requester's own prior row"); and the decision path re-proves each holder row's liveness per row walk (holderFromRow + leaseLive across the lease-state build, reapDead, hostLockHolder's scan and the handoff's claim walk in one decision), while only the display path is memoized (A5's ownerLiveMemo, plus this chunk's ownerRowMemo). A reap in between (reapDead, grant.go:821 — `a.store.delete(h.id)` on a provably dead holder) can delete the requester's OWN row between the two reads, so collapsing them is a behavior question, not a pure read-once: the second read legitimately answers "no row" after a reap the first did not see. ~16/s. Fix: take the owner row once at the decision's head and pass the (row, existed) answer to noteWorkActivity and the candidate reconstruction — re-reading only when a reap actually deleted the requester's own row (a flag, not a guess) — and carry a per-decision liveness memo (the display path's ownerLiveMemo shape) into the decision's row walks. **Acceptance:** a counting pin on the store's `ownerStateReads` counter: one job-bearing Acquire makes 1 owner-row read (not 2); the decision's liveness proofs ask the liveness seam once per distinct holder (the A5 pin's shape, claimable_probe_test.go); the acquire/renew suites keep passing, with a reap-in-between case asserting the re-read still happens.
 - [ ]  `core/control/arbiter/releasenext.go:52 (ReleaseWithNext card resolution); release.go:68 (release decision read)` W1: a card-less ReleaseWithNext reads the requester's owner row TWICE — once to resolve the card from the row (releasenext.go:52, INV-arbiter-10) and again inside the release decision body it calls (release.go:68). No owner-row write or reap happens between the two (only the claim withdrawal), so the reads are identical — the same class as but across the ReleaseWithNext→release boundary instead of within release. Per card-less ReleaseWithNext (the "release and record the next claim" path, less hot than plain Release): 2 owner-row point reads. Fix: pass the already-read row into the release decision body (a `release(req, row, existed)` variant; Release and ReleaseJob pass a fresh read) so the card resolution and the decision share one read — a 3-caller signature change to the shared release body, wider than 's in-function change, so recorded for a focused packet rather than folded into this chunk. **Acceptance:** a counting pin on `ownerStateReads`: one card-less ReleaseWithNext makes 1 owner-row read (not 2); the release answer and the recorded next-claim are unchanged.
 - [ ]  `core/control/arbiter/renew.go:127 (claimAgainst), 134 (hostLockYield), 142 (anyForeignDemand), 162 (managedBoundaryDemand), 193/202 (boundaryDemand), 220 (hostBoundaryDemand); hostlock.go:356-357 (hostLockYield's per-card waitClaims); hostturn.go:39-40 (owedExcludedClaim's per-card claimAgainst)` W1: one Renew re-reads the waiting-claim set up to ~6 + 2M times (M = governed-card count, 2 on this host) — the stronger-yield read (renew.go:127), the host-lock yield's all-cards walk (hostLockYield, M reads), the idle-flip foreign-demand read (renew.go:142), the managed boundary's batch + claim reads (renew.go:162, 2 reads), the turn-bound/new-job boundary reads (renew.go:193/202), and the host-boundary owed-claim walk (hostBoundaryDemand→owedExcludedClaim, M reads) — every one a `waitClaims` read of the same card(s) at the same `now` with the same freshness window, i.e. the same claim sets read again. The RENEW-path twin of  (the decision-path claim re-reads). Per renew: up to ~10 claim reads in the yield-heavy case, 1 + M in the common heartbeat case; per-lease renew at ~16/s dispatch. Fix: read the request card's claim set (and the all-cards sets) once per decision and hand the sets down to claimAgainst/hostLockYield/anyForeignDemand/managedBoundaryDemand/boundaryDemand/hostBoundaryDemand (the display path's  shape) — a cross-file refactor of the claim-read helpers, so recorded with  for one focused packet. **Acceptance:** a counting pin on the store's `claimReads` counter: one common-case renew makes 1 + M claim reads (not the per-helper re-reads); the yield answers (reason, demand, wait age) are unchanged across the renew suites.
 - [ ]  `core/control/arbiter/ledger.go:275 (the "built at most once per hold" comment); hostlock.go:350 (hostLockYield's buildLedger); hostturn.go:65 (hostBoundaryDemand's buildLedger)` W3: the RAM ledger is rebuilt per call site, and the comment at ledger.go:275 claims it is "built at most once per hold by its callers" — but nothing enforces that: on the renew path hostLockYield (renew.go:134) and hostBoundaryDemand (renew.go:220) each build it, and a yield-mark `store.insert` (renew.go:147, the idle-flip mark clear) can land between the two, so the two builds are NOT always identical (the second sees the yielded mark). Per yield-heavy renew: 2 full ledger builds (each = M holdersOnCard scans + the host-RAM probe forks: MemAvailable + per-runtime anon + external up/anon). Fix: memoize the ledger per hold (a `ledgerMemo` cleared in beginHold, beside hostMemo) ONLY where no store write lands between the builds — the renew path needs the yield-mark insert accounted for (re-read after it), so this is the risky shape and is recorded, not fixed. **Acceptance:** a counting pin on the host-RAM probe forks (or `holdersOnCardReads`): one renew makes the ledger's M holder scans + probe forks once, not twice; the fit/yield answers are unchanged, with a yield-mark-insert-in-between case asserting the rebuild still happens.
 - [ ]  `core/control/arbiter/release.go:300 (ReleaseJob holdersOnCard), 318 (per-row a.release)` W1: ReleaseJob (the queue's job-terminal seam) reads each card's holder rows (holdersOnCard) and, for each PROVABLY-DEAD row of the finished job, calls a.release — which re-reads that same owner row (release.go:68) and re-reads the card's claims (batchLeaverFree). The row is already in hand from holdersOnCard, so the per-row release re-reads it. Bounded by the number of dead rows for the job (usually 0-1: a live, heartbeating owner keeps its standing lease and is skipped at release.go:313), so this is a rare, small cost — the job-terminal seam, not a per-second path. Per dead row: 1 owner-row re-read + 1 claim re-read. Fix: pass the already-read row into the release decision body (the same `release(req, row, existed)` variant as ) so the per-row release does not re-read the row ReleaseJob holds. **Acceptance:** a counting pin on `ownerStateReads`: a ReleaseJob over one dead row makes 1 owner-row read (not 2); the reap/restore answer is unchanged.
 - [ ]  `core/control/arbiter/yieldlog.go:41-45 (noteYieldAdvised's dead-entry sweep)` W2: when a NEW yield entry is created (a change of (job, reason, demand owner) on a lease — not every heartbeat, which early-returns at yieldlog.go:32), noteYieldAdvised sweeps EVERY entry in the bounded yieldNoted map, calling ownerState(owner) per entry to prune leases whose row is gone. Per new yield entry: len(yieldNoted) owner-row point reads (yieldNoted is bounded by the concurrently-yielding leases, a handful). This is a deliberate boundedness mechanism (the comment: "an entry outlives its lease only until the next new one"), so removing or thinning the sweep trades the bound for the reads — a behavior change, not a clean saving. Recorded so the tradeoff is documented; a fix would need a cheaper liveness check (the display path's ownerLiveMemo shape) that preserves the bound. **Acceptance:** if pursued, a counting pin on `ownerStateReads` showing the sweep's per-entry reads collapse to a memoized liveness ask, with the yieldNoted bound (no unbounded growth) preserved by a test.
 - [ ]  `core/control/arbiter/types.go:265-266 (expiredTTL)` W10 (static): `expiredTTL` is a byte-identical duplicate of `expired` (types.go:165) — both `!now.Before(h.expiry)` — and has zero callers (a grep across the package, including tests, finds only the definition; `expired` is the live one, called at grant.go:809/819 and types.go:201/203). It is dead code, not a runtime re-read: it costs nothing at runtime, so there is no per-unit-of-work number to measure and no count pin that fails on the old code — it does not meet the §6 fix bar (condition 4). Fix: delete the two lines (a one-line deletion for a future cleanup pass). **Acceptance:** the package compiles and all tests pass after deletion (behavior is unchanged because the function is never called).
