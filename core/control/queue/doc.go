// Package queue implements the durable, fair ordering of admitted work — the
// control-plane lane that owns the job lifecycle from prepared to terminal.
//
// It owns no GPU; the arbiter owns the card lease. The queue admits work,
// assigns server-authoritative priority, orders it fairly under per-band wait
// windows (docs/QUEUE_PLAN.md R2-R6), classifies why a job is held, persists
// every durable row in one SQLite file, and recovers strict-ly (a corrupt
// queued row fails loud). The
// dispatch decisions it reaches it emits through a caller-injected seam so a
// wedged execution cannot wedge admission (D15).
//
// The invariants (docs/contracts/queue.md) are owned here:
//
//   - INV-queue-1 — exactly one durable, queryable receipt per (subject,
//     idempotency_uid) identity; a retry adopts, never mints a second job.
//     Enforced by the store's deterministic scoped job-id and upsert-on-adopt.
//   - INV-queue-2 — prepared is durable but never runnable until its release
//     publishes it exactly once; an abandoned/expired prepared row is
//     compare-and-swapped to a marked terminal error, never silently deleted.
//     The prepared-reply state machine (Prepare / ReplacePrepared /
//     ReleasePrepared / AbandonPrepared, prepared.go).
//   - INV-queue-3 — priority is server-authoritative and two-sided (the
//     priority ruling in admission.go).
//   - INV-queue-4 — the dispatched lease carries the admitted priority
//     unchanged; neither ordering nor the demand adapter promotes or demotes it.
//   - INV-queue-5 — priority aging is bounded (ordering.go): a job that has
//     waited its band's window ages one band of lifetime promotion (+1 total,
//     capped — kept by evidence 2026-11-01 P0, docs/contracts/queue.md
//     INV-queue-5), never a P1 mint, a P2 floor.
//   - INV-queue-6 — the band wait windows W(1)..W(5) have one owner and one
//     table (config queue.band_wait_secs); dispatch ordering, the hold gate
//     and the drain bound read the same registry table. A job's wait clock on
//     an entry is its queued_ts, or for a foreign job the later moment the
//     entry switched away from its runtime (lostAt, ordering.go).
//   - INV-queue-7 — holds split into correctness holds (unbounded, each with a
//     named unblock condition) and policy holds (bounded by the held job's
//     band window). Only correctness holds are never-yield (holds.go).
//   - INV-queue-8 — reservation backoff is exponential, capped, reset on
//     progress, and sleeps only after the refused item's claim is returned.
//   - INV-queue-9 — recovery is strict: state re-derives, a corrupt queued row
//     fails loud, execution identity is re-derived, and the payload is
//     de-duplicated against the live heap before replay.
//   - INV-queue-15 — persona card chains: a job runs on the FIRST FREE entry
//     of its declared chain (preference order); a job whose whole chain is
//     busy stays queued — never failed, never terminally held, never
//     dispatched outside its chain — and never head-of-line-blocks a peer
//     (dispatch.go EntryAdmit, ordering.go chainDispatchable). The chain is
//     eligibility + preference only; it is never a scheduling axis.
//
// INV-queue-10 (the consumer-wait guard) is owned by core/execution/
// lifecycle, not this packet. INV-queue-11 (per-slot delegate cap),
// INV-queue-12 (store/heap lock ordering) and INV-queue-13 (bounded session
// continuation) are enforced in delegatacap.go, ordering.go and
// continuation.go.
//
// The package imports only the frozen deps (modernc.org/sqlite for durable
// storage) and mg3/core/config (the single registry, so identity and the
// band wait windows are read from config, never hardcoded) and mg3/core/wire
// (the boundary event vocabulary). It never imports internal/arbiter or
// core/execution.
package queue
