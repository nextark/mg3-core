# Contributing to mg3-core

**Start here: I built this for myself, not as a product.** I am not a coder and
I don't know how to use git. I wrote mg3-core because I needed one machine to
run my AI workloads well — coders, chat, image generation, LoRAs — and it works.
I open-sourced it because I think others can benefit. If you have more experience
with schedulers, GPU pools, or systemd, I genuinely invite you: check it out,
tell me what's wrong, and help make it better.

You don't need to know my deployment to contribute. Everything
deployment-specific — models, cards, personas, devices, hosts — enters through
the seams in `docs/PUBLIC_SEAMS.md`. The kernel never names any of them.

## Getting oriented (10 minutes)

1. `README.md` — what it solves and how it schedules.
2. `docs/contracts/` — what each plane promises (gateway, queue, arbiter,
   execution, config-registry, installer). These contracts are the review bar.
3. `docs/design/` — the scheduling design (GRACE, SCHEDULING, P1_TURN_MODEL).
4. `example-registry/` — a complete, generic, runnable registry with placeholder
   identities. This is what the test suite runs against.

## Building and testing

```
go build ./...
go test ./...
```

Both pass against the example registry with no deployment config required. See
the README's Quick start for a dry-run that shows the kernel composing against
the registry.

## Ground rules

- **The contracts are the review bar.** A change that alters behavior, a
  contract, or the tree shape updates the owning contract and the changelog in
  the same change. Review stays on the kernel's own contracts; no
  private-deployment context is ever required to accept a contribution.
- **No silent drops.** The kernel's whole promise is that every request is
  run-now, held, or refused *by name*. A change that introduces a silent path
  is rejected on sight.
- **Registry data, not code.** The kernel reads models/cards/personas from the
  registry; it never hard-codes a model name, a card, or an identity.
- **Tests are behavioral.** Prefer assertions on behavior over mock
  configuration. A fix ships with a test that fails on the old behavior.
- **Docs move with code.** A behavior change updates the owning contract and
  the changelog in the same commit.

## Where help is most wanted

- Scheduling edge cases: grace/hold interactions, aging, preemption bounds,
  the fallback chain walk.
- The installer surface (`installer/`): unit rendering, `mgctl`, the two-phase
  install.
- The example registry: more realistic generic shapes that newcomers can
  copy.
- Documentation a newcomer can actually follow — if a doc confused you, that
  is a bug worth filing.

## Filing an issue

Tell me what you expected, what happened, and the command or config that shows
it. Log lines and test names are gold. If it's a scheduling decision that
surprised you, the kernel names *why* for every decision — the trace is in the
event stream and the queue's state routes.