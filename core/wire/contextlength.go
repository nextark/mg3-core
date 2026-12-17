package wire

// Hard context refusal vocabulary (the typed wire contract), the
// deadline.go precedent: the refusal SEMANTICS have one owner
// (core/execution/slot — when a request is a hard capacity refusal and
// its fixed public message, INV-execution-15); the code STRING has one owner
// here, so the execution side that produces it and the queue's doomed-source
// breaker that counts it (INV-queue-18) read one spelling and neither
// restates it.

// CodeContextLength is the typed job.error code of a hard capacity/context
// refusal: the request's prompt plus reservation exceeds the model's context
// contract as measured by the backend's own tokenizer, deterministic for that
// generation. It terminalizes at once, zero retries.
const CodeContextLength = "context_length_exceeded"
