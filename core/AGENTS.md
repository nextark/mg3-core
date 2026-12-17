# core/ — FINISHED AND LOCKED

This file adds the lock to the root `AGENTS.md` for everything named below.
Read the root file first.

## Why

The operator, 2026-11-17: "I need the core system FINISHED and ON LOCK because I
cannot have my local coder working on the core it itself is running on and
breaking itself ... I need that core COMPLETED and in its own subfolder and
documentation (agents.md) forbidding it to make changes to any of that stuff."
The local coder runs on this core. On 2026-11-17 a coder session restarted a
plane and ran a worker on its own card, and stalled itself.

## If you are working in core/, read (one hop)

Every source file has a shadow at `docs/shadows/<path>.shadow.md` (generated
from the file's own content: purpose, structure, signatures, imports, strings,
side-effecting calls; gated by `tools/shadow_check.py`, kept current by
`tools/gen_shadows.py`). Read the shadow first; read the source only where the
shadow says the file is the authority (behaviour at a call site). A session
must never re-investigate for ~45 minutes what a previous session established.

| Working on | Read |
|---|---|
| **grace / holds / "what happens when the card is busy"** (the core's one job: who gets a scarce card, when, and what happens to everything else) | `docs/GRACE.md` — the named home of every grace, hold and busy-state |
| queue, scheduling, holds, bands, P1 turns | `core/control/queue/PLAN.md`, `docs/SCHEDULING.md`, `docs/P1_TURN_MODEL.md`, `docs/GRACE.md`, `docs/contracts/queue.md` |
| arbiter, leases, card demand, flip | `core/control/arbiter/PLAN.md`, `docs/contracts/arbiter.md`, `docs/GRACE.md` |
| gateway, admission, HTTP surface | `core/control/gateway/PLAN.md`, `docs/contracts/gateway.md` |
| execution plane, backends, readiness, drain | `core/execution/PLAN.md`, `docs/contracts/execution.md` |
| wire (D15 transport vocabulary) | `core/wire/PLAN.md`, `docs/contracts/gateway.md` |
| config registry code (`core/config/`) | `core/config/PLAN.md`, `docs/contracts/config-registry.md` |
| registry DATA (`config/*.json`: models, cards, personas, slots, render) | `core/config/PLAN.md` (the readers), `docs/contracts/config-registry.md` |
| oomguard | `core/oomguard/PLAN.md` |
| the binaries (`core/cmd/`) | composition only — the owning package's `PLAN.md` |

The one hard-limits block is `docs/HARD_LIMITS.md`; a brief points there and
never copies it.

## The locked paths

The list is written once, here, and the pre-commit hook and
`tests/test_core_lock.py` read it:

```locked-paths
core/
config/
installer/
shared/
bin/
tests/contracts/
docs/contracts/
.githooks/
go.mod
go.sum
```

## The rule

No agent and no coder session may edit a locked path, restart `mg3-control` or
`mg3-execution`, run `mgctl deploy`, or change `config/` (the registry data the
core owns). The one exception is a session the operator names for core work in
that session's own brief; it sets `MG3_CORE_UNLOCK=<reason>` for its commits.

## Undo

A session that changes the core — a commit to a locked path, a restart of
`mg3-control`/`mg3-execution`, a deploy — gives the operator the exact undo
**before** it acts and again in its report, as `mg3-revert` lines
(`installer/emergency/mg3-revert`, an alias in his shell; `mg3-revert help` is
its manual):

- **the one-word undo:** bare `mg3-revert` (or `mg3-revert last`) RESTORES the
  last-known-good MG3 — it rolls both plane binaries back to the newest pair
  whose store schemas the live stores allow, reverting any `config/` commits
  that drifted past that pair's binary, then restarts both planes and verifies.
  It shows the whole plan and asks `[y/N]` first (`-y` skips the question). This
  is the operator's emergency undo when a change breaks MG3 and he cannot fix it
  himself;
- each commit: `mg3-revert commit <sha>`; commits that build on each other go
  on one line, newest first;
- a deploy: `mg3-revert bin <sha>`, the rollback pair the deploy printed, with
  the answer of `mg3-revert check <sha>` read after the deploy: a pair is an
  undo only while it starts on the live config and reads the live stores;
- what can be undone now (the listing): `mg3-revert status`;
- a restart alone: which unit, and its state after.

Prove a line before handing it over: `mg3-revert commit -n <sha>` shows what it
would do and changes nothing. What `mg3-revert` cannot undo is named as such,
with its manual undo, before the change is made:

- a store schema step (`core/control/store-schemas.txt`, one line per store,
  moved in the same commit as the code): one way. Say so, say that the undo is
  a fix forward, and copy the store before the first start on the new schema;
- a config key an older binary does not read: undo the `config/` commit first;
- a root-installed unit file, `/usr/local/libexec/mg3-mgctl`, the Python venv.

`tests/test_mg3_revert.py` holds the script to this section.

Everything a subproject needs from the core is requested as a row in
`docs/CORE_REQUESTS.md` (date, subproject, what, core-owned file, why with
evidence, acceptance command, state). The operator's core session answers it.

## Not locked

Reading anything. Running tests. Everything under `converse/`, `flame/`,
`system/` and `edge/` that is not in the list above. New imports of core
packages from outside `core/` are held by `tests/contracts/coreimport`.

## Enforcement

`.githooks/pre-commit` refuses a commit that stages a locked path unless
`MG3_CORE_UNLOCK` is set to a reason. The operator's session enables it once per
clone: `git config core.hooksPath .githooks`. It is a stop for an agent that
forgets, not a security boundary.
