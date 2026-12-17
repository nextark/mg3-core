package queue

// CoderTurn reports whether the job is a coder turn: a job that carries a
// conversation session (operator 2026-11-01: "coder keeps grace"; a
// sessionless job, whatever its band, is not one). This is the one definition:
// the arbiter's same-priority grace reads it through SetCoderTurnReporter
// (core/cmd/mg3-control wiring) and the dispatch order reads it for the band-1
// exception to runtime grouping (runtimeStickyRank, INV-queue-23).
func (j Job) CoderTurn() bool { return j.SessionID != "" }
