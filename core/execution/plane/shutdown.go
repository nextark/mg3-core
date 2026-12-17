package plane

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// The graceful shutdown's bounds. core/cmd/mg3-execution runs them in order on
// SIGTERM: Drain under DrainTimeout, then Stop under StopTimeout, then the
// stream close. The installed unit's TimeoutStopSec covers ShutdownBound
// (installer/render pins it); below it systemd SIGKILLs the drain and the
// excluded runtime's stop mid-way (2026-11-12: the host's 10 s default did,
// on 7 of ~11 stops in 14 days).

// DrainTimeout bounds the graceful generation drain (Drain) before the bounded
// stop.
const DrainTimeout = 30 * time.Second

// StopTimeout bounds the shutdown's one possible unit stop (Stop), a
// host-RAM-excluded runtime's drain (the value it had when it was twice the
// retired child watchdog's 10 s grace; CO-14 kept it unchanged).
const StopTimeout = 20 * time.Second

// ShutdownBound is the longest the graceful shutdown runs. Drain's release-all
// frame is written after Drain's clock stops: one stream write, bounded by the
// stream client's write deadline (wire.StreamWriteTimeout, the deadline of a
// client built with no WriteBudget, as core/cmd/mg3-execution builds it). The stream
// close after Stop adds nothing: cancelling the stream's context closes its
// socket, a close with no wait of its own.
const ShutdownBound = DrainTimeout + wire.StreamWriteTimeout + StopTimeout
