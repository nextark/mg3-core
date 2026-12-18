# mg3-core

The scheduling and lease kernel for a small pool of exclusive, switchable
physical GPUs. mg3-core decides, for every request, one of three things: **run
now** (the request takes the card's lease and executes), **hold** (a bounded
grace ends the hold), or **refuse** (a named refusal, never a silent drop). It
ships the gateway, queue, arbiter, execution plane, control-wire protocol,
contracts, and conformance tests — and nothing deployment-specific.

This is public-benefit work: a kernel other people can run, fork, self-host, and
improve. It claims no corporate status. It is licensed under the Apache License
2.0 (see `LICENSE` and `NOTICE`).

The code replicates freely; the project is stewarded. Use it for good —
commercial use is by agreement with us, as a published policy, not as a clause
in the license.

## What ships

- `core/` — the Go kernel: `control/gateway` (the single ingress),
  `control/queue`, `control/arbiter`, `execution` (plane, lifecycle, slot),
  `config` (the registry loader), `wire` (the control↔execution protocol),
  `oomguard`, and the `cmd/mg3-control` + `cmd/mg3-execution` binaries.
- `installer/` — the one install path and service-control surface: the unit
  table model (`units`), the unit renderer (`render`), `mg3-install` (render +
  place the units, never `systemctl`), and `mgctl` (the permissioned
  `status|start|stop|restart` + `drain` set). It ships generic unit skeletons
  for the two kernel processes and an example `site.toml`; it generates no
  sudoers, ACLs or credentials and registers no models — those are the
  deployment's concern.
- `shared/spec/` — wire JSON schemas and conformance samples.
- `example-registry/` — a complete, generic, runnable registry (models, cards,
  personas, launchers) with placeholder identities.
- `docs/contracts/` — the per-plane contracts (gateway, queue, arbiter,
  execution, config-registry, installer).
- `docs/design/` — the scheduling design (GRACE, SCHEDULING, P1_TURN_MODEL).
- `docs/PUBLIC_SEAMS.md` — the reference for wiring a deployment to the kernel.

Everything deployment-specific — a deployment's models, cards, personas,
devices, and hosts — enters through a **seam** (see `docs/PUBLIC_SEAMS.md`). The
kernel never names them; it reads them from the registry and calls the seams the
deployment injects.

## Quick start

The kernel builds and its full test suite runs against the example registry,
with no deployment config required:

```
go build ./...
go test ./...
```

To see the kernel compose against the example registry without connecting or
spawning anything, provision a state dir with the runtime credentials and dry-run:

```
STATE=$(mktemp -d)
echo "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')" > "$STATE/gateway-credential"
echo "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')" > "$STATE/wake-token"
go run ./core/cmd/mg3-execution --config-dir ./example-registry --state-dir "$STATE" --dry-run
rm -rf "$STATE"
```

This prints the configured local runners and their endpoint ports and exits 0.
The runtime credentials are deployment state (the gateway bearer credential and
the wake token); a dry-run resolves them and fails by name when they are absent.

## Wiring a deployment

A deployment wires the kernel by supplying the seams documented in
`docs/PUBLIC_SEAMS.md`:

1. **A registry** (S1) — `models.json` / `cards.json` / `personas.json` /
   `launchers.json`, validated by `core/config`. Start from `example-registry/`.
2. **Device adapters** (S2) — a `ControlChannelFor` factory for every profiled
   remote entry it wants to switch. The kernel ships no device pack.
3. **External-holder bounds** (S3) — `external_boundary_grace_secs` per card.
4. **The event stream** (S4) — for its own consumers, if any.
5. **Model runtimes** (S5) — `unit` specs for local models, remote slots for the
   rest.

## Run it as a service

The kernel is two long-lived processes: `mg3-control` (gateway + queue +
arbiter) and `mg3-execution` (slot actors + model lifecycle). The `installer/`
directory renders them as systemd units and controls them, so you can run the
kernel as supervised services instead of foreground binaries.

Build the binaries and the installer tools:

```
go build -o bin/mg3-control ./core/cmd/mg3-control
go build -o bin/mg3-execution ./core/cmd/mg3-execution
go build -o bin/mg3-install ./installer/mg3-install
go build -o bin/mgctl ./installer/mgctl
```

Start from the shipped example registry and site declarations, and edit the
placeholders (`User=`, the `the kernel tree` paths, the runtime-state paths) to your
own host:

```
cp -r example-registry config          # your registry (models/cards/personas)
# edit installer/site.toml: [site].root, runtime_state.state/.models, [[external]]
# edit installer/units/skeletons/*.service: User=/Group=, EnvironmentFile, memory bounds
```

Render the units and stage them (this writes only under the target root and
never runs `systemctl`):

```
./bin/mg3-install install --root /            # stages units + mgctl + enable roster under the kernel tree/dist
./bin/mg3-install render --out ./rendered     # or just render, to inspect the unit text
```

The install path is deliberately half of a two-phase install: the unprivileged
phase renders and stages; **the one root step** (run once, by you) copies the
staged units to `/etc/systemd/system`, the `mgctl` helper to
`/usr/local/libexec`, creates the declared site paths, installs the run root's
`tmpfiles.d` declaration, then `systemctl daemon-reload && systemctl enable --now
mg3-control.service mg3-execution.service`. The kernel ships the units and the
helper; wiring the sudoers profile that grants `mgctl` and provisioning the
runtime credentials is yours.

Once installed, `mgctl` is the one service-control entrypoint — a fixed,
permissioned set and nothing else:

```
mgctl status                     # read the whole permissioned set (+ any standing queue hold)
mgctl restart mg3-control.service
mgctl drain status               # is a queue hold standing, and what ends it
mgctl drain release              # clear a standing hold (the operator's release)
```

`mg3-install verify` audits the whole install read-only (staged and installed
units byte-identical to a fresh render); `mg3-install uninstall` removes exactly
what the install placed. See `docs/contracts/installer.md` for the full
contract.

## Contributing

Public issues and pull requests are welcome. Review stays on the kernel's own
contracts; no private-deployment context is ever required to accept a
contribution. A change that alters behavior, a contract, or the tree shape
updates the owning contract and the changelog in the same change.

## License

Apache License 2.0. See `LICENSE` for the full text and `NOTICE` for attribution.