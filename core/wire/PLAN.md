# core/wire

**Plane:** core
**Owner invariant:** Every shape that crosses a core process boundary (D15 frames, receipts, leases, typed wire errors) is encoded and validated only here.
**Status:** live in `mg3-control`, `mg3-execution` and every core caller (imported by about 150 Go files outside the package).
**Depends on:** the standard library only; mirrored for Python by `shared/py/wire` (`mg3_shared.wire`) and specified by the three core contracts' "Wire / state" sections and `shared/spec/job-hop.json`.
**Process shape:** library

## Charter

The pure data contracts of the core and the D15 transport that carries them. A type here
validates its own fields on decode, serializes back to exact bytes, and names why it failed
(`WireError`); it knows no gateway, arbiter, network policy, model name or card number
(`doc.go`, `docs/REWRITE_AND_HARDENING.md` §3). The D15 stream (`stream.go`,
`streamclient.go`) is the one control↔execution channel: length-prefixed JSON envelopes,
per-direction sequence numbers, at-least-once ordered delivery, a bounded handshake. The
lease API stays HTTP for out-of-tree callers; its shapes still live here.

## Sources

| Source | Disposition | Notes |
|---|---|---|
| `docs/contracts/gateway.md` "Wire / state", `arbiter.md` "Wire / state", `execution.md` "Wire / state" | spec | the frozen vocabulary this package encodes; a change is a contract change first |
| `shared/spec/job-hop.json`, `shared/py/wire/hop.py` | mirror | hop-failure vocabulary (`hopfailure.go`), one owner of the strings for Go and Python |
| the original `the pre-rewrite source` receipt and lease JSON (`backend/gpu_arbiter`, the queue worker receipts) | REWRITE-GO | shapes kept where callers depend on them; the D15 stream has no the original (new in mg3) |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | Dependency-free (standard library only); no model, card or deployment name in any type | the wire must not couple to one deployment (`doc.go`) |
| D2 | One file per domain (`errors.go`, `jobid.go`, `lease.go`, `receipts.go`, `dispatch.go`, `stream.go`, …) | small cohesive units a local coder can hold |
| D3 | D15 is one localhost TCP stream, control listens and execution dials; delivery is at-least-once, ordered per direction, deduplicated by `seq` | `stream.go` protocol rules 1-6; the receiver, not the sender, makes a repeat harmless |
| D4 | A vocabulary addition is DISCLOSED in the owning contract before it ships (e.g. `runtime.grant`, `profile.demand`) | the contracts are frozen before code |
| D5 | Keepalive + idle-reset on the stream, never a plain read deadline: both ends ping every 20 s (`PingInterval`) and bound reads by 90 s (`IdleBound`, `streamliveness.go`) | a deadline would cut healthy long silent turns; a half-open peer is reset inside the window |
| D6 | The seq restarts with each control process, so a frame is named by (control epoch, seq): `HelloPayload.Epoch`/`EpochAcks`/`FrameAcks`, `OfferAck.offer_seq`/`offer_epoch` | an ack for a frame of a previous control process must not satisfy a new one; `Dispatched.OfferSeq`/`OfferEpoch` are stamped by the client's `decodeInbound`, not on the wire |

## Target interface

- Types with `UnmarshalJSON`/`MarshalJSON`/validation: `Lease`, `LeaseOutcome`, `Receipt`,
  job ids (`jobid.go`), `Timings`, `ProfileDemand`, and the D15 event kinds (`job.dispatched`,
  `job.offer_ack`, `job.progress`, `job.result`, `job.error`, `job.cancel`, `job.cancel_ack`,
  `job.quiescent`, `runtime.grant`, `runtime.wake`, `profile.demand`, `profile.state`).
- `WireError` and the error-code table (`errors.go`, `gatewayerrors.go`).
- D15 transport: the frame codec and protocol in `stream.go`; the execution-side dialer in
  `streamclient.go`; the control-side listener lives in `core/control/gateway`.

## Non-goals

- Admission, ordering, leases and runs: `core/control/{gateway,queue,arbiter}`, `core/execution`.
- The Python client and its hop budgets: `shared/py/wire` (`mg3_shared.wire`).
- Authentication: none on the core wire (gateway ruling 2026-10-28, R1 2026-11-09).

## Acceptance

- `go test ./core/wire/... ./tests/contracts/wire/` green; the Python mirror's tests
  (`shared/py/tests`) agree on the hop vocabulary.
- A malformed frame or field is refused with a named `WireError`, never coerced.

## Provenance

Decisions come from `doc.go`, `stream.go`, `dispatch.go`, `hopfailure.go` and the three
contracts' "Wire / state" sections. D5 is the operator's 2026-11-09 ruling R2
(`an internal design note`); D6 is N-4b/N-4c, live since 2026-11-13.
Proof for D6: `tests/contracts/wire/offerseq_test.go`.
