# mg3-core

**Smart GPU scheduler and queue: one machine runs coders, chat, image generation
(Comfy), LoRA adapters and more — and switching between them never flip-flops,
and no GPU sits idle.**

I built this for my own rig: limited hardware, a lot of AI workloads, and no
interest in babysitting which model sits where. It works well for me. I am not
a coder, and I don't know how to use git — so I built this, kept it working, and
open-sourced it. If you have more scheduling experience than I do, I invite you
to check it out, poke holes in it, and make it better for everyone.

Every request enters through one frontend — the gateway — and mg3-core decides,
for every request, one of three things: **run now** (the request takes the
card's lease and executes), **hold** (a bounded grace ends the hold), or
**refuse** (a named refusal, never a silent drop). It ships the gateway, queue,
arbiter, execution plane, control-wire protocol, contracts, and conformance
tests — and nothing deployment-specific.

**At a glance:** point your AI workloads at one port; mg3-core works out which
model runs on which GPU, when to start or stop it, what waits, what is held for
a follow-up, and what is politely refused — and it tells you *why* for every
decision. It never drops a request quietly.

## How it schedules

A small number of physical GPUs cannot serve an arbitrary load, so the kernel's
whole job is deciding *who gets the scarce card, when, and what happens to
everything else* — without ever dropping a request silently.

- **Priorities — adaptive, no flip-flopping, no idle time.** Scheduling is a
  pure priority ladder (1 highest … 5 lowest) with bounded aging and one
  owner's table of per-band wait windows, so a low band still drains instead of
  starving. A request's priority is declared, not guessed; there is no hidden
  job-class axis. The scheduler adapts rather than thrashes: a card is never
  torn out from under live work, a release is never silent, and the grace hold
  below means a busy pool still keeps moving instead of idling between jobs.
- **Intelligent start/stop of backend models.** Models are not all resident. The
  arbiter leases each card exclusively and the execution plane starts and stops
  the backend model a request needs **on demand**, switching the card's resident
  model when demand moves. Between jobs a **grace** holds the card briefly for
  the same conversation (so a follow-up message does not pay a cold reload), and
  work is **batched** and cooperatively yielded where that is safe. A card is
  never torn out from under live work, and a release is never silent.
- **Personas, LoRAs, and routing are data.** A *persona* binds a capability to a
  model, a card chain, sampling knobs, and a default priority. A persona can
  carry its own **LoRA** adapter, enabled per request. The kernel reads these
  from the registry; it never hard-codes a model name, a card, or an identity.
- **External consumers can join the queue.** A card may be held by an *external*
  process that is not a managed job — an image generator, a render worker, any
  consumer that owns the GPU for a window. The kernel bounds that hold with a
  per-card **external-holder grace**: it will not starve managed work behind an
  external holder, and it will not yank the card out from under one mid-window.
  External work and managed work share one queue and one set of leases.
- **Local and remote runtimes through one door.** A model with a `unit` is a
  local runtime the kernel starts and stops itself; a model without one is served
  elsewhere — a **remote slot** — and is never started locally. Remote devices
  (a console, a laptop with a GPU) are wired in through a device-adapter seam.
  Local GPUs, remote slots, and external holders all present through the same
  single ingress.
- **Fallback: a chain, not a dead end.** A persona's `card_chain` is an ordered
  list of the places its work may run — local cards first in preference order,
  then remote slots, and a cloud pay-per-use endpoint can sit last. The order is
  never reordered at runtime, and an entry can pin a specific model
  (`<target>@<model>`). When a job cannot fit where the queue offers it
  (`insufficient_vram` / `resource_mismatch`), the queue simply **walks to the
  next entry in the chain** instead of failing; any other refusal leaves the job
  queued with its claim standing, to be asked again. So "the primary GPU is busy
  or full" is a route, not an error.
- **A RAM guard, so the machine survives.** Two independent layers keep memory
  bounded. (1) Each kernel service carries its own **memory ceiling and OOM
  ranking** — "the process dies, not the machine": a leak becomes a fast, named
  process death that `Restart=always` recovers, and the kernel OOM killer picks
  the leaking service before it picks sshd, the model servers, or your session.
  (2) The arbiter keeps a **host-RAM reserve** and refuses a load that would not
  fit in it with a named `host_ram_fit need=… reserved=… available=…` — it will
  not over-commit host memory and take the whole box down with it.

## A use case

One frontend on one port serves a whole mixed estate. Behind it: several local
runtimes and models on the GPU pool, each switchable on demand; per-persona LoRA
adapters for the conversations that need them; personas routed by capability and
priority; an external image-generation process that holds a card for its render
window; a remote console and a remote laptop-with-a-GPU registered as slots; and
chat, coding, and batch traffic all entering through the same gateway. Every one
of them is registry data and an injected adapter — the kernel names none of them.
The `example-registry/` directory is a complete, generic, runnable version of
exactly this shape, with placeholder identities.

## The wall

A deployment usually wants to *see* what the kernel is doing. The wall below is
one such view: a read-only display of the same facts the kernel already reports
over its own routes — host vitals, each card's resident model and rate, the
queue's running/grace/waiting counts, alerts, and the other planes a deployment
runs alongside it. It takes no input, holds no lease, and reads only what the
gateway publishes; the kernel has no dependency on it. A deployment that has a
monitor but no desktop can run one on the console display, which is exactly the
case the wall is built for.

![The wall: host vitals, per-card models and rates, queue counts, alerts](docs/images/shadowwall-live.png)

The image above is a live capture from a real deployment, included as a
visualization of what the kernel's facts look like when they are drawn.

> **STATUS: porting in progress.** The kernel itself (gateway, queue, arbiter,
> execution, the RAM guard, LoRA serving) ships complete. The companion pieces
> are being ported from the private deployment into this repo one declared
> module at a time: the wall above is the first `views/` module (a display-only
> dashboard over the kernel's read routes, shipped optional and disabled by
> default); example-registry skeletons, the messaging seam and a knowledge/RAG
> module follow. The private deployment stays one tree and keeps working
> unchanged while this extraction proceeds; nothing here is a replacement until
> it is switched over.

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

**I built this for myself, not as a product — I am not a coder and I don't know
how to use git.** I wrote it because I needed it to run my own machine well, it
does, and I think others can benefit. If you have more experience with schedulers,
GPU pools, or systemd, I genuinely invite you: check it out, tell me what's wrong,
and help make it better. You don't need to know my deployment to contribute —
everything deployment-specific enters through the seams below.

The practical bits:

- **Good place to start:** `docs/contracts/` (what each plane promises),
  `docs/design/` (the scheduling design), and `example-registry/` (a complete
  runnable registry with placeholder identities). `go build ./... && go test ./...`
  passes against it with no deployment config.
- **Ground rules:** public issues and pull requests are welcome. Review stays on
  the kernel's own contracts; no private-deployment context is ever required to
  accept a contribution. A change that alters behavior, a contract, or the tree
  shape updates the owning contract and the changelog in the same change.
- **Where the help is most wanted:** scheduling edge cases, the installer surface,
  the example registry, and documentation a newcomer can actually follow.

## License

Apache License 2.0. See `LICENSE` for the full text and `NOTICE` for attribution.