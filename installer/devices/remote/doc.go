// Package remote is the reference remote model-profile device pack: the
// install bundle (its manifest and whole-file sha256 pins), the provisioning
// descriptors (service account, sudoers, sshd policy, forced command), the
// rollback bookkeeping of the install transaction, the transfer/publish
// integrity primitive, and the host-side control transport (client.go) for the
// device controller (device/) and its callers.
//
// The pack sits behind the kernel's S2 seam (core/device): the wire grammar,
// the typed bodies and the typed client are the kernel's; this package supplies
// the device-side controller, the provisioning renderers and the ssh transport.
// A deployment wires one device control channel into the execution plane
// through plane.Options.SwitchControlFor (the kernel's own factory wires
// nothing — see installer/devices/README.md).
//
// The semantics preserved are the ported device-pack semantics:
//
//   - the bundle carries the compiled device binary remote-runtime (sha256-pinned
//     in the manifest) — one language, one integrity story;
//   - profiles.json carries the REGISTRY profile-entry schema
//     (INV-config-8/14: model/context_tokens/gpu_kv/sha256 plus the OPTIONAL
//     binary/mmproj pairs — a stock-binary profile omits `binary`), parsed
//     with the registry's own verdicts: unknown fields and duplicate keys are
//     refused, one digest may pin only one artifact per entry. The two parses
//     are bound to one shared verdict table (profile_drift_test.go). Names
//     are opaque at parse (INV-queue-14); ProfileNameRE applies where names
//     are interpolated into shell/sudoers text (the render boundary);
//   - profile names are interpolated into the forced command and sudoers text
//     only through that render-eligible check — the port enumerates one select
//     line per registered profile;
//   - the device never execs an unpinned binary: serve() verifies the
//     effective binary's whole-file sha256 before exec — the profile's
//     DECLARED pair, else the stock binary pinned at install in the device
//     config. /usr/bin/llama-server is never replaced on
//     disk and only ever exec'd as a pinned stock binary.
//
// The control interface is typed HTTP carried over the ssh forced-command
// channel ("HTTP-over-ssh"): the forced command string is one request line
// (the kernel's device.Request grammar), the response is one HTTP/1.1 message
// on stdout. It is action-equivalent to the deployed ssh-control.sh mapping
// (status|start|stop|select-<name>) plus GET /lifecycle readiness.
//
// NOTHING in this package installs anything. The apply step is separate and
// deliberately not provided here: every function renders, inspects, verifies
// or books — no service is touched, no ssh session is opened by this package's
// library code.
package remote
