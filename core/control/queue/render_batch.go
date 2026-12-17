package queue

import "strings"

// Loading a competing render model should not break a ready photo cohort on
// the coder's five-minute clock. This applies only to equal P1 render work.
const p1ComfyModelWaitSecs = 15 * 60

// p1RenderBatchHolds gives the loaded model its ready work until a competing
// model reaches the render window. No warm candidate means no batch hold.
// Other bands and LLMs remain in the ordinary queue order.
func (o *priorityOrderer) p1RenderBatchHolds(rows []Job, resident string, now float64) map[string]bool {
	if !strings.HasPrefix(resident, RenderRuntimePrefix) {
		return nil
	}
	limit := float64(max(p1ComfyModelWaitSecs, o.bw.BandWaitSecs(1)))
	warm := false
	for _, j := range rows {
		if RenderRuntimePrefix+j.RenderModel == resident {
			warm = true
			break
		}
	}
	if !warm {
		return nil
	}
	var due *Job
	for i := range rows {
		j := &rows[i]
		if RenderRuntimePrefix+j.RenderModel == resident || j.QueuedAt <= 0 || now-j.QueuedAt < limit {
			continue
		}
		if due == nil || j.QueuedAt < due.QueuedAt || j.QueuedAt == due.QueuedAt && j.Seq < due.Seq {
			due = j
		}
	}
	held := make(map[string]bool)
	for _, j := range rows {
		if due != nil {
			held[j.JobID] = j.JobID != due.JobID
		} else if RenderRuntimePrefix+j.RenderModel != resident {
			held[j.JobID] = true
		}
	}
	return held
}

func (o *priorityOrderer) eligibleP1Render(j Job, now float64) bool {
	return j.Status == StatusQueued && j.IsRender() && j.Priority == 1 &&
		!o.refusalHeld(j, now) && !o.drained(j, o.clock.Now()) &&
		!o.namedModelHeld(j) && (o.breaker == nil || !o.breaker.held(j, o.clock.Now()))
}

// RenderHandoffHeld also gates direct external lease acquisitions through the
// gateway, using the same protection as a queued render offer.
func (q *Queue) RenderHandoffHeld(entry string) bool {
	return q.order.p1.renderHeldForP1(entry, float64(q.clock.Now().UnixNano())/1e9)
}

// renderHeldForP1 reads live generations and pending tool rounds across
// every conversation on the card. Due renders honor the same short tool
// grace as managed contenders, including while the next request has not arrived.
func (p *p1Turns) renderHeldForP1(entry string, now float64) bool {
	if p == nil || !p.enabled || (p.local != nil && !p.local(entry)) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, at := range p.live[entry] {
		if now-at <= 3600 {
			return true
		}
	}
	for conv, at := range p.toolEnd[entry] {
		if at >= p.lastAccept[entry][conv] && now < at+p1GapGrace(true) {
			return true
		}
	}
	return false
}

func (g *entryGate) planP1Render(rows []Job, eligible func(Job, string) bool) {
	byEntry := make(map[string][]Job)
	for _, j := range rows {
		if !g.o.eligibleP1Render(j, g.now) {
			continue
		}
		for _, entry := range g.o.chainsFor(j) {
			if eligible(j, entry) && !g.o.entryDemoted(j, entry) {
				byEntry[entry] = append(byEntry[entry], j)
			}
		}
	}
	g.renderBatch = make(map[string]map[string]bool)
	for entry, jobs := range byEntry {
		g.renderBatch[entry] = g.o.p1RenderBatchHolds(jobs, g.loadedOn(entry), g.now)
	}
}
