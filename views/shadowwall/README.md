# views/shadowwall — the glance wall

A wall-mounted display, read at a glance from about 3 m: host vitals, the GPU
rail, the queue, incidents, events, sessions and the desk/field panes. It is
**display-only** — it never converses, decides or takes input; a failing source
goes stale and dims its pane, it never blanks the wall.

**This module is OPTIONAL and DISABLED by default.** The kernel (mg3-core) has
no dependency on it: nothing in `core/`, `config/` or `installer/` references
it, and no unit is shipped for it. It builds as part of `./views/...` and is
excluded from the shipped tree unless you explicitly run it.

## Running it

```
go run ./views/shadowwall/cmd/mg3-shadowwall --config views/shadowwall/config --backend gpu
```

- `--config <dir>` — config directory (`theme.json` + `layout.json`). The
  package's own `views/shadowwall/config` is the default.
- `--backend gpu|software|memory` — render backend. `gpu` needs EGL/GBM/GLES2
  and a DRM card (`--drm-card`); `software` draws to a framebuffer
  (`--fb-dev`); `memory` renders to an in-memory canvas (no display needed).
- `--mock` — demo feeder: synthetic data for every schema domain, clearly
  marked as demo. `--mock-variant healthy|stale|alert|offline` picks the demo
  state (healthy ticks with drifting values; stale publishes once and ages;
  alert raises incidents; offline holds no model active — the dark-hero state).
  The mock still demonstrates every pane state: running/grace/waiting rows,
  answering/queued/listening sessions, stale feeds, alerts, offline slots,
  render steps, and an absent remote slot.
- `--png <path>` — dump the final frame to a PNG (memory/software backends).
- `--frames N` — stop after N frames (0 = run until SIGTERM).
- `--shot-seconds <list>` / `--shot-prefix <p>` — timed PNG evidence frames.
- `--analyze` — render every page from mock data, print the composition census,
  exit.
- `--probe-once` — run every live collector once and print what each domain
  read.

## Sources

The wall reads only public read routes and feeds; it never writes:

- the gateway's read routes (`/v1/queue/rows`, `/api/gpu/status`, `/v1/queue`,
  `/v1/queue/metrics`, `/v1/queue/drain`) at `127.0.0.1:9090`;
- host probes (`journalctl -k`, `systemctl show`, `/proc`), the sentinel
  incidents door, the roster status file, and the site feeds under
  `/var/lib/mg3/feeds`.

A source that fails goes stale (its pane dims and is named in the events feed);
it never blanks the wall.

## Deployment (documentation only)

No systemd unit is shipped in mg3-core. On a deployment that wants the wall as
a service, render the unit yourself from the package's own docs
(`docs/DESIGN.md`, `PLAN.md`): one long-running `mg3-shadowwall` process on the
console VT, plus (optionally) a user-unit roster publisher that writes the
sanitized session status file. The wall takes no lease, holds no queue row and
opens no listener.

## Layout

- `cmd/mg3-shadowwall` — the binary: flags, wiring, mock feeder, scene assembly.
- `internal/config` — theme + layout validation and defaults.
- `internal/probe/*` — one collector per source (gateway, GPU, host, journal,
  sentinel, roster, desk, field, web, sites, feeds), each on its own interval.
- `internal/probe/adapt` — collectors projected onto the wall's state schema.
- `internal/state` — the snapshot schema and the store.
- `internal/render` — the frame renderer (GPU/software/memory backends) and the
  pane library under `internal/render/pane`.
- `config/` — `theme.json` + `layout.json` (the shipped look and pane grid).
- `docs/` — `DESIGN.md` (the look contract) and `PLAN.md` (the module plan).