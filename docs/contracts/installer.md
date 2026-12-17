# Contract: Installer (`mg3-core`)

## Purpose

`installer/` is the kernel's one install path and service-control surface. It
renders the two kernel processes — `mg3-control` (gateway + queue + arbiter) and
`mg3-execution` (slot actors + model lifecycle) — as systemd units from one unit
table, places them, and controls them through a fixed, permissioned action set.
It is a pure filesystem + validation tool: it never runs `systemctl`, never
touches a live host outside its `--root`, and never generates sudoers, ACLs,
credentials or model registrations — those are the deployment's concern.

The kernel ships the units, the `mgctl` helper and the enable roster. Wiring the
sudoers profile that grants `mgctl`, provisioning the runtime credentials, and
running the root step are the deployment's.

## Layout

| Path | Owns |
|---|---|
| `units/` | the unit table model (`manifest.json`), the site declarations (`site.toml`), the strict TOML subset, and the table/site validation |
| `render/` | the one renderer: unit table + skeletons → systemd unit text |
| `mg3-install/` | the install path: `render`, `install`, `verify`, `uninstall` |
| `mgctl/` | the service-control entrypoint: `status\|start\|stop\|restart` + `drain status\|release` |
| `units/skeletons/` | the one place a unit file is written (`mg3-control.service`, `mg3-execution.service`) |
| `site.toml` | this host's declarations: the site root, the run root, the runtime-state kinds, the external deps |

## Invariants

- **INV-installer-1 — idempotent.** Install writes a file only when the bytes
  differ, so a second install is a literal no-op. `verify` audits the result
  read-only (staged and installed units byte-identical to a fresh render).
- **INV-installer-2 — one table, one renderer.** Every installed unit is
  rendered from a row of `units/manifest.json` and from no other source. The
  kernel table carries exactly the two kernel service rows. There is no second
  installer and no `systemd/` symlink farm.
- **INV-installer-3 — validate before writing.** The table, the site and the
  unit binaries validate together before anything is written; a gap fails the
  install with the exact gap named, never a partial install.
- **INV-installer-4 — models are data.** The installer registers no models. A
  model is registry data (`models.json`) validated by `core/config` at boot,
  never a unit edit and never an installer verb.
- **INV-installer-5 — fixed service-control set.** `mgctl` exposes exactly
  `status|start|stop|restart` over the enumerated service rows, plus the
  unitless `drain status|release` (the operator's queue-hold read and release
  over the local gateway). No composite verbs. Install/uninstall/verify/render
  belong to `mg3-install` and are refused by `mgctl` by name.
- **INV-installer-6 — two phases, root is administration only.** The
  unprivileged phase (`mg3-install install --root DIR`) renders and stages; it
  never runs `systemctl`. The one root step (run once by the operator) copies
  the staged units to `/etc/systemd/system`, the `mgctl` helper to
  `/usr/local/libexec`, creates the declared site paths, installs the run root's
  `tmpfiles.d` declaration, then daemon-reloads and enables the roster.
- **INV-installer-7 — nothing outside the target root.** Every host path
  `mg3-install` touches resolves under its `--root`, so a scratch DESTDIR run
  cannot touch the live host. A target under `/etc` is refused by name.

## What the installer does NOT do

It generates no sudoers profile, no ACLs, no credential files and no tmpfiles
beyond the run root's; it registers no models; it runs no `deploy` orchestration
and no device-pack install. A deployment that needs those supplies them beside
the kernel: the sudoers profile that grants `mgctl`, the runtime credentials the
two processes read at boot, and any services it runs alongside the kernel (each
declared in `site.toml` as an `[[external]]` dep, health-probed, never owned).

## The unit table

`units/manifest.json` is data, not code. Each row names a unit, what renders it
(`installer/render`), who owns it (`core/control`, `core/execution`), its
restart policy, and any external deps it needs declared. `units.Validate` fails
naming the row on a duplicate, an unknown owner, a second renderer, a bad
restart policy, an undeclared external dep or a site gap. The `provisioned`
registry names every ExecStart target a rendered unit names; a gap names a dead
row or an unresolvable binary.

## The site declarations

`site.toml` declares this host's runtime-state locations and external deps. It
declares; it never installs or extracts anything. The kernel requires the
`state` and `models` runtime-state kinds (what the two processes read at boot);
a deployment adds its own kinds. External deps are declared, never owned: the
installer health-probes them and renders `Wants` (never `Requires`) ordering
into the units that name them, so their absence never fails a unit's
installation.

## Wire / state

The installer speaks no wire protocol. Its outputs are unit text (rendered),
the enable roster, the declared site-path inventory, the run root's `tmpfiles.d`
declaration, and the staged `mgctl` helper. Its inputs are the unit table, the
site declarations and the skeletons — all compiled in, so a deployed installer
renders exactly what it was built against.
