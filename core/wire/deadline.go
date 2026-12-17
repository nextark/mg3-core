package wire

// Job wall-clock deadline vocabulary (the typed wire contract).
//
// INV-execution-14's deadline outcome rides the ordinary job.error event
// (Err.Code) with this ONE stable code. The deadline SEMANTICS have one owner
// (core/execution/slot — when the bound fires and what the outcome is);
// the code STRING has one owner here (this file), so every plane — Go control,
// Go execution, and any Python consumer through the shared wire — recognizes
// the same typed outcome and no policy is duplicated. The converse plane's
// `deadline_expired` recovery vocabulary (converse/turn/completion/attempts.py)
// maps onto this code rather than re-declaring a deadline.

// CodeJobWallClockExceeded is the typed job.error code of the job wall-clock
// deadline outcome: the run exceeded queue.job_wall_clock_seconds
// (INV-config-13) at the slot run boundary (INV-execution-14). A job.error
// carrying this code is terminal and sticky — a late success or a cooperative
// cancellation never erases it.
const CodeJobWallClockExceeded = "job_wall_clock_deadline_exceeded"
