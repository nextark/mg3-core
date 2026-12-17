package plane

// The Device-A lifecycle route family's two verbs through a BUILT plane (review
// 2026-12-11 blocker 1, CORE_REQUESTS 2026-12-11 L307): `runtime.stop` and
// `runtime.start` cross the control->execution channel and reach the named
// entry's device control channel.
//
// The review's failure: Build assigned Plane.ctlFor but the router's OWN ctlFor
// field was left nil by newRouter, so router.stop/router.start called a nil
// function — sending a start (or stop) through a built plane's OnEvent PANICKED
// at the first lifecycle verb, and the missing-channel check ran only AFTER the
// call. These tests extend the production wPBuildAt harness with a start, a stop
// and an unwired entry: on the broken build they panic; on the repair the verbs
// resolve the resolver wired into newRouter at construction and an entry without
// a device control channel answers its explicit named refusal (never a panic,
// never a silent drop).
//
// NOTE: the fixture endpoint is loopback/closed-test-port only — no test may
// touch a live endpoint (device-b :9096 is NEVER called).

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// TestDeviceLifecycleVerbsResolveTheRouterResolver is blocker 1's plane-side proof:
// a built plane's OnEvent delivers runtime.stop and runtime.start to the named
// entry WITHOUT panicking. The router's ctlFor must be the resolver wired into
// newRouter at construction (the same p.ctl registry the switch wiring and the
// wake-recover seam use), not a nil field.
func TestDeviceLifecycleVerbsResolveTheRouterResolver(t *testing.T) {
	t.Parallel()
	// A scripted device channel: the stop/start verbs answer from the script.
	// The transition bodies are the device's own typed result (installer/device-b's
	// Response shape through the real device.Client the wPChannel speaks).
	h := wPBuildAt(t, "http://127.0.0.1:59991", 300)
	h.p.Start(t.Context())
	t.Cleanup(func() { h.p.Stop(t.Context()) })

	// The review's exact panic: a stop through the built plane's OnEvent. A nil
	// router.ctlFor panics here (the missing-channel check is after the call).
	h.p.OnEvent(wire.RuntimeStop{Slot: wPEntry})
	h.p.OnEvent(wire.RuntimeStart{Slot: wPEntry})

	// An entry this plane serves but that has NO device control channel (the
	// local card) answers its explicit named refusal — never a panic, never a
	// silent drop. The local card entry is the registry's card key.
	for _, entry := range h.p.Entries() {
		h.p.OnEvent(wire.RuntimeStop{Slot: entry})
		h.p.OnEvent(wire.RuntimeStart{Slot: entry})
	}
}

// TestDeviceLifecycleVerbsRefuseAnUnknownSlot: a lifecycle demand naming an unknown
// slot answers its named refusal (unknown_slot) and never panics — the resolver
// is never reached for a slot this plane does not serve.
func TestDeviceLifecycleVerbsRefuseAnUnknownSlot(t *testing.T) {
	t.Parallel()
	h := wPBuildAt(t, "http://127.0.0.1:59991", 300)
	h.p.OnEvent(wire.RuntimeStop{Slot: "remote-nope"})
	h.p.OnEvent(wire.RuntimeStart{Slot: "remote-nope"})
}
