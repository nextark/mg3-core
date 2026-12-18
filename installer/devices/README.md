# installer/devices — reference device packs

These are the kernel's **reference device packs**: standalone implementations
that sit behind the S2 device-runtime seam (`core/execution/device`, see
`docs/PUBLIC_SEAMS.md`). They are not wired into the kernel by default — the
kernel ships no device pack, and its own reference factory
(`deviceControlChannelFor` in `core/cmd/mg3-execution/main.go`) returns nil for
every entry on purpose.

A deployment opts into a pack by wiring it through
`plane.Options.SwitchControlFor`: for each registered remote slot
(`remote-<name>`), return the pack's control channel for that entry. A
profiled remote entry without a wired channel fails the composition by name.

## Packs

| Pack | Device class | What it ships |
|---|---|---|
| `remote/` | remote model-profile device (SSH forced-command, "HTTP-over-ssh") | device-side controller (`device/`), host transport (`client.go`), provisioning descriptors, bundle/pin integrity, rollback bookkeeping, transfer/publish integrity, unit render, `remoteruntime` + `remotectl` mains |
| `console/` | game-console device (FTP + HTTP) | launch-authority guard (`StartDenied` + typed codes), deployment-supplied title launcher (path + sha256 pin, config-driven — no launcher binary ships), quit handshake, profile startup recognition |

Both packs consume the kernel's seam types (`Status`, `TransitionResult`,
`SaveReceipt`, `RestoreReceipt`, `Lifecycle`, `ErrorBody`, `Request`/`Response`
grammar, `Client`) from `core/execution/device` and the lifecycle types
(`SwitchTarget`, `LaunchDenial`) from `core/execution/lifecycle`. They never
re-declare the wire types; a pack satisfies the seam structurally.

Everything in these packs is render/verify/book logic: no pack installs
anything, touches a service, or opens a control session from its library code.
The deployed identities (paths, accounts, addresses, registry slot names) are
registry/config data a deployment supplies; the `Deployed*` constants and
render defaults here are generic examples only.