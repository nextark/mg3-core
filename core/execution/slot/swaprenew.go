package slot

import "time"

// renewDuring runs swap — the admission's serve-set swap, a unit load that can
// outlast the arbiter's idle flip — while renewing the held lease every
// heartbeat in the admitted job's name (INV-execution-2: the load for an
// admitted job is part of its inference; arbiter F7, where a 30 s idle flip
// stopped a 22 GB load mid-start six times in 13 minutes). The actor goroutine
// is blocked in swap, so this helper is the only caller of Renew in that
// window, and it is joined before swap's caller continues. Its answers land on
// st as stepHeartbeat records them: a lost lease stops the renewals and is
// observed at the job boundary; a yield arms the boundary's release.
func (a *Actor) renewDuring(st *state, jobID string, swap func()) {
	if a.lease == nil || !st.leaseAcquired || st.leaseExpired {
		swap()
		return
	}
	stop, joined := make(chan struct{}), make(chan struct{})
	var lost, yield bool
	go func() {
		defer close(joined)
		ticker := time.NewTicker(a.heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				r := a.lease.Renew(jobID)
				if !r.Held {
					lost = true
					return
				}
				yield = yield || r.Yield
			}
		}
	}()
	swap()
	close(stop)
	<-joined
	if lost {
		st.leaseExpired = true
	}
	if yield {
		st.yieldArmed = true
	}
}
