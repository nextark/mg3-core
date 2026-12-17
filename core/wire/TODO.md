# TODO — core/wire

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

## Savings review — record-only (2026-11-28, `core/wire`; ..)

Recorded, NOT fixed (the operator's record-only mode, 2026-11-28: defer all fixes, record every finding for a
later fix plan). All 20 production Go files of the chunk were read (streamclient, stream, dispatch, lease,
prepared, profiledemand, hopfailure, timings, receipts, runtimegrant, json, streamliveness, gatewayerrors,
profilestate, runtimewake, jobid, chunk, errors, deadline, runfailed, contextlength, doc — 22 .go files
excluding PLAN/TODO docs); the rest is closed-shape
vocabulary and per-frame validation. .. predate record-only mode and stay as recorded. The findings
below are the standing per-frame and per-completion paths of the D15 client.

- [ ]  `streamclient.go:455-471 (readLoop's inbound dedup eviction: `if len(c.seen) > dedupWindowMax { c.floor = f.Seq - dedupWindowMax; for s := range c.seen { if s <= c.floor { delete(c.seen, s) } } }`)`
      W9: the execution-side stream client evicts its bounded inbound dedup set (the `dedupWindowMax` = 8192
      `seen` map, streamclient.go:100) the same way the control-side listener does (the gateway
      chunk's listener `markConsumed` scan): whenever the set is over the bound, EVERY inbound frame re-scans
      the WHOLE ~8,192-entry map to delete at most one entry (per-direction seqs are strictly increasing and
      ordered, so exactly one seq ages below the floor per frame in the no-loss case). The inbound direction
      carries the control side's transport frames too (a stream.ack per accepted execution frame, rule 3 —
      every per-token job.chunk the plane sends earns one inbound ack seq), so a long streaming turn fills
      the window the same way  measures (a 10-minute turn at 20 tok/s carries ~12,000 inbound seqs).
      Per long turn: ~12,000 × 8,192 ≈ 10^8 map iterations of pure bookkeeping on the client's read goroutine
      (the hot path of every streamed token delta's ack). Fix: the same O(1) per-frame eviction as  —
      the only key that can age out at frame `f.Seq` is `f.Seq - dedupWindowMax` itself, a single
      `delete(c.seen, c.floor)` (the `seen` set is reset per connection, streamclient.go:297-300, so the
      consecutive-seq argument holds). **Acceptance:** a counting pin on the eviction (an iteration pin on
      the readLoop's dedup block, or a `dedupEvicted`-style counter): steady-state frames over a full window
      do O(1) eviction work (0 full-map scans) vs one full scan per frame on the old code; the dedup
      semantics are unchanged (at-or-below the floor reads SEEN, `DedupWindow`-equivalent size/evicted
      counts match, the saturation regression tests keep passing).
- [ ]  `streamclient.go:553-557 (Send's `json.Marshal(ev)` + `NewFrame`), stream.go:199-220 (EncodeFrame/frameBytes' envelope marshal of the same payload as a `json.RawMessage`); the callers: core/execution/plane/router.go:301-303 (the per-job `job.result` send with its retained payload)`
      W10: an outbound event is encoded TWICE per send on the plane's send path: `Send` fully marshals the
      event (streamclient.go:553 — for a `job.result` that is the retained payload, kilobytes for text and up
      to 2.4 MB for a live image job, spec §5.1) and then `EncodeFrame`/`frameBytes` re-encodes the envelope,
      re-processing the payload's `json.RawMessage` a second time (a `RawMessage` is compacted and
      HTML-escaped inside the struct marshal — a full scan of the payload bytes). Per megabyte-scale
      `job.result` (once per job completion): 2 full payload encodes + the envelope's double allocation
      already records on the `EncodeFrame` side (its fix's one-pass envelope encoder leaves the event's own
      marshal as the first pass). Fix: one-pass — marshal the event DIRECTLY into the frame's `payload` slot
      (a hand-written envelope prefix + the event encoded as the JSON value, or a `json.Encoder` over one
      growing buffer), which absorbs 's second buffer at the same time and leaves exactly one payload
      encode per send. **Acceptance:** an allocation-count pin at 2.4 MB (3 full-size buffers + 2 payload
      passes on the old code → 1 buffer + 1 pass), the emitted frame bytes byte-identical (the existing
      round-trip contract tests keep passing; `encoding/json`'s EscapeHTML semantics on the payload
      preserved, as 's fix requires).

## Deferred / open
- [ ]  `core/wire/dispatch.go:166,251,468` W10: the event `Validate` re-scans its payload's JSON validity
      (`json.Valid`) and `decodeAs` (dispatch.go:166) calls it right after the envelope `json.Unmarshal` already
      parsed the payload — a second full scan of a 2.4 MB payload (0.78 ms, measured) per inbound `job.dispatched`
      decode and per `job.result` decode, once per offer and per job completion. The scan is still required on the
      Send side (`Send` -> `validateEvent`, before the payload is marshaled), so the fix splits the two roles of the
      exported `Event.Validate` (send-side pre-check keeps the scan, the decode path skips it) — a contract-shape
      change to a method ~10 callers (and 59 importing files) use. **Acceptance:** a counting pin (allocs/bytes of one 2.4 MB
      `DecodePayload`), plus the `Send`-side rejection of a hand-built event with an invalid payload unchanged.
- [ ]  `core/wire/stream.go:199-220` W10: `EncodeFrame` allocates the envelope twice — `frameBytes`'
      `json.Marshal` buffer, then a `copy` into `out` — 107 µs and a second 2.4 MB buffer per large frame write
      (1.70 ms whole vs 1.60 ms for the marshal alone, measured), per outbound frame (per-token job.chunk, a 2.4 MB
      job.result / offer). Fix: a one-pass hand-written envelope encoder (length prefix + the kind/seq fields + the
      payload bytes) that preserves `encoding/json`'s EscapeHTML byte semantics (a `RawMessage` is compacted and
      HTML-escaped by `Marshal` today, so the replacement must match byte for byte). **Acceptance:** an
      allocation-count pin (5 -> 4 at 2.4 MB) plus the existing round-trip contract tests byte-unchanged.
- [ ]  `core/wire/streamclient.go:726-735` W5: `write()` arms a `SetWriteDeadline` pair (two syscalls, 0.16 µs,
      measured) around every frame write — per token on the live-delta path. It is the documented per-write budget
      (StreamWriteTimeout's config-driven successor, the hung-peer protection), so this is a record, not a strip; a
      fix would change the documented semantics (the deadline stays per-write by design).
- [ ]  `core/wire/json.go:73` W3: `Lease.UnmarshalJSON` rebuilds its 5-entry `knownKeys` map on every decode.
      Not on a live request path: the spec lease route decodes the closed `LeaseAcquire/Renew/Release` bodies and
      projects the answer from `arbiter.Result` into a map (`core/control/gateway/lease.go`); `wire.Lease` is
      decoded only by the contract tests. Fix when it becomes hot: hoist the key set to a package variable.
      **Acceptance:** one fewer map allocation per decode (a counting pin), unknown-field counting unchanged.
