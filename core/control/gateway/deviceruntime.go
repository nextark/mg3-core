package gateway

// The device-runtime lifecycle route family (S2): the three routes every
// registered remote device serves — POST /v1/runtime/{slot}/stop,
// POST /v1/runtime/{slot}/start, POST /v1/runtime/{slot}/status. The slot is
// resolved from the path (the wake route's precedent): `/v1/runtime/device-a/
// stop` resolves the registry key `remote-device-a`. One family serves every
// registered device; the kernel names no particular device.
//
// The wake route (handleWake, server.go) is the precedent shape: a demand
// route with a receipt, fail-closed on an unwired seam (never a fake success),
// OPEN like every other route.
//
//   - stop: the queue's drain/idle guard first (INV-execution-19's
//     transaction-precondition family — a device-side graceful stop demands an
//     idle entry): an entry that is not idle answers the named refusal
//     {"state":"blocked","code":"switch_not_idle"} BEFORE any seam call. An
//     idle entry's demand crosses the one control<->execution channel as the
//     disclosed runtime.stop event (SendRuntimeStop seam — the same outbox
//     discipline as SendWake); the receipt answers {"state":"stopping"} and
//     the drain proof is the execution plane's transition result, never the
//     gateway's. An unwired or refusing seam answers fail-closed 503
//     {"state":"pending","code":"stop_seam_unwired"} (never a fake stopped).
//   - start: the wake seam's own relaunch (the registered FROZEN startup). The
//     body is exactly `{}` (a start never selects a model or profile: a body
//     naming one is refused 400 before any seam call); the demand is the
//     disclosed runtime.start event and the receipt answers {"state":"starting"}
//     / 503 unwired.
//   - status: the reported profile surface — a pure read of the readiness
//     provider's reported profile for the slot through the wake receipt's READY
//     mechanism (launcherProfileFor). No seam call: the route never invents a
//     transition; the reported truth is the only answer.
//
// The supervision surface is untouched: this family is the gateway door's own.

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nextark/mg3-core/core/control/queue"
)

// deviceLifecycleResultBound bounds the stop route's wait for the execution
// plane's actor's CORRELATED lifecycle result (the device drain proof or the
// named refusal). It is the device verb's own budget
// (lifecycle.DefaultRecoveryVerbTimeout, 60s) plus the stream's delivery
// margin: a silent plane reads the submission receipt (pending), never a fake
// stopped. The bound also ends at the request's context (the caller's
// disconnect never leaves a parked waiter).
const deviceLifecycleResultBound = 65 * time.Second

// deviceSlot resolves the request's {slot} path segment to its registry key
// (the wake route's precedent): `/v1/runtime/device-a/stop` -> `remote-device-a`.
func deviceSlot(r *http.Request) string {
	return "remote-" + chi.URLParam(r, "slot")
}

// handleDeviceStop serves POST /v1/runtime/{slot}/stop: the device-side graceful
// stop demand for the resolved slot, behind the queue's drain/idle guard.
func (s *Server) handleDeviceStop(w http.ResponseWriter, r *http.Request) {
	if !decodeWakeBody(w, r) {
		return
	}
	slotName := deviceSlot(r)
	slot, ok := s.reg.Slot(slotName)
	if !ok {
		writeWake(w, http.StatusNotFound, wakeReceipt{State: "blocked", Code: "unknown_slot"})
		return
	}
	// The drain/idle guard (INV-execution-19's transaction precondition
	// family): the entry is idle only when its occupancy is empty AND no
	// running queue row names it AND the endpoint is not dark. An unreachable
	// entry is NOT idle (its hold is a busy-state proof, never a quiet one).
	// The guard ALSO fences an offer in flight: the listener's busy marks
	// include QUEUED outstanding offers (landed pre-send at offer()), so an
	// offer between the HTTP idle observation and the stop's consumption makes
	// the entry NOT idle — the gateway snapshot alone can age before ctl.Stop,
	// so the execution actor's serial fence is the real reservation and this
	// read catches the offer the snapshot misses.
	if !s.entryIdle(slot.Name()) {
		writeWake(w, http.StatusOK, wakeReceipt{
			State: "blocked", Code: "switch_not_idle", Slot: slot.Name()})
		return
	}
	if s.stopSink == nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "stop_seam_unwired", Slot: slot.Name()})
		return
	}
	if err := s.stopSink(slot.Name()); err != nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "stop_seam_unwired", Slot: slot.Name()})
		return
	}
	// The demand is delivered. The drain proof is the execution plane's actor's
	// CORRELATED transition result (the device-side graceful stop) — the gateway
	// names the transition, it never invents the proof. The route reads the
	// correlated result: the actor's serial fence answers switch_not_idle when
	// the entry was not idle at consumption (an offer landed between the guard
	// and the actor), the device's drain proof when it stopped, or the bound's
	// pending when the plane stayed silent. A wired reader names the real
	// outcome; unwired keeps the submission receipt.
	if s.lifecycle != nil {
		bound := make(chan struct{})
		go func() {
			select {
			case <-r.Context().Done():
			case <-time.After(deviceLifecycleResultBound):
			}
			close(bound)
		}()
		if out, ok := s.lifecycle.AwaitResult(slot.Name(), bound); ok {
			if out.OK {
				writeWake(w, http.StatusOK, wakeReceipt{State: "stopped", Slot: slot.Name()})
			} else {
				writeWake(w, http.StatusOK, wakeReceipt{
					State: "blocked", Code: out.Reason, Slot: slot.Name()})
			}
			return
		}
	}
	writeWake(w, http.StatusOK, wakeReceipt{State: "stopping", Slot: slot.Name()})
}

// handleDeviceStart serves POST /v1/runtime/{slot}/start: the wake seam's own
// relaunch — the registered FROZEN startup, no model or profile selection. The
// body contract is the wake route's `{}`: a body naming a model is refused 400
// before any seam call (a start never selects a model).
func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if !decodeWakeBody(w, r) {
		return
	}
	slotName := deviceSlot(r)
	slot, ok := s.reg.Slot(slotName)
	if !ok {
		writeWake(w, http.StatusNotFound, wakeReceipt{State: "blocked", Code: "unknown_slot"})
		return
	}
	if s.startSink == nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "start_seam_unwired", Slot: slot.Name()})
		return
	}
	if err := s.startSink(slot.Name()); err != nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "start_seam_unwired", Slot: slot.Name()})
		return
	}
	writeWake(w, http.StatusOK, wakeReceipt{State: "starting", Slot: slot.Name()})
}

// handleDeviceStatus serves POST /v1/runtime/{slot}/status: the reported profile
// surface — a pure read of the readiness provider's reported profile for the
// resolved slot (the wake receipt's READY mechanism, launcherProfileFor). No
// seam call: the route never invents a transition; the reported truth is the
// only answer, and an unreported surface reads "no report" (blocked), never
// invented warmth.
func (s *Server) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	if !decodeWakeBody(w, r) {
		return
	}
	slotName := deviceSlot(r)
	slot, ok := s.reg.Slot(slotName)
	if !ok {
		writeWake(w, http.StatusNotFound, wakeReceipt{State: "blocked", Code: "unknown_slot"})
		return
	}
	if s.profiles != nil {
		if rep := s.profiles.Snapshot(); rep.Reported && rep.Ready {
			if profile := s.launcherProfileFor(rep.Loaded[slotName]); profile != "" {
				writeWake(w, http.StatusOK, wakeReceipt{
					State: "ready", Profile: profile, Slot: slot.Name()})
				return
			}
		}
	}
	writeWake(w, http.StatusOK, wakeReceipt{
		State: "blocked", Code: "profile_not_loaded", Slot: slot.Name()})
}

// entryIdle is the stop route's drain/idle guard read: the entry's occupancy
// is empty (the listener's busy-mark truth — which INCLUDES a queued outstanding
// offer, landed pre-send at offer()) AND no running queue row names the entry
// AND the endpoint is not dark (the entry hold's reach half — an unreachable
// entry is NOT idle: its hold is a busy-state proof). The reads are the queue's
// and the listener's own facts; none is invented here. The gateway's durable-row
// snapshot alone can age before ctl.Stop (an offer in flight has no running row
// yet), so the listener's mark truth is the fence the snapshot misses; the
// execution actor's serial fence is the real reservation (it answers
// switch_not_idle at consumption). Fail-closed: an unreadable store reads as
// occupied.
func (s *Server) entryIdle(entry string) bool {
	if s.reach != nil && s.reach.EntryUnreachable(entry) {
		return false
	}
	if _, busy := s.occupants(entry); busy {
		return false
	}
	// The outstanding-offer fence: an offer in flight between the HTTP idle
	// observation and the stop's consumption makes the entry NOT idle (the
	// listener's busy marks include QUEUED outstanding offers).
	if s.lifecycle != nil && s.lifecycle.EntryOccupied(entry) {
		return false
	}
	return true
}

// occupants is the queue's running-rows-for-entry read: the jobIDs of the
// running rows whose executed_entry names the entry (a remote slot's job
// holds no lease, so the rows are the placement). Fail-closed: an unreadable
// store reads as occupied (the guard never stops an entry it cannot prove
// idle).
func (s *Server) occupants(entry string) ([]string, bool) {
	rows, err := s.queue.LiveRows()
	if err != nil {
		return nil, true // unreadable: the guard reads occupied, never idle
	}
	var out []string
	for _, j := range rows {
		if j.Status == queue.StatusRunning && j.ExecutedEntry == entry {
			out = append(out, j.JobID)
		}
	}
	return out, len(out) > 0
}

// decodeWakeBody is shared with the wake route (server.go): exactly `{}` —
// the stop and start demands carry no arguments (the target is the path);
// a body naming a model is refused (a start never selects a model).