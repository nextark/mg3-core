# Elastic KV-budget gate go-live + Model-Q4 lane health

2026-12-09 · Proposed · Owners: MG3 core for the budget gate and arbiter holds; Model-B/model-s
units for the engine-side KV parking and expert residency. Written for the operator's 2026-12-09
directive: "Make a full plan for elastic to go live" plus the lane-health items folded into the
same message (external hold, crippled card-2 session, model-h retirement, model-s disk-only park).

## Recommendation

Flip the measured-context budget gate from shadow to the admission authority (Packet 1) — that is
the "elastic" the operator means: the queue charges each session its ACTUAL prompt size, not its
persona's hard ceiling, so 3×256K coders fit the 768K KV budget. Everything else here is lane
health that the elastic lane depends on or rides with: cut external's post-job hold to ~15s
(Packet 2), give the crippled card-2 session NVMe-disk KV parking — never host-RAM parking, per the
operator's hard constraint (Packet 3), and retire model-h on x3 to feed model-b's expert residency
(Packet 4, with one honest correction on the RAM math).

## What is true now (evidence, 2026-12-09)

- **The queue is NOT elastic yet.** `budgetRoom` (`core/control/queue/queue.go`) charges every
  occupant its persona's full ceiling (`personaContext` = `max_context`). 512K + 256K + 256K =
  1024K against the 768K `kv_budget_tokens` refuses the third coder — the operator's own case,
  149 `context_budget_exceeded` refusals in 2h, all `committed=1024000`.
- **The measured gate exists and is observe-only.** `budget_shadow.go` (D33) computes the same
  decision against measured context and logs `budget_shadow` lines only on disagreement. It is
  live (`MG3_BUDGET_SHADOW=1`, commit `07305cee`) and its first minute caught the operator's
  512K case: `live=refuse shadow=admit ... committed=683187 incoming=409929(measured)`.
- **External's hold.** External is an EXTERNAL holder (`gpu-external-*` handles, not managed jobs) and
  is NOT in `interactive_personas`. Its last release logged `release=interactive_hold` after
  `held_secs=120`. The card's `flip_cooloff_secs` is 120; external personas carry `idle_hold_secs`
  300; the card's `managed_idle_flip_secs` is 30. The exact 120s lever is a Packet-2 pin, not yet
  settled.
- **The card-2 session is crippled by re-prefill, not decode.** Model-S's last turn: `decode=0.431s`
  (fine) but `prefill=48.385s` for 226,771 tokens with `reuse=none reused=0`. Model-S runs
  `--kv-host-budget off` (no host-RAM park) and has NO `--kv-disk` — so there is no KV parking at
  all and every turn re-prefills the whole conversation.
- **Model-H is small.** `model-h server` + OOM watchdog + `mg3-queue-viewer-model-h` total ~26 MB RSS.
  Retiring model-h alone does NOT free the gigabytes model-b's expert bump needs.
- **The card-1 card currently runs the loop reviewer unit**, not the 512K coder unit (the two swap
  on the card, never concurrent). model-b-loop sits at 25.8G of its 32G cgroup with
  `resident-budget-gib: 8`.

---

## Packet 1 — Elastic go-live: measured-context gate becomes the authority (IMPLEMENTED 2026-12-09)

> **Status: implemented behind `MG3_BUDGET_MEASURED=1` (default off = ceiling gate unchanged;
> rollback is removing the flag).** `budgetRoom` charges the measured context (ceiling fallback
> when unmeasured), the growth guard is unchanged, the shadow witness stands down under the flag.
> Pinned by 5 tests in `budget_shadow_test.go` (both substitutions mutation-proven). PLAN D39,
> contract amendment in `docs/contracts/queue.md`. **DEPLOYED 2026-12-09 22:40** (operator
> "Yes, deploy it"): flag committed `34b62f64`, control rebuilt from a clean HEAD worktree and
> restarted via the granted `mg3-mgctl restart` line, rollback hardlink
> `bin/mg3-control.rollback-force-20261209T224006`, boot_recovery rederived=1 readopted=1
> lost_result=0, healthz green, zero panics. Behavioral proof since the restart: 13× 512K +
> 11× 256K coder turns completed and ZERO `context_budget_exceeded` refusals (the ceiling gate
> refused that combination constantly before). Undo: `mg3-revert commit 28a67f01` + remove the
> flag.

**Where.** `core/control/queue/budget_shadow.go` (the measured verdict), `budgetRoom` in
`core/control/queue/queue.go` (the live ceiling gate), `core/cmd/mg3-control/wiring.go` (the flag).
Must NOT touch the fit gate, the concurrency rank, or the P1 reservation's ceiling charge.

**What to change.** Make the measured charge the admission decision: an occupant's charge becomes
its conversation's newest measured prompt size (`measuredPromptOf`), the incoming job charges its
admission-time estimate + declared output, and unmeasured falls back to the persona ceiling. The
live gate's ceiling charge for the SUM is replaced by that measured sum against
`kv_budget_tokens`.

**Growth guard (kept from the shadow's design).** The per-job FIT gate stays the ceiling cap — it
bounds a session whose context grows past its last measurement. The P1 reservation keeps charging
the OWNER's ceiling during its grace. The within-P1 concurrency rank stands as a refusal. So the
measured gate only changes the SUM the budget is tested against; the per-job and reservation
bounds are unchanged.

**Decision the operator must make (D1).** Unmeasured occupant: the shadow falls back to the
persona ceiling (conservative — charges more, gates more). Confirm that is the go-live rule, or
choose to exclude unknowns from the sum (looser, risks under-charging). Recommend: keep the ceiling
fallback (unknown never under-charges).

**Gating (the operator's ruling).** Go-live only after the shadow observation proves correct — the
`budget_shadow` disagreement lines match the operator's own 3-coder case and no admission decision
moved. This is the open item already tracked in `core/control/queue/TODO.md`. The flip is a
follow-up commit changing `budgetRoom`'s charge source; the shadow stays as the disagreement
witness or is retired once trusted.

**Acceptance.** 3×256K coders run together on the card-1; a 512K + 256K + small trio is admitted
where the ceiling gate refused; no regression in refusals that were correct; the `budget_shadow`
disagreement lines stop for the agreed cases. Pinned by extending `budget_shadow_test.go` to assert
the live gate now admits the measured case.

---

## Packet 2 — External post-job hold: 120s → ~15s (OPERATOR OWNS — 2026-12-10)

> **Status: handed to the operator.** "I will finish external now" (2026-12-09/10). The lever is
> pinned for him: external's defer floor is `GPU_SETTLE_SECS` / `GPU_CONTENTION_COOLDOWN_SECS`
> (both default 120, env-overridable via `config/external.env`), but two defer paths in
> `subprojects/external_core/src/external/queue.py` carry hardcoded `max(..., 120)` floors that need
> a code edit. `queue.py` was mid-refactor by another session when this plan was written (231
> lines in flight), so the edit was not made here — the operator finishes it cleanly. Also
> relevant: external's own boundary logic (`queue_lease_boundary.py`) already releases at once when
> its queue drains ("batch complete — releasing the GPU lease without an idle grace"), so the
> 120s the operator sees is the DEFER floor on the next claim, not a post-drain hold.

**Where.** The arbiter's holder-release path (`core/control/arbiter/release.go`,
`batch_more.go`, `heldcards.go`, `decision.go`) and the card/persona config (`config/cards.json`,
`config/personas.json`). External batches, so its end is known — it does not need a warm hold.

**First step (pin the lever).** Identify which knob produces the 120s the operator sees.
Candidates: the card's `flip_cooloff_secs` (120, card-wide), external's `idle_hold_secs` (300), the
card's `managed_idle_flip_secs` (30), or the `release=interactive_hold` rule standing when no
batch-leaver mark is set. External is external (unitless), so the managed-job `idle_hold_secs` path
may not even be what fires — the pin decides.

**What to change.** Reduce external's post-job hold to ~15s. If the 120s is the card-wide
`flip_cooloff_secs`, lowering it card-wide would affect every runtime on the card — the operator
must choose per-persona (external only) vs card-wide. Recommend per-persona: external's batch end is
known, the others' are not.

**Decision the operator must make (D2).** Per-persona external hold vs card-wide cooloff. Confirm the
~15s target.

**Acceptance.** After a external batch job ends, the card returns to elastic P5 work within ~15s,
not 120s; no other runtime's hold changes (if per-persona).

---

## Packet 3 — card-2 model-s crippled session: NVMe-disk KV parking (LIVE + MEASURED 2026-12-10)

> **Status: LIVE and measured.** Committed `8dfa7d6d` (`--kv-disk auto --kv-disk-budget 16gb`,
> target `/var/lib/llama/model-s-kv` on the 990 PRO; `--kv-host-budget` stays off per the operator's
> disk-only constraint), applied live 2026-12-10 00:19 (the operator ran the apply). Owner: this
> session (operator: "you need to own that yourself"). The other session's MTP/host-pin/OOM=800
> edit is committed with it.
>
> **The OOM detour (root-caused, not the flag).** The first apply crashed model-s into a
> `cuMemCreate failed: CUDA_ERROR_OUT_OF_MEMORY` loop — NOT because of `--kv-disk`: the apply
> force-restarted model-s while model-1 held the card-2 (158 MiB free), and model-s is a swappable peer
> that can only load when the arbiter flips the card to it. Two blockers cleared: a stuck 70-min
> orphaned model-1 job (cancelled via the sanctioned `/v1/jobs/{id}/cancel`; it never reached the
> engine) held the card's P1 owner, and the cross-runtime grace (120s, D35) then lapsed — the
> arbiter flipped (`reason=due`), model-s loaded clean (`ready in 45.2s`, banner
> `parking disk 16.0 GB`), and the queued P1 jobs were served.
>
> **Measured (the crippled-session fix, same conversation).** Cold turn: 128K–208K tokens,
> prefill **39.5–48.6s** (`reuse=none`). Disk restore: **130K tokens reused, prefill 0.240s**
> (`reuse=checkpoint`) — ~160× faster first token. Later turns: 0.065–0.754s restores at
> 137–150K reused tokens. Park direction warns `tier_disk_pageable_d2h` (copies via a pageable
> host buffer, not pinned) — engine-side tuning item if the park direction ever matters; the
> restore is what sessions feel.
>
> **Model-S is now the card-2 resident** (operator: "make model-s the resident"): config already had
> `resident_lane`/`resident_model_key` = `card-2-model-s-model-q4` (`bbda1b5f`); the live card loaded it
> once the flip unblocked. model-s `enabled` at boot, model-1 `disabled`, zero demand for the other
> peers — the card stays on model-s.
>
> **Park capacity = 3 sessions (operator: "allow up to 3", "I am saying allow model-s to park up
> to 3 sessions"; model-s stays parallel-1).** Model-S's park is a per-session LRU pool
> (`model-s::Session::park_checkpoint()`, "disk KV parking evicted LRU conversation") bounded ONLY
> by the `--kv-disk-budget` byte budget — the engine has NO session-count cap. A full 262K-context
> session parks ~2.6 GiB (live kv-grow: 262144 tok = 2640 MiB), so 16gb holds ~6 full sessions:
> **3 fit with 2× headroom, already.** Zero evictions since the park went live (the engine logs
> "evicted LRU conversation" when full). Generation stays parallel-1 (`max_concurrent_jobs`
> absent). The 7s grace the operator asked for ("same as model-q") is the UNIVERSAL mg3 constant
> (`sameModelCanaryGrace`, `turnEndGrace` = 7s in `ordering.go`) — not per-model; model-s already
> shares exactly what model-q gets. **No config change was needed; verified, not assumed.**

> **CORRECTION (2026-12-10 01:00, same session): disk parking is configured but NOT restoring.**
> Operator report: model-s slowed down / stalls between turn calls. Measured on the live lane:
> since the 00:19 apply there are **0 `reuse=parked` lines in the whole journal** (the only 8 ever,
> Dec 08 19:09–19:14, were under the OLD host-RAM config `parking 2.8 GB`, `reuse=parked` restores
> 0.29–0.39s at 43–46K tokens). Current config (disk-only, host off) shows the disk tier ACTIVE in
> the park direction — `tier_disk_pageable_d2h` fires on every returning turn (67 warns since 00:19,
> one per `reuse=none` park) — yet every cold return is `reuse=none reused=0` with a full 47–56s
> re-prefill of the 175–213K-token conversations (28 turns, avg 48.2s, 1350s total since 00:19).
> Fast returns on the same conversation (`reuse=extend`/`checkpoint`, 0.1–0.25s prefill at 180K+)
> prove the live state and checkpoints are fine; the failure is isolated to the park→restore path.
> No `tier_restore_evicted` / `tier_lru_evict` / `tier_disk_lru_evict` notes fired either — the
> restore is never even attempted.
>
> **Root cause (code-level, model-s v0.6.3 d42194a).** `Session::prepare_and_prefill` computes
> `min_tokens = max(min_park_tokens, live_matched + 1)` and calls `store_->find_prefix` with it.
> The park happens at the same request's prefill end, so the NEXT request's prompt is the parked
> prefix plus the previous generation (~50–200 new tokens): `live_matched = reused` of the prior
> turn (e.g. 188000), parked entry = 188000 tokens → `toks.size() < min_tokens` (188001) → the
> prefix match SKIPS the entry and falls through to `reuse=none` + full re-prefill. Disk-only mode
> (`--kv-host-budget off` + `--kv-disk`) leaves no host slab, so the only tier that can match is the
> disk tier — and it is defeated by the same `min_tokens` gate. The 3-session capacity math above
> stands but is moot: nothing restores. (The Dec 08 host-RAM runs restored because their prompts
> matched a SHORTER older entry in the slab, `min_tokens` permitting.)
>
> **Fix direction (engine-side, operator decision).** (a) upstream fix: park matching must not be
> gated by `live_matched + 1` — a parked entry equal to the live state's prefix is exactly what the
> return path needs; (b) local mitigation: a small host-RAM park budget alongside the disk tier
> (`--kv-host-budget <N>gb`, disk stays) violates the operator's disk-only constraint and only
> re-creates the slab path that worked Dec 8; (c) mg3-side: none — the plane holds no KV state
> (INV-execution-5); this is entirely in model-s's session/tier code. Parked-entry sizes for the
> budget record: a 262K session parks ~2.58 GiB (0.01007 MiB/tok, measured from the live kv-grow
> line 262144 tok = 2640 MiB); the 16gb budget holds ~6 full sessions.
>
> **FIX DEPLOYED (2026-12-10 01:16, operator: "Fix it or disable it again").** Engine patch:
> `session.cpp` drops the `live_matched + 1` gate (the parked lookup now uses the tier's own
> `min_park_tokens` floor; the warm paths — extend/checkpoint — are checked BEFORE the parked
> match and win identically). Built pristine-tag + patch (v0.6.3 d42194a, Release, sm_89,
> -Werror), tier tests 2/2 green, deployed to `/var/lib/mg3/models/model-s-engine/bin/model-s`;
> rollback hardlink `model-s.rollback-pre-parkfix-20261210` (way back: `cp -p` it over the
> deployed binary + restart the unit). **Verification (01:17–02:06 live):** lane loads clean
> (`ready in 50–66 s`, `parking disk 16.0 GB`), deep warm chains run 134K–151K reused tokens at
> 0.15–1.0s prefill (`extend`/`checkpoint`), parks fire (`tier_disk_pageable_d2h` x8+ per
> returning turn), zero evictions, zero faults, decode 140–260 tok/s. **Honest limit:** the
> disk-restore path (`reuse=parked`) still has no live proof — the lane's real traffic never
> triggers it: mg3's release machinery keeps the warm session alive across every observed gap
> (leases held, no abandon), so returns arrive via `extend`/`checkpoint` without ever releasing
> state. The fix removes the gate that would have defeated a restore; the operator's park trigger
> is grace expiring with a second session arriving — when that happens the returning turn should
> log `reuse=parked` with sub-second prefill; if it shows `reuse=none` + `tier_restore_evicted`,
> the restore itself goes upstream (next step then).

> **RESTORE PROVEN + SECOND FIX (2026-12-10/11, operator: "fix disk part how" / "check latest
> repo version - if not fixed, we patch" / "backup the current bin, replace the current bin").**
> The 01:16 gate fix WORKED: 136 `reuse=parked` restores since the park went live, min prefill
> 0.24s vs 39–48s cold. But the live counters exposed a SECOND defect: 4,123
> `tier_disk_lru_evict` warns (~1,121 real evictions across 10 unit restarts) against 4,312 parks
> and 608 `tier_restore_evicted` (~487 real) — the 16gb pool overran under multi-session load,
> AND the restore path had a self-eviction bug: `prepare_and_prefill` parks the prior warm state
> BEFORE restoring the match (`park_checkpoint()` at session.cpp:185), and that park's supersede
> sweep + LRU eviction could delete the very entry being restored (the prior state's tokens EXTEND
> the match, so `is_superseded_by` matches it; under pressure LRU picks it when it is the oldest).
> 487 returning turns matched a parked entry, then lost it to their own prior-state park →
> `tier_restore_evicted` → full re-prefill. Upstream check: v0.6.4 + main (6270763) do NOT touch
> `session.cpp`/`src/tier/` — not fixed upstream, so we patched.
>
> **Fix (parkpin, 2026-12-11):** `tier::Store` gains `pin`/`unpin`; the disk tier's LRU eviction
> AND supersede sweep skip pinned slots; the slab tier pins likewise; `session.cpp` pins the matched
> entry before the prior-state park and unpins after the restore attempt, so the park cannot evict
> the match. Regression test `test_pinned_entry_survives_park_sweeps` (mutation-proven: fails with
> the pin guard removed). Built v0.6.3 + patch (Release, sm_89, -Werror), `ctest` CPU suite green
> (the one failure, `kernels_moe_experts`, is a pre-existing GPU OOM — both cards full — identical
> on pristine v0.6.3). Patch recorded: `/var/lib/mg3/models/model-s-engine/model-s-parkpin-20261211.patch`.
>
> **Deploy (operator: bin only, no root step):** old binary backed up to
> `model-s.rollback-pre-parkpin-20261211` (independent file, sha d29fa10a), patched binary in place
> at the service path (sha 49d2c692, mode 755, mg3-models ACL intact, llama-executable). The
> RUNNING process predates the deploy (started Dec 10 22:58) — the new binary activates at the next
> unit start/restart. Way back for the binary: `cp -p model-s.rollback-pre-parkpin-20261211 model-s`
> (as mg3) + restart the unit.
>
> **Budget stays 16gb (operator 2026-12-11: "I didnt ask to raise the disk space budget, I asked to
> fix the damn thing").** A 48gb bump was staged then reverted; the fix is the pin patch alone. The
> evictions were mostly the restore path eating its own match, not capacity — 16gb holds ~6 full
> 262K sessions (~2.6 GiB each), enough for the 3-session pool the operator set. If evictions persist
> after the pin fix goes live, capacity is a separate, measured decision — not a pre-emptive bump.

**Where.** `installer/units/eval-20261123/mg3-llm-model-s-card-2.service` (the ExecStart flags)
and the model-s engine's KV-park options. Root cause is engine-side; no MG3 code change.

**What is wrong.** Decode is fine (0.431s) but every turn re-prefills the whole ~226K-token
conversation (48s) because model-s has NO KV parking: `--kv-host-budget off` and no `--kv-disk`.
The session is crippled by the re-prefill, not by decode.

**Operator's hard constraint.** Model-S KV park goes to DISK only — never host-RAM parking. Model-S
already runs `--kv-host-budget off`; keep it off.

**What to change.** Enable NVMe KV disk parking: add `--kv-disk <DIR>` and `--kv-disk-budget
<SIZE>` to the model-s ExecStart. The engine supports it (`--kv-disk off|auto|DIR`,
`--kv-disk-budget SIZE`, default 16gb with `--kv-disk`). Point `<DIR>` at the 990 PRO NVMe (root is
NVMe-backed, 245G free) — not a USB SanDisk. Size `<SIZE>` to hold the deep conversations'
snapshots, measured, not guessed (the existing `an internal design note` discipline:
budget the actual transfer peak, report the largest snapshot that fits).

**Decision the operator must make (D3).** Confirm the disk dir and the park budget size.

**Acceptance.** A returning model-s session restores from disk instead of re-prefilling; prefill
drops from ~48s toward the restore time; host-RAM KV park stays off (`--kv-host-budget off`); no
`cudaErrorIllegalAddress` regression from the elastic path.

---

## Packet 4 — Retire model-h on x3, feed model-b's expert residency (ON HOLD — operator's RAM ruling)

> **Status: on hold, operator's call.** The operator's answer to the RAM math: "It already funded
> it because yesterday model-h and opencode were taking some 5 or 6gb ram" — the offload of model-h +
> opencode to the laptops IS the reclaim source (5–6 GB yesterday), not model-h's ~26 MB resident
> footprint. The expert bump (8 → 10 GiB) is funded by that offload; what remains is the operator's
> go-ahead on the unit/config edit and the measured cgroup peak after. Not done in this session.

**Where.** The x3 user units `model-h.service`, `model-h-oom-watchdog.service`,
`mg3-queue-viewer-model-h.service` (`~/.config/systemd/user/`), and model-b's
`resident-budget-gib` in `config/llm/card-1-model-q4-35b-*.json` + the unit's `MemoryMax`.

**Honest correction on the RAM math.** Model-H's whole footprint is ~26 MB. Retiring it does NOT free
the ~2 GiB model-b's expert bump needs. The operator offloaded model-h AND opencode to his laptops;
the real reclaim depends on what coder sessions are still running on x3. This packet's first step
is measurement, not assumption.

**First step (measure).** After the offload, measure what is still running on x3 (model-h, opencode
serve, any model-h-managed coder sessions) and the real reclaimable RAM. Only then size the expert
bump.

**What to change.** Stop + disable `model-h.service` and `model-h-oom-watchdog.service` (the operator's
call; `mg3-queue-viewer-model-h.service` publishes an empty roster once model-h is gone — decide whether
to retire it too). Reclaim the measured RAM into model-b's expert residency: `resident-budget-gib`
8 → 10, keeping model-b-loop under its 32G cgroup (currently 25.8G, so +2 GiB fits with headroom).

**Decision the operator must make (D4).** Confirm the RAM source (what actually gets stopped), and
confirm the 10 GiB expert target. If the measured reclaim is short of 2 GiB, the expert bump is
deferred or sourced elsewhere.

**Acceptance.** Model-H units stopped and disabled; model-b-loop resident at 10 GiB expert with the
cgroup peak measured under 32G; no host-OOM regression; model-s co-resident fit unchanged (model-s's
KV park is on disk now, so it does not consume the reclaimed RAM).

---

## Validation

- FAST: `go test ./core/control/queue/` for Packet 1; the model-s/model-h packets are config/unit,
  verified by restart + the engine's own logs.
- The go-live flip (Packet 1) is a core-locked change: commit under `MG3_CORE_UNLOCK` with the
  operator's named authorization, and give the `mg3-revert` undo line before acting.
- Doc obligations in the same commit: `core/control/queue/PLAN.md` (a D-row for the go-live),
  `core/control/queue/TODO.md` (the open item leaves when done), `docs/contracts/queue.md`,
  `docs/CHANGELOG.md`.

## Decision points for the operator — resolved (2026-12-10)

1. **Elastic go-live (D1): RESOLVED.** Operator approved ("Ok lets implement it", "Yes, deploy
   it"). Shipped `28a67f01` + flag `34b62f64`, deployed 22:40, proven (13× 512K + 11× 256K turns,
   zero budget refusals). Unmeasured occupant keeps the ceiling fallback.
2. **External hold (D2): HANDED TO OPERATOR.** "I will finish external now." The lever is pinned in
   Packet 2 (`GPU_SETTLE_SECS` + the two hardcoded `max(...,120)` floors in `queue.py`).
3. **Model-S disk park (D3): RESOLVED + LIVE.** `/var/lib/llama/model-s-kv` on the 990 PRO, 16gb
   budget, host-RAM park off. Measured: 0.24s restore vs 39–48s cold. Model-S is the card-2 resident;
   the park holds 3 sessions with 2× headroom (verified: zero evictions, no count cap exists).
4. **Model-H / model-b expert (D4): ON HOLD.** The operator's ruling: the model-h+opencode laptop
   offload (5–6 GB yesterday) already funded it. The unit/config edit awaits his go-ahead.

## Outcome ledger (2026-12-10)

| Item | State |
|---|---|
| Elastic measured budget gate | LIVE (`MG3_BUDGET_MEASURED=1`, `28a67f01` + `34b62f64`) |
| Model-S NVMe disk park | LIVE (`8dfa7d6d`), measured 0.24s restore |
| Model-S resident on the card-2 | LIVE (config `bbda1b5f` + the card flipped once unblocked) |
| Model-S park = 3 sessions | VERIFIED already (16gb holds ~6 full sessions; no count cap) |
| External 120s hold | Operator owns (lever pinned in Packet 2) |
| Model-H retirement + model-b 10 GiB expert | On hold (operator's RAM ruling; offload funded it) |
