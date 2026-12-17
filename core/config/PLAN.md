# core/config

**Plane:** core
**Owner invariant:** All physical and routing identity is versioned data in config/, validated at load, never compiled into code.
**Status:** live; loaded by `mg3-control` and `mg3-execution` at boot and by `installer/validate` at install.
**Depends on:** the registry files `config/{models,cards,personas,launchers}.json` (plus `config/llm/*` launch env), `docs/contracts/config-registry.md`; mirrored by `shared/spec/config-registry.json` and `shared/py/contract/config.py`.
**Process shape:** library

A persona can declare `max_concurrent_jobs_by_model` with positive limits keyed
by registered model ID. Missing keys add no persona limit. The queue owns
enforcement across entries that serve the same model.

## Charter

The registry reader and validator. `Load(dir)` parses the versioned registry files into
one `Registry` and refuses, by name, anything unknown, malformed or pre-rename (e.g. a
`roles.json`, a `cold_start_grace_secs` key). Models, cards, personas, priorities, remote
slots and the queue/execution knob blocks change by editing data, never code. Every field
has exactly one named reader (INV-config-6); scheduler code names personas and
capabilities only, never a model name or card number (INV-config-5). It decides nothing
at run time: the queue, arbiter and execution read their facts from here.

## Sources

| Source | Disposition | Notes |
|---|---|---|
| `docs/contracts/config-registry.md` (INV-config-1..15, 7 and 11 deleted) | spec | the contract this package implements |
| `an internal design note` §7 (reconfig-not-recode), §4.3/§4.4 (install-time validation) | design | the origin of the registry split |
| the original `the pre-rewrite source` `backend/gpu_arbiter/core/gpu_arbiter/card_config.py`, the old roles/persona config, `queue/_remote_profile_control.py` | REWRITE-GO | card identities, persona routing and remote-profile facts became data |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | The registry file set is `models.json` · `cards.json` · `personas.json` (+ `launchers.json`); `roles.json` is refused by name | DOMAIN_DECISIONS O11; the pre-rename shape must fail, not half-load |
| D2 | One concept, the PERSONA; capabilities and personas are the only names scheduler code may use | INV-config-5; operator 2026-10-25 retired the older concept name |
| D3 | Every field has one named reader; an absent knob reads its documented default, a present malformed one refuses the load | INV-config-6/15: a wrong value never silently zeroes a grace |
| D4 | Remote profiles carry pinned whole-file digests | INV-config-14 (device-b port, 2026-10-28) |
| D5 | The hop/feed reliability knobs stay delegated to `shared/py/wire/registry.json` | contract "Delegated registries"; one loader per language (`hop_budgets`, `poll_tolerance`, `feed_budget` have no Go or `config/` reader) |
| D6 | A persona chain entry may pin `card@model`; load refuses a local pin outside the card's serve set | operator 2026-11-11, "q5 lets keep it to coding" |

External LLM routing follows the persona chain in the registry. The card-1
Model-Q4 primary and card-2 Model-S fallback apply to both text and vision.

## Target interface

- `Load(dir string) (*Registry, error)` — the one entry point; errors are typed and name
  the file, entry and field.
- `Registry` readers: personas, cards, models, slots/profiles, unit specs
  (`ParseManagedUnits`; the child `launch` spec and `cards.resident_unit` are retired and refused by name), the queue and execution knob readers
  (`queueknobs.go`, `executionknobs.go`), `ModelForPersonaOn`, `NamedModel`,
  `LauncherProfileNames`, `Model.HostRAMBytes()` and `Registry.HostRAMReserveBytes()` (INV-arbiter-13 host-RAM ledger inputs, `hostram.go`), `Model.HoldsCards()`/`Holds()` (`holds_cards`, validated after the units parse), `ArbiterBounds.ManagedIdleFlip()` (the one reader and default, 30 s, of `managed_idle_flip_secs`).
- `LoadOrLastGood(dir, root)` and `SaveLastGood(dir, root)` (`lastgood.go`, INV-config-16): both mains boot from the last-good copy when the live config fails to load; control publishes after composition, execution only reads; healthz carries `config_error`.
- `ReservedFileKey(k string) bool` — the one owner of a registry file's non-entry top-level keys
  (wrappers, `queue`/`subjects`/`slots`/`execution`, `_`-metadata); `parseFile` and every
  consumer enumerating deployed entry ids read it, never a mirror.
- `ValidateEnv`, `CheckAPIKeyFile`, `ReadAPIKey` — install-time checks used by `installer/validate`.

## Non-goals

- What runs next, who holds a card, how a model starts: `core/control/queue`,
  `core/control/arbiter`, `core/execution`.
- The Device-A launcher argv semantics: `host supervision` (INV-system-5); this package reads only
  the profile name set.
- Writing the registry: operators and packets edit `config/` by commit.

## Acceptance

- `go test ./core/config/ ./tests/contracts/` (the `config_*` suites) green.
- The deployed `config/` loads clean through `installer/validate`; an unknown key, a
  pre-rename spelling or a duplicated port refuses with its name.

## Provenance

From `docs/contracts/config-registry.md`, `core/config/doc.go` and the operator rulings cited in
the decisions. The registry and its `shared/spec` mirror can drift; `tests/contracts/config_*`
and `shared/py/contract/config.py` are the cross-checks.
