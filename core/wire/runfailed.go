package wire

// Run-failure code (the typed wire contract), the contextlength.go precedent:
// the SEMANTICS have one owner (core/execution/slot — which decoded failures
// are transient, INV-execution-15); the code STRING has one owner here, so the
// execution side that produces it and the queue's accept-then-fail entry
// breaker that counts it (INV-queue-25) read one spelling and neither restates
// it.

// CodeRunFailed is the typed job.error code of a run that an entry ACCEPTED
// and that then failed without a more precise closed code: the transient class
// (backend readiness, a bounded launch failure, transport, a non-hard error
// answer, an in-band stream error). It is never the code of a job-specific
// refusal (CodeContextLength), an unusable answer (CodeResultInvalid), a
// job's own wall-clock bound (CodeJobWallClockExceeded) or a payload that can
// never ride the wire (CodeDispatchPayloadTooLarge).
const CodeRunFailed = "run_failed"

// CodeLaunchBudgetExceeded is the typed job.error code of the launch-phase
// half of a run's readiness wait (CORE_REQUESTS 2026-12-12): the backend was
// LAUNCHED by this grant and was not ready by the readiness ceiling (the
// model's ready_wait_secs, or the backendReadyWait default). It is distinct
// from CodeRunFailed, which is the mid-run death (a backend that was serving,
// then failed). The queue re-queues a launch budget expiry (bounded per-job
// retry, the row's "stays a queue row, keeps its place, re-offered") and
// terminalizes only the bounded retry's expiry; a mid-run death
// (CodeRunFailed) terminalizes run_failed with no re-queue — the contrast the
// row names (an acquisition-phase transient re-grants through the plan loop;
// a run-phase launch-budget expiry of an admitted job used to terminalize).
const CodeLaunchBudgetExceeded = "launch_budget_exceeded"
