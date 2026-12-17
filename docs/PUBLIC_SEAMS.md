# Public seams — the surface a deployment implements against

This is the reference for anyone wiring a deployment to the mg3 kernel. The
kernel schedules and leases physical GPUs; it does not know *which* models,
cards, personas, or devices a given deployment runs. Everything deployment-specific
enters through a **seam**: a published interface or a registry shape the kernel
reads and the deployment supplies. The kernel never names a deployment's devices,
models, or hosts — it reads them from the registry and calls the seams the
deployment injects.

Five seams are published. Two are Go interfaces the kernel calls (S1 registry,
S2 device-runtime adapter); two are mechanisms the kernel drives from registry
data (S3 external-holder grace, S4 event sink); one is registry data, not an
interface (S5 model adapter). Each section gives what it owns, the wire or type
shape, a runnable example, and the fail-closed rule.

The kernel's own discipline applies to every seam: **an unwired seam fails by
name, never fakes success.** A composition missing a required seam answers a
named refusal (HTTP 503 `*_seam_unwired` on the gateway door, a named error at
composition), not a silent default.

---

## S1 — registry provider

**What it owns.** The registry is the deployment's physical and routing identity:
which models exist (artifact facts, host-RAM class, local unit specs), which
cards exist (GPU identity, VRAM floors, resident lanes, arbiter bounds), which
personas exist (capability → model/card-chain/priority), and which remote slots
exist (devices the kernel does not run locally). Code references personas and
capabilities only, never model names or card numbers.

**Kernel side.** `core/config` loads and validates the registry:

- `config.Load(dir)` — reads `models.json`, `cards.json`, `personas.json` (and
  optional `launchers.json`) from `dir`, validates them against the frozen
  schema, returns the `*Registry`. Every failure names the exact gap.
- `config.LoadOrLastGood(dir, root)` — boots on the last-good snapshot when the
  live config fails to load (a broken live config never takes the plane down).

**Registry shape.** Four JSON files. The example registry under `example-registry/`
is a complete, generic, runnable reference:

- `models.json` — `{ "<model-key>": { path, quantization, context, kv_type,
  mtp, vision, size_bytes, host_ram_exclusion, host_ram_bytes?, unit? } }`. A
  model with a `unit` is a local runtime mg3 starts; a model without one is
  served elsewhere (a remote slot) and never started here.
- `cards.json` — `{ "card-<uuid>": { uuid, bdf, vram_floor_mb, resident_lane,
  resident_model_key, swappable_model_keys?, flip_hold_secs, ... }, "host": {...},
  "queue": {...}, "render": {...}, "slots": { "remote-<name>": {...} } }`.
- `personas.json` — `{ "<persona>": { capabilities, model, card_chain,
  card_chain pins?, sampling?, priority } }`.
- `launchers.json` — the remote-device launcher profile name set (identity keys
  only; the kernel reads names, never interprets argv).

**Schemas.** `shared/spec/card.json`, `model.json`, `role.json` carry the wire
schemas for the card/model/role bodies. The registry files themselves are
validated by `core/config`'s loader against the frozen contract
(`docs/contracts/config-registry.md`).

**Runnable example.** Point the plane at the example registry:

```
mg3-execution --config-dir ./example-registry --dry-run
```

prints the configured local runners and exits 0 without connecting.

**Fail-closed.** A registry that fails validation is refused by name at load;
the plane boots on the last-good snapshot or refuses to start. There is no
silent default registry.

---

## S2 — device-runtime adapter

**What it owns.** A *device-runtime adapter* is the control channel of a remote
device the kernel does not run locally: its start/stop/status/select verbs and
its physical-identity status body. The kernel ships **no device pack**. A
deployment injects its adapters through a factory; the kernel calls the factory
and drives whatever `DeviceControl` it returns.

**Kernel side.** `core/execution/device` publishes the seam:

```go
// The narrow seam the switch transaction flips through.
type SwitchControl interface {
    Status(ctx context.Context) (Status, error)
    Select(ctx context.Context, profile string) (TransitionResult, error)
}

// The full channel the recovery paths compose around.
type DeviceControl interface {
    SwitchControl
    Start(ctx context.Context) (TransitionResult, error)
    Stop(ctx context.Context) (TransitionResult, error)
}

// The composition seam: for one registry entry, return its control channel,
// or nil when the entry has no device control.
type ControlChannelFor func(entry string) (DeviceControl, error)
```

The wire types (`Status`, `TransitionResult`, `SaveReceipt`, `RestoreReceipt`,
`Lifecycle`, `ErrorBody`) are field-identical to what a device pack's client
returns, so a pack satisfies the interfaces **structurally** without importing
the kernel's internals.

**Control-wire protocol.** The kernel also publishes the host side of the control
wire (`device.Client` over a `device.Channel`): one typed request line per
session (`GET /status`, `POST /control/select/<name>`), one HTTP/1.1 response
with a strict `Content-Length` and a strict JSON body. Every body is strictly
decoded (unknown fields refused), so a device that drifts from the contract is
caught at the boundary. A device pack supplies only its **transport** (how a
request line reaches the device); it never re-declares the wire types.

**Gateway route family.** Registered remote slots get a lifecycle route family
keyed by the registry slot (the wake route's precedent):

```
POST /v1/runtime/{slot}/wake
POST /v1/runtime/{slot}/start
POST /v1/runtime/{slot}/stop
POST /v1/runtime/{slot}/status
```

`{slot}` resolves to the registry key `remote-<name>` (e.g. `/v1/runtime/device-a/stop`
resolves `remote-device-a`). One family serves every registered device; the
kernel names no particular device.

**Injecting adapters.** The composition calls the factory the deployment supplies
(`plane.Options.SwitchControlFor`). The kernel's reference factory
(`deviceControlChannelFor` in `core/cmd/mg3-execution/main.go`) returns nil for
every entry — the kernel ships no device pack, so a deployment **must** supply
its own factory for any profiled remote entry it wants to switch. A factory that
returns nil for a profiled entry fails the composition by name (never a silent
no-switcher).

**Fail-closed.** An unwired or refusing seam answers 503 `stop_seam_unwired` /
`start_seam_unwired` / `wake_seam_unwired`, never a fake success. A profiled
remote entry with no control channel fails composition by name.

---

## S3 — external-holder grace

**What it owns.** A card can be held by an **external** process — one that is not
a managed mg3 job (a render worker, a research runtime, an out-of-band consumer).
The kernel must not starve managed work behind an external holder, but also must
not yank the card out from under one mid-window. The external-holder grace is the
bounded wait at a managed boundary before an equal-priority external claim takes
the card.

**Kernel side.** The arbiter drives this from registry data, not a separate
interface:

- Per-card bound: `cards.json` card entry → `external_boundary_grace_secs`
  (read through `CardArbiterBounds.ExternalBoundaryGraceSecs`).
- Default: `defaultExternalBoundaryGrace` (120s) when a card declares none.
- Decision: `cardExternalBoundaryGrace(card)` in `core/control/arbiter/helpers.go`;
  the release-side rule emits `release=external_boundary_grace`
  (`core/control/arbiter/decision.go`).

**Registry shape.** Set the grace per card in `cards.json`:

```json
"card-<uuid>": {
  "...": "...",
  "external_boundary_grace_secs": 60
}
```

**Fail-closed.** The grace is a bounded wait, never a lockout: after the window
the equal-priority external claim is admitted; before it, managed work of equal
or higher rank holds the card. An unconfigured card reads the documented default,
never an unbounded hold.

---

## S4 — event sink (control ↔ execution disclosure)

**What it owns.** The control plane and the execution plane are separate
processes. The kernel discloses lifecycle events across the one control↔execution
channel (the D15 stream): runtime.start / runtime.stop demands, wake receipts,
and the execution plane's profile-state reports. A deployment that runs its own
consumers (dashboards, auditors, external holders) reads the same event stream.

**Kernel side.** The gateway's stream listener publishes the disclosure events
(`SendRuntimeStop` / `SendRuntimeStart` in `core/control/gateway/stream_listener.go`);
the execution plane's profile-state reports flow back over the same stream
(`profile-state` frames). The event vocabulary is typed (`wire` package):
`EventRuntimeStop`, `EventRuntimeStart`, `ProfileState`, and the lifecycle
result evidence (`runtime_stop …` / `runtime_start …` lines).

**Consuming.** A deployment's consumer connects as a stream client and reads the
same events; it never mutates device state directly. The kernel's own consumers
(the gateway route family, the arbiter) are the reference readers.

**Fail-closed.** The stream is fail-closed on the receipt side: an unwired sink
or a silent plane reads the submission receipt (`pending`), never a fake
`stopped`/`ready`. A profile-state report of another process's incarnation is
ignored (the old-incarnation guard).

---

## S5 — model adapter (registry data, not an interface)

**What it owns.** Backend-specific launch and conversation-cache behavior lives
behind one door: the registry's model rows. There is no separate model-adapter
interface in the kernel — a model's identity is its registry row, and its
runtime is whatever serves it.

**Kernel side.** `models.json` carries each model's physical facts and (for a
local runtime) its `unit` spec:

```json
"model-x": {
  "path": "/var/lib/mg3/models/model-x/model-x.gguf",
  "quantization": "Q4_K_M",
  "context": 32768,
  "kv_type": "Q8_0",
  "host_ram_exclusion": false,
  "host_ram_bytes": 4000000000,
  "unit": {
    "name": "mg3-llm-model-x.service",
    "host": "127.0.0.1",
    "port": 18080,
    "advertised": "model-x",
    "session_field": "session_id"
  }
}
```

A model **with** a `unit` is a local runtime mg3 starts and stops through the
unit-control seam (`lifecycle.UnitControl`, injected at composition — the
kernel's reference implementation drives a service-control helper; a deployment
supplies its own helper path and unit-name prefix). A model **without** a `unit`
is served elsewhere (a remote slot, S2) and never started here.

**Fail-closed.** A unit entry without a `host_ram_bytes` declaration is refused
by name (the host-RAM ledger would under-count it). A model whose runtime cannot
be resolved is refused at offer, never silently skipped.

---

## Composition summary

A deployment wires the kernel by:

1. **Supplying a registry** (S1) — `models.json` / `cards.json` /
   `personas.json` / `launchers.json`, validated by `core/config`.
2. **Injecting device adapters** (S2) — a `ControlChannelFor` factory for every
   profiled remote entry it wants to switch.
3. **Setting external-holder bounds** (S3) — `external_boundary_grace_secs` per
   card.
4. **Reading the event stream** (S4) — for its own consumers, if any.
5. **Declaring model runtimes** (S5) — `unit` specs for local models, remote
   slots for the rest.

Everything else — the gateway, queue, arbiter, execution plane, control-wire
protocol, and conformance tests — ships with the kernel and runs against the
example registry unchanged.

See `docs/contracts/` for the per-plane contracts (gateway, queue, arbiter,
execution, config-registry) and `docs/design/` for the scheduling design
(GRACE, SCHEDULING, P1_TURN_MODEL, ELASTIC_BUDGET_AND_LANE_HEALTH).