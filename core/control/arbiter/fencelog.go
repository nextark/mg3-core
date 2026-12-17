package arbiter

// A fenced reap or grant leaves a trace. When the VRAM probe cannot answer, a
// dead holder's reap (INV-arbiter-8) and a grant's load gate (INV-arbiter-6)
// are held back silently; on 2026-11-17 a lease row outlived its finished job
// by about five minutes and nothing in the journal said why.

// noteVRAMFence logs a fenced reap or grant once per spell on (event, card,
// owner): err is the probe's reason, nil means the reading was real and ends
// the spell, so the next fence is news again. A changed reason inside a spell
// is news too.
func (a *Arbiter) noteVRAMFence(card, owner, event string, err error) {
	key := event + "|" + card + "|" + owner
	if err == nil {
		delete(a.fenceNoted, key)
		return
	}
	reason := err.Error()
	if a.fenceNoted[key] == reason {
		return
	}
	if a.fenceNoted == nil {
		a.fenceNoted = map[string]string{}
	}
	a.fenceNoted[key] = reason
	a.tracef("lease_event card=%s owner=%s event=%s reason=%q inv=INV-arbiter-6/8", card, owner, event, reason)
}
