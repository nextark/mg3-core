// Package wire holds the pure data contracts of the MG3 core: the wire shapes
// that receipts and leases carry across process boundaries.
//
// Every type in this package is a value with no runtime behaviour beyond three
// things it can do to itself:
//
//   - Validate its own fields (UnmarshalJSON / validate).
//   - Serialize itself back to exact bytes (MarshalJSON).
//   - Report why it failed (WireError).
//
// The package is intentionally dependency-free (encoding/json, fmt, strings,
// regexp, time only). It does not know about the gateway, the arbiter, the
// network, or any concrete model or card number. Naming a model or card here
// would couple the wire to one deployment and is banned (see
// docs/REWRITE_AND_HARDENING.md §3).
//
// Files are split by domain, each small and cohesive:
//
//   - doc.go     — package contract and shared types (WireError, WireState).
//   - errors.go  — error codes, severity, rejection table, serialization.
//   - jobid.go   — scoped job-id parse and normalization.
//   - lease.go   — Lease, LeaseOutcome, LeaseRefusal, refusal reasons, TTL.
//   - receipts.go— Receipt, AdmissionFailed, upstream error, body parts.
package wire
