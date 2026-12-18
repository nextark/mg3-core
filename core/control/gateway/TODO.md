# TODO — core/control/gateway

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] The config-driven resident restart route (2026-12-17, D19):
      `POST /v1/runtime/restart` (`restart.go`) — validate, resolve the unit's
      model, mint the arbiter's restart window at the demand arrival
      (INV-arbiter-15), forward as `runtime.restart`, read the correlated
      `restart.result` bounded (`restored` / the named refusal / `restarting`
      on silence; fail-closed on an unwired seam). `stream_listener.go`
      `SendRuntimeRestart` + the restart-result sink; `wiring.go` the sink +
      the arbiter's `NoteRestartResult` clear. Pinned by
      `core/wire/streamclient_restart_test.go` (the receive path) + the
      `routePolicies` parity walk.
- [x] The deploy-drain and legacy-lease routes journal-line themselves
      (2026-12-18, D17/D18): every drain POST/DELETE carries an entry+outcome
      `queue_drain` pair (GET stays line-free); the legacy lease route
      journal-lines its status readback and every action outcome. Pinned by
      `drain_test.go` `TestQueueDrainJournalLinesEveryOutcome` and
      `legacy_lease_test.go` `TestLegacyLeaseJournalLinesTheReadback`.
- [x] Release blocker B2 (2026-12-12, operator-ordered): `reconcileSlotIdle` validates the
      incarnation (epoch) guard BEFORE the freshness watermark — a rejected-incarnation report never
      lifts `lastSlotRev` or writes `lastSlot`. The old order updated the watermark first, so an
      old-epoch report with a high revision POISONED the watermark and the live peer's
      lower-revision report (the real departed job) was filtered as stale forever (the operator's
      repro). The watermark/snapshot are written only after both guards pass; legacy inertness
      (empty epoch either side) and the within-incarnation freshness guard are unchanged.
      `reconcile_slotidle_test.go` (in-package, unexported seams) — RED on the old order, GREEN
      after.
- [x] (launch re-queue routing): `StreamListener.launchBudget`
      routes the typed launch_budget_exceeded to `Queue.RequeueLaunch` (bounded per-job retry
      under `queue.launch_retry_limit`; the gen store's in-memory attempt counter, reset on
      markTerminal; terminalize only on attempts+1 > limit), the wire.Err arm routes it, and a
      mid-run run_failed still terminalizes with no re-queue. `tests/contracts/gateway/
      launch_requeue_test.go` (real peer/pump path). INV-queue-30.

## Open
- [ ] OP-1125c `/v1/queue` still 0.13-0.25 s at ~115 rows after 46a94327 (mg3-8e's target 30 ms). Done so far, coder/hot-path 2026-11-25: the overview handler
      builds counts, rank and average from the one estimator snapshot (the second `sortedAged` and the third rows
      read are gone, the 503 `queue_unreadable` answer is kept through `QueueWindows.RowsUnreadable`).
      `displayFacts.Progress` dropped its full-blob `q.Get` (A3 done; the K7 finding is recorded below);
      `SetRenderProgress` and
      0-row `cas` stop bumping the store revision (A4 done: the revision is split — the rows cache follows
      rowsRev, the telemetry cache its own telemRev); the overview's claimable facts now read the arbiter ONCE per
      request (A5 done: `displayFacts` serves every entry from one `ClaimableAll` result, so the residency probe —
      a card-independent fact — is asked at most once per view, never under the arbiter's lock, instead of once per
      card; pins: TestOneOverviewRequestCallsTheResidencyProbeAtMostOnce here, TestClaimableAllProbeBlockingDoesNotBlockResponsive
      + TestClaimableAllProvesEachDistinctOwnerOnce in the arbiter package); one computation per (revision, second)
      shared by concurrent overviews.
      **Acceptance:** five curls of `/v1/queue` under 30 ms at ~120 rows; control CPU over 60 s at that depth.
- [ ] G-env Drop the flat half of the dual-emit error body once `mg3_shared.wire.client._error_from` unwraps `error`
      (`server.go` `errorEnvelope`). **Acceptance:** the client reads `error.code`; no Go or Python caller reads the
      flat members; `go test ./core/control/gateway/` and `shared/py/tests` pass.
      **Owns:** `core/control/gateway/server.go`,.

- [ ] GA-1 One queue job, several generations (2026-12-01 audit, plausible): after `POST /v1/jobs/{id}/resume`
      two generations bind one queue job; `genForQueueJob` (`store.go`, no `ORDER BY`) hands the writers one
      arbitrary row, so the result, the terminal mark and the quiescent release land on one generation only and
      `positivelyReleased` (`recovery.go`) can never be true for that job. Write to every row of `generationsFor`.
      **Acceptance:** a gateway test: resume, then result and quiescent, and both generations read terminal and
      released. Unknown: whether any caller uses `/resume`.
- [ ] GA-2 Errors the gateway drops (2026-12-01 audit): `terminalizeInterrupted` (`recovery.go`) and `fail`
      (`stream_listener.go`) ignore `Queue.Fail`'s error and `reconcileRunning` logs "terminalized" either way;
      the generation `upsert` and `setResult` writes are ignored (`admission.go`, `stream_listener.go`) while a
      streaming caller waits on that row alone; `requestRenderCancel` ignores `WithdrawQueueDemand`'s error;
      `RenderMetrics` turns a store error into `stalled_24h: 0` where the contract says 503. Each needs its
      named line or its refusal. **Acceptance:** a test per site with a failing store.
- [ ] GA-3 Waits that outlive the drain or the caller (2026-12-01 audit): `/v1/render/next` (up to 60 s) and
      `/v1/prepared/wait` ignore `Server.Drain` and, for the prepared wait, the caller's disconnect; INV-gateway-8
      says the drain ends every blocking wait in-band. Each holds `srv.Shutdown` for its 5 s.
- [ ] GA-4 A park and stronger LLM work (2026-12-01 audit, plausible): while an executor's lease is parked for
      its next render job (at most the card's `managed_idle_flip_secs`), nothing ends the park when a P1 LLM job
      arrives for that card; the operator's rule is "P1 LLM always beats External". Show at the arbiter whether a
      P1 acquire is refused during a park, then end the park at the admission of stronger LLM work.
- [ ] GA-5 The stream and the entry marks (2026-12-01 audits, plausible or low): the entry-hold merge
      (`entryhold.go`) keeps the stronger hold's priority and takes the newer, possibly later, deadline; a frame's
      sequence is allocated before the write lock, so frames can be written out of order and the peer's
      cumulative ack can prune a retained decision that was never written; the accept loop retries a persistent
      `Accept` error with no pause; `unmarkEntry`/`freeEntryJob` drop `busy[entry]` without checking the job and
      `markEntryBusy` overwrites a running job's mark (the live journal showed 360 `busy_running` answers in an
      hour: offers to an entry that ran a job); `callArbiter` holds the queue's deploy lock across the arbiter
      call, so a wedged arbiter also hangs `FreezeForDeploy`. Reproduce each before changing it.
- [ ] GA-6 Small (2026-12-01 audit): `batch.id: null` and `batch.more: null` pass as absent though the spec
      types them; the generic-persona map (`genericpersona.go`) is never trimmed; the chat body's `batch` object
      and its `invalid_batch`/`invalid_batch_id` refusals are not in `docs/contracts/gateway.md`.

## Waiting on a live observation
- [ ] N-zombie After the next execution-only restart (control staying up) no row stays running: `stream_reconcile
      terminalized job=... code=worker_restarted` in the control journal, or none needed (863155eb, live since the
      2026-11-25 09:32 deploy, whose control restart cleared the two zombie rows by boot recovery).

## Deferred / open
- [?] The estimator's "generated so far" (D20 §3.2) has no live source for a running generation: `wire.Progress`
      carries bytes and a time, not tokens, and the queue's stored generation record (job_telemetry) is written by
      CompleteResult at the FINISH (A3 proved it: a running job with no result yet has no telemetry row). The
      display's Progress seam therefore answers unknown for every running job and widens to the persona history.
      A live generated-tokens source (the execution side's counter) would need a new field or seam — not
      a tokens-from-bytes ratio (that ratio would be invented). Owner: operator.
      Expiry: the operator's morning ruling ; the seam stays
      unknown until then.
- [?] Timeout parity: the original cancels the job on a blocking-wait expiry (`reason=sync_timeout`); this package
      keeps the receipt-stands behavior (the run stays pollable). Align or keep. Owner: operator.
      Expiry: his ruling; meanwhile the receipt stands.
- [?] Identity families for the persona-m, root and feed callers (`queue/admission.go` has `persona-p` and `persona-n`; the
      `-async-v1-` prefix is payload-bound per the reference). Add each when its caller migrates to a derived id.
      Owner: operator's core session. Expiry: that caller's migration.

## Savings review — record-only (2026-11-28, `core/control/gateway (files 1 of 2)`; ..)

Recorded, NOT fixed (the operator's record-only mode, 2026-11-28: defer all fixes, record every finding for a
later fix plan). Every entry was verified against the code in this chunk before being recorded (a model finding
is a hypothesis until proven; the `/tmp` model extract is the lead generator, the code is the truth). Each carries
the counting/behavior pin to write when it is fixed. The §2 "already taken" items — `/api/gpu/status`
(gpustatus.go) and the `/v1/queue` overview (A2's single snapshot / A5's once-per-view arbiter read) — are NOT
re-recorded here.

- [ ]  `receipts.go:208-216 (resolveQueueJob), 192 (handleJobStatus's re-read); cancel.go:38/42 (handleCancel)` W1: a
      job-status poll of a NON-scoped (plain queue-job) id runs `resolveQueueJob`'s `queue.Get` probe (receipts.go:212)
      and discards the row it reads, then the caller re-reads the SAME full row at receipts.go:192 (`handleJobStatus`)
      — 2 full-row reads per status poll. `handleCancel` pays up to 3 (`resolveQueueJob`'s probe + the logging-only
      `before` read at cancel.go:38 + the post-cancel `job` read at :42). Per job-status poll / per cancel (the
      polling wrapper's cadence). Fix: have `resolveQueueJob` return the row it probed (a `*queue.Job` third value)
      and let the callers use it instead of re-reading. **Acceptance:** a counting pin on the store's `fullRowReads`:
      one non-scoped status poll makes 1 queue full-row read (not 2); one cancel makes 1 (not 3); the status/cancel
      answers are unchanged.
- [ ]  `store.go:247-254 (ownerOf)` W10 (static) + W4: `ownerOf` has zero callers anywhere in `core/` (a grep
      finds only its definition) and, when it does read, takes a full 13-column `get` (blobs included) to return one
      field (`Owner`). Dead code — the  shape plus "read too much." Fix: delete it (or, if a caller is added,
      read only the owner column). **Acceptance:** the package compiles and all tests pass after deletion (never
      called, so behavior is unchanged).
- [ ]  `recovery.go:189 (positivelyReleased's generationsFor), 210 (terminalizeInterrupted's generationsFor)` W1:
      boot recovery's `execution_lost_result` disposition reads the job's generation rows TWICE — `positivelyReleased`
      (recovery.go:189) reads them to prove release, and `terminalizeInterrupted` (called the same iteration,
      recovery.go:125) reads them AGAIN to mark them terminal. Per boot-recovery row dispositioned
      execution_lost_result: 2 `generationsFor` scans. Boot-only (once per control boot, INV-queue-9) — low
      frequency, recorded for completeness. Fix: have `positivelyReleased` return the set it read and pass it into
      `terminalizeInterrupted`. **Acceptance:** a counting pin on a `generationsFor` read counter: one
      execution_lost_result disposition makes 1 scan (not 2); the re-adopt/lost split is unchanged.
- [ ]  `admission.go:403 (awaitTerminal's gen.get), 395/393 (the 250ms tick + 600s ceiling)` W6 + W4: a
      non-stream chat-completion wait polls the generation's full 13-column row (blobs included — a completed
      result is up to a 2.4 MB payload, ~2 ms per point read) every 250ms for up to 600s — ~2,400 full-blob reads
      per long wait, when the wait only needs the `Terminal` flag. Per non-stream `POST /v1/chat/completions` that
      outlives its run. Fix: a terminal-event channel (the `liveChunks` subscription already exists for the stream
      caller's onChunk; add a terminal signal the non-stream wait blocks on, keeping the 250ms tick only as the
      fallback). **Acceptance:** a counting pin on the generation store's `get` calls: a completion that reaches
      terminal is read via the event, not the tick — the 250ms tick fires 0 times on the terminal path; the wait
      outcome is unchanged.
- [ ]  `prepared.go:195 (waitPrepared's queue.Get), 298-312 (queuePosition's Ordered()), 292 (fillQueueNode)` W6 +
      W2 + W9: the prepared `wait` loop re-reads the job's full row (`queue.Get`, blobs included) on every 0.5-5s
      pass, and on the terminal row and the timeout row `fillQueueNode`→`queuePosition` walks `queue.Ordered()` — a
      full scan AND sort of every queued row (no blobs) — just to report the job's rank and the queued depth. Per
      prepared wait: (timeout/0.5s) full-row Gets + 1 full ordered scan (terminal) + 1 full ordered scan (timeout).
      Fix: block on the queue's terminal event (the wait's poll becomes a fallback), and serve the position/depth
      from the same snapshot the wait already holds (or a light ordered read). **Acceptance:** a counting pin on
      `fullRowReads` + an `Ordered()` call counter: one prepared wait to terminal makes its terminal read via the
      event (not the sleep) and 0 extra ordered scans; the wait row's position/depth are unchanged.
- [ ]  `queuerows.go:147 (RenderProgressFor per running render job), 162 (queue.Get per recent render generation)`
      W2: `GET /v1/queue/rows` (the wall's 2s poll) makes a store read PER ROW — `RenderProgressFor(j.JobID)` for
      each running render row and `queue.Get(g.JobID)` (a full read, for the executor alone) for each recent render
      generation (up to 10, `recentGenerationsShown`). Per `/v1/queue/rows`: (running render jobs) progress reads +
      (≤10) full Gets, instead of one batched read. Fix: a batched progress read and a light (no-blob) executor read
      for the recent generations. **Acceptance:** a counting pin: one `/v1/queue/rows` at 110 rows makes its render
      reads in one pass (not per row); the row/executor answers are unchanged.
- [ ]  `lease.go:322-324 (projectLeaseResult's Marshal+Unmarshal of res)` W10: per lease request
      `projectLeaseResult` `json.Marshal`s the whole `arbiter.Result` and `json.Unmarshal`s it back into a map ONLY
      to read `res.State` through the type's custom `MarshalJSON` (which maps the engine state onto the wire's
      RefusalState vocabulary). The mapping is the exported `arbiter.WireState(res.State)` (refusalstate.go:160) —
      one call gives the same byte. Per lease acquire/renew/release: a full marshal+unmarshal of the Result. Fix:
      `wireState := arbiter.WireState(res.State)`; drop the round-trip. **Acceptance:** the lease response's
      `state` byte is unchanged (the refusal-mapped states match `WireState`); the response body is byte-identical,
      and a before/after shows the marshal+unmarshal gone.
- [ ]  `legacy_lease.go:186 (isLegacyLeaseBody's probe unmarshal), 202 (serveLegacyLease's re-unmarshal)` W1: a
      legacy-dialect lease body is unmarshaled TWICE — the dialect probe (`isLegacyLeaseBody`) unmarshals the raw
      body into a map to test its keys, then `serveLegacyLease` unmarshals the SAME raw body again into
      `legacyLeaseRequest`. Per legacy lease: 2 full unmarshals. Fix: unmarshal once into the request struct and
      probe the struct's fields (the dialect hallmark keys are struct fields). **Acceptance:** the legacy dialect's
      answers (the projected lease rows) are unchanged; a before/after shows one unmarshal.
- [ ]  `server.go:394 (normalizeHistoryMessages), 410 (decodeMessages), 411 (the Payload marshal), 428 (TurnUID's re-marshal)`
      W1 + W3: one admission re-parses the body's messages and re-marshals the body several times —
      `normalizeHistoryMessages` parses `messages`, then `decodeMessages` decodes them AGAIN, then
      `cr.Payload = marshalField(body)` marshals the whole body, then `TurnUID(cr.Payload)` unmarshals the payload
      into a map, rebuilds the identity, and marshals it for the digest. Per admission (one per model call):
      messages parsed 2x, body marshaled 2x, payload unmarshaled 1x. Fix: derive the turn identity from the
      already-decoded body (one parse) and stop the second marshal for the digest. **Acceptance:** the derived
      turn-uid and the admitted payload bytes are unchanged; a before/after shows the extra parse/marshal gone.
- [ ]  `server.go:463-476 (decodeBatchHint's two unmarshals of batch)` W1: the `batch` hint's raw is unmarshaled
      TWICE — once into the typed struct (`id`/`more`) and again into `map[string]json.RawMessage` for the closed-key
      check. Per admission that carries a `batch` key: 2 unmarshals. Fix: unmarshal once into the map, check the
      closed key set, then decode `id`/`more` from the map's raw values. **Acceptance:** the batch's `id`/`more`
      answers and the unknown-key 400 are unchanged; one unmarshal.
- [ ]  `resultview.go:104-115 (timingsMap's Marshal+Unmarshal of Timings)` W10: per result projection `timingsMap`
      `json.Marshal`s the `wire.Timings` and `json.Unmarshal`s it back into a `map[string]any` just to render it as
      a map. Per job-status/result read that carries timings: a full marshal+unmarshal. Fix: build the map's
      snake_case fields directly from the struct (or marshal once into the view's own buffer). **Acceptance:** the
      rendered `timings` object is byte-identical; the round-trip is gone.
- [ ]  `chunkhub.go:85-91 (keepalive), 96-100 (role), 116 (finish)` W3: while a caller waits its turn, EVERY
      250ms tick builds a nested `map[string]any` and marshals it for the keepalive frame; the stream's opening role
      frame and its finish frame each build nested maps too. Per waiting turn: a fresh map+marshal per tick
      (thousands over a long queue wait). Fix: precomputed static frame templates (only the `id` changes); format
      the id in, skip the per-frame map build+marshal. **Acceptance:** the frame bytes (the SSE data lines) are
      unchanged; the per-tick map build+marshal is gone.
- [ ]  `admission.go:737-744 (personaByFold), 729-732 (resolvePersonaCandidate)` W9 + W3: per admission the
      persona selector re-scans the registry's persona names up to 3 times (the candidate, the `mg3-`-stripped
      candidate, the `mg3-`-prefixed candidate), and each scan lowercases every one of the ~67 names
      (`strings.ToLower` allocates per name). Per admission: up to 3 × 67 ToLower calls. Fix: a case-folded name map
      (lower→canonical) built once per registry change; the selector is a map lookup. **Acceptance:** the resolved
      persona name and the unknown-persona 400 are unchanged; the per-admission ToLower calls drop from up to 201 to
      the folded-map lookups.
- [?]  `store.go:331-348 (trimFinished), 318/334 (setResult/markTerminal call it)` W4: every terminal generation
      write (`setResult` on a completed result, `markTerminal` on a terminal error) runs `trimFinished` — a
      `DELETE ... WHERE terminal=1 AND updated_ts < (… ORDER BY updated_ts DESC LIMIT 1 OFFSET ?)` with NO index, a
      full scan of the generation table per terminal write. Per completed/errored job: 1 full generation-table scan.
      Fix: an index on `(terminal, updated_ts)` (a schema change — a read-and-record area, hence `[?]`) or an
      amortized/scheduled trim instead of per-write. **Acceptance:** `EXPLAIN QUERY PLAN` shows an index (SEARCH)
      instead of a full scan (SCAN); the retained-generation count (1000) is unchanged.
- [ ]  `profiles.go:133-160 (LoadedProfile), 178 (chainFor)` W3 + W9: per dispatch decision that carries a
      NamedModel (each lane's walk, ~16/s) `LoadedProfile` calls `chainFor` (a registry `Persona` lookup per call)
      and then walks the chain entries TWICE (the named-model match loop + the first-loaded loop, re-reading
      `p.loaded[e]`). Per named-model dispatch: a registry lookup + a double chain walk. Fix: cache the persona's
      chain (and the first-loaded answer) per registry/profile change. **Acceptance:** the loaded-profile answer is
      unchanged across the dispatch suites; a before/after shows the chainFor lookup + double walk replaced by a
      cached read.

## Savings review — record-only (2026-11-28, `core/control/gateway (files 2 of 2)`; ..)

Same record-only mode as the chunk-1 block above (recorded, not fixed; every entry verified against the code
before recording; gpustatus.go's `/api/gpu/status` projection and the once-per-view ClaimableAll are the §2
"already taken" items and are not re-recorded).

- [ ]  `stream_listener.go:1001-1033 (EntryFree's q.Get), 980-991 (the busy-map half); queue/fallbackgate.go:72-88 (behindElastic re-invokes free() per earlier chain entry)` W4 (+ W9 by call volume):
      `EntryFree` — the seam every dispatch pass calls for the busy half of INV-queue-15 — self-heals a STALE busy
      mark with a FULL row read (`s.q.Get(b.jobID)`, blobs included: a running image job's row carries its
      megabyte payload, ~2 ms per point read per spec §5.1) to check ONE field (`Status`). The dispatch walk
      (queue.go `Dispatch` → `selectWalkSeam` → `chainDispatchable`) calls `EntryFree` once per QUEUED job × busy
      entry before that job's walk finds a free entry, and `behindElastic` (sub-P1 jobs) re-invokes `free()` once
      per EARLIER chain entry. Per dispatch pass (4 lanes, 4 passes/s idle-baseline, ~110-160 live rows): ~100
      full-row (blob) reads for the running job's row per lane when its card is executing — ~640/s at the
      baseline cadence, ~2 ms each while a megabyte-payload job runs there. Fix: a LIGHT (no-blob) status read —
      the queue's `findLightByID` precedent  exposed as e.g. `Queue.StatusOf(jobID)`; `EntryFree` needs
      only `Status` (the pending-map check is in memory). **Acceptance:** a counting pin on the store's
      `fullRowReads`: one dispatch pass with a busy entry makes 0 full-row reads in the EntryFree path (light
      reads instead); the self-heal answer is unchanged — a stale terminal/queued mark still frees the entry
      (the 2026-10-30 lane-starvation regression test keeps passing).
- [ ]  `stream_listener.go:625-636 (markConsumed's dedup eviction scan)` W9: the bounded inbound dedup
      (`dedupWindowMax` = 8192) evicts by scanning the WHOLE seen map whenever the set is over the bound —
      `for q := range s.seen { if q <= s.floor { delete } }`. Once a long streaming turn fills the window
      (a 10-minute turn at 20 tok/s carries ~12,000 unique seqs), EVERY subsequent inbound frame re-scans all
      ~8,192 entries to delete at most ONE (the seq that just crossed below the floor; seqs are strictly
      increasing per direction, so exactly one ages per frame in the no-loss case). Per long turn: ~12,000 ×
      8,192 ≈ 10^8 map iterations of pure bookkeeping on the reader goroutine (the hot path of every streamed
      token delta). Fix: O(1) per-frame eviction — with strictly-increasing per-connection seqs the only key
      that can age out on frame `seq` is `seq - dedupWindowMax` itself: a single `delete(s.seen, s.floor)` (+ the
      `dedupEvicted` count) when that key is present, replacing the scan (the seen set is reset per
      connection, so the consecutive-seq argument holds). **Acceptance:** a counting pin (an eviction-work
      counter, or an iteration pin on `markConsumed`): steady-state frames over a full window do O(1) eviction
      work (0 full-map scans) vs one full scan per frame on the old code; the dedup semantics are unchanged
      (at-or-below the floor reads SEEN, `DedupWindow()` size/evicted match, the saturation regression tests
      keep passing).
- [ ]  `render_lane.go:193-211 (managedJobOn), 277/470 (OfferRender/finished's q.Get for the render job's own row)` W4 + W7:
      a render entry free check (`RenderEntryFree`, called per render job × chain entry per dispatch pass, incl.
      `behindElastic`'s earlier entries) takes the arbiter's FULL status snapshot — `arb.OpenLeases()` (the
      `/api/gpu/status` leases projection: the arbiter's `mu` + `beginHold` + every lease row's holder liveness
      proof) — and then, per ACTIVE managed lease backing a running job, a FULL `l.q.Get(ls.ActiveJobID)` (blobs
      included) to check one field (`Status == running`); and a render job's own row is full-read twice per
      lifecycle (OfferRender:277 for `Media`/`Workflow`/`Chain`, finished:470 for the claim withdrawal). Per
      dispatch pass with a queued render job and a card holding managed leases: (chain depth) arbiter status
      snapshots + (active job leases) full row reads. Fix: a light status read for the `ActiveJobID` check and
      for the render job's own row (the `findLightByID` precedent), and one `OpenLeases` snapshot per dispatch
      pass per entry (the answer is stable within the pass's walk, as 's is) rather than one per
      entry-check. **Acceptance:** a counting pin: one dispatch pass with a queued render job makes 0
      full-row reads in the render-free path (light reads) and at most one `OpenLeases` per entry (not per
      entry-check); the render entry-free answer is unchanged (an active managed lease still reads busy,
      `RenderEntryFree`'s regression tests keep passing).
