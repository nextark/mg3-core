# TODO — core/config

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Done
- [x] P0 root lane knobs (2026-12-14, operator-named core work; INV-queue-3 as amended,
      INV-arbiter-14): `queue.band_wait_secs` gains the OPTIONAL key "0" (the root lane's
      window, absent = 0 = never due; `[6]int` table, `Registry.BandWaits()`), and
      `queue.root_lane_personas` (the allowlist of personas whose requests may DECLARE
      priority 0; absent = nobody, the lane is closed) read through
      `Registry.IsRootLanePersona`/`RootLanePersonas` (INV-config-6) +
      `queueknob_rootlane_test.go` (bandwait "0" absent/declared/out-of-range/required-keys;
      allowlist absent/declared/bad-shape). Per-card arbiter bound `root_lane_hold_secs`
      (default 180 s) read through `Card.RootLaneHoldSecs` -> `arbiter cardRootLaneHold`.
- [x] CORE_REQUESTS 2026-12-12 row 70 (launch re-queue knob): `queue.launch_retry_limit`
      (default 3, range 1..100) read through `Registry.LaunchRetryLimit()` (INV-config-6) +
      `queueknob_launchretry_test.go` (default / declared / out-of-range fails by name). INV-queue-30.
- [x] CORE_REQUESTS 2026-12-12 row 69 (per-model readiness ceiling): `config/models.json`
      `ready_wait_secs` read through `Model.ReadyWaitSecs()` (INV-config-6) + validation
      (reject negative by name) + `models_readywait_test.go` (default 0 / declared 300 /
      negative fails / the live `card-2-model-s-model-q4`==300 pin). Commit the readiness-ceiling commit.

## Open
- [ ] Activate the committed External model map in an authorized restart
      window and verify an actual request can use the card-2 Model-S fallback.
      The 2026-12-12 restart loaded the previous map. The committed file
      was restored and the second restart was cancelled at operator request.
- [ ] C6 Per-persona quarantine for the last-good boot (INV-config-16).
      A bad persona still holds back every other edit in the same set until it is fixed;
      `LoadOrLastGood` (`lastgood.go`) keeps or drops the whole set.
      **Acceptance:** one malformed persona leaves the other personas' edits live and is named
      in healthz `config_error`; a test in `core/config/` proves it.
      **Owns:** `core/config/lastgood.go`, `core/config/personas.go`.

## Deferred / open
- [ ]  `core/config/registry.go:206,220` W9: `NamedModel` walks every remote slot's
      `profiles` map and `CardByBDF` walks every card's BDF fields (63 ns, measured) — the
      no-hit path is a full registry scan per lookup. No production caller today
      (contract tests only; the wire carries `named_model` opaque since the 2026-10-28
      membership-gate removal), so record, not fix. Fix when a caller appears: precompute
      a `namedModelNames` / BDF index once at Load (the registry is invariant after Load —
      the same owner as the  stored enumerations). **Acceptance:** a counting pin of one
      no-hit `NamedModel`/`CardByBDF` (0 allocs, O(1) membership), byte-identical hits.
- [ ]  `core/config/load.go:72-93` W10: `Load` re-derives the `host` and `render` top-level
      blocks from the same raw bytes `parseFile` already parsed into a `map[string]RawMessage`
      — `topLevelBlock` re-unmarshals the whole file (twice, both blocks, per file × 3 files)
      just to re-fetch keys parseFile saw. Boot-only (Load runs once per start, ~ms on the
      17-model / 71-persona registry, measured), so a record, not a fix; fix folds into the
      parseFile contract (it returns the two blocks it already split) with the same
      whichever-file-carries-it adoption rule. **Acceptance:** `Load` on the deployed
      registry measured one parse per file (an alloc-count or a parse-call pin), every
      load-time refusal message unchanged.
- [?] C2 A tuned instruction for the persona-p and `prompt-*` rewrite lanes (operator 2026-11-02, parked by him).
      All six are raw lanes with an empty system prompt on purpose ("the caller supplies its
      instruction"); none is tuned for prompt rewriting. Options: a external-side instruction, or
      a `converse/turn`-owned lane prompt applied at admission for a raw lane. A new persona
      field, if any, gets its one reader here. Owner: operator. Expiry: his ruling.
