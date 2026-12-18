# core/oomguard

**Plane:** core
**Owner invariant:** A leaking mg3 Go service dies by its own memory ceiling and OOM rank, never the host (operator rule 2026-10-30, after mg3-control reached 47 GB).
**Status:** live; applied at boot by all four binaries (`core/cmd/mg3-control`, `core/cmd/mg3-execution`, `the system plane binary`, `the edge plane binary`).
**Depends on:** the Go runtime (`runtime/debug`) and `/proc/self/oom_score_adj`; nothing in mg3.
**Process shape:** library

## Charter

Each mg3 Go service gives itself two independent protections at boot: a runtime memory
ceiling (`debug.SetMemoryLimit`), so a leak becomes a fast, named process death that the
unit's `Restart=always` recovers, and a raised kernel OOM rank, so the OOM killer picks the
service before sshd, the model servers or an interactive session. The values live with the
code that owns the behaviour, so they survive unit-file regeneration and need no root.

## Sources

| Source | Disposition | Notes |
|---|---|---|
| operator rule 2026-10-30 ("the process dies, not the machine"), after mg3-control leaked to 47 GB and the host OOM'd | origin | no the original: mg3 had no per-process guard |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | Two layers, both self-applied: `SetLimit` (runtime ceiling) and `SetScore` (OOM rank) | either alone leaves a gap: the ceiling misses non-heap growth, the rank alone still lets the host thrash first |
| D2 | Failure to apply is reported on stderr and never fatal (`oomguard.go` `Apply`) | deliberate, not a silent default: protection must not be able to stop a service from booting; the unit's `Restart=` and the host's other defences remain, and the stderr line lands in the unit journal |
| D3 | `SetScore` validates `[-1000, 1000]` itself instead of relying on the kernel clamp | a misconfigured service fails to protect itself loudly, never ranks somewhere unexpected |
| D4 | Each binary passes its own ceiling and rank at its `main` (control 3 GiB/600, execution 1536 MiB/300, system 1 GiB/300, edge 1 GiB/600) | the values are composition; this package owns the mechanism, the binary owns its numbers |
| D5 | Models never run as children of `mg3-execution`; its ceiling stays a leak guard (operator ruling 2026-11-03) | a model's memory is its own unit's, so the ceiling never has to fit a model |

## Target interface

- `SetLimit(limitBytes int64) int64` — installs the runtime ceiling; non-positive = unlimited.
- `SetScore(score int) error` — writes `oom_score_adj`; refuses out-of-range by name.
- `Apply(limitBytes int64, oomScoreAdjust int)` — both, errors to stderr (D2).

## Non-goals

- Unit-level `MemoryMax=`/cgroup limits: `installer/` renders units.
- Host memory admission for models: `core/control/arbiter` (host-RAM exclusion) and the
  execution start ticket.

## Acceptance

- `go test ./core/oomguard/` green, including the out-of-range refusal and the write to a
  test-redirected `oom_score_adj`.
- Each binary's `main` calls `Apply` before serving (`grep -n oomguard.Apply {core,system,edge}/cmd/*/main.go`
  shows four).

## Provenance

Origin: operator rule 2026-10-30 after the mg3-control leak. D2 records the fallback the code
comment states. D5 is the 2026-11-03 ruling "models are units".
