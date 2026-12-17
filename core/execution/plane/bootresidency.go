package plane

// boot-residency policy (operator, 2026-12-10): an AUTONOMOUS resident load
// happens at boot only when the queue is PROVEN empty. When work is queued at
// boot the queue is served first — the actors start unchanged and the first
// offer's demand-start materializes the resident it targets — and the
// configured resident returns through the DEFERRED warm below (the queue
// emptied) or the ordinary restore-grace path once the card frees.
//
// The gate reads the queue through the single ingress (Options.QueueRows —
// GET <gateway>/v1/queue/rows' row count). A read failure is NEVER an empty
// queue (the readQueueRows rule, installer/mgctl/deploy.go): a persistent
// failure fails CLOSED — defer; the deferred re-check (the profile tick)
// warms on the first proven-empty read. An unprovable queue is never an empty
// queue, and the boot-residency path never starts a unit on an unproven state
// (the live bring-up smoke's fence contract: a booting plane only reads
// units).
//
// Owner: core/execution/plane. The warm itself is cardClient.WarmResident —
// the proven start/adopt transaction (launchMu-serialized with the offer
// path), never a second start path.

import (
	"context"
	"log"
	"sort"
	"time"
)

// The gate's bounds (operator 2026-12-10: "retry the queue read up to 5
// attempts x 2 s"; the deferred re-check rides the existing 2 s profile tick
// with a 1 s read bound).
const (
	// bootQueueReadAttempts is the boot read's attempt count.
	bootQueueReadAttempts = 5
	// bootQueueReadInterval paces the boot read's retries.
	bootQueueReadInterval = 2 * time.Second
	// deferredQueueReadBound bounds one deferred re-check's read.
	deferredQueueReadBound = 1 * time.Second
)

// bootResidency runs the boot-residency gate (launched by Start, ASIDE the
// actors — the queue is served immediately). Outcomes:
//
//   - queue empty (rows == 0, proven): warm every card entry's resident
//     (sorted) through cardClient.WarmResident;
//   - queue nonempty (rows > 0): defer — the residents serve the queue and
//     warm when it empties (the profile tick's deferred path);
//   - persistent read error after the attempts: fail CLOSED — defer; the
//     deferred re-check (the profile tick) warms on the first proven-empty
//     read. An unprovable queue is never an empty queue, and the
//     boot-residency path never starts a unit on an unproven state (the live
//     bring-up smoke's fence contract: a booting plane only reads units).
//
// It fires once: the warm decision is recorded under residencyMu so the
// deferred path never re-warms.
func (p *Plane) bootResidency(ctx context.Context) {
	rows, err := p.readBootQueue(ctx)
	if err != nil {
		log.Printf("boot_residency queue read failed after %d attempts: %v — residency deferred (fail-closed: the warm runs only on a proven-empty queue; a queued job's demand-start loads the resident, and the deferred re-check warms once the queue is proven empty)",
			bootQueueReadAttempts, err)
		p.markResidencyDeferred()
		return
	}
	if rows > 0 {
		log.Printf("boot_residency deferred rows=%d: queue nonempty at boot; residents serve the queue and warm when it empties", rows)
		p.markResidencyDeferred()
		return
	}
	p.warmResidents(ctx, "queue proven empty at boot")
	p.markResidencyDone()
}

// readBootQueue is the boot read: up to bootQueueReadAttempts attempts paced
// by bootQueueReadInterval. A nil seam (a composition that wires no queue)
// reads as unprovable and reports the persistent error — the fail-open path.
func (p *Plane) readBootQueue(ctx context.Context) (int, error) {
	var lastErr error
	for attempt := 1; attempt <= bootQueueReadAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(bootQueueReadInterval):
			}
		}
		rows, err := p.queueRowsFor(ctx)
		if err == nil {
			return rows, nil
		}
		lastErr = err
	}
	return 0, lastErr
}

// queueRowsFor is one queue read through the seam, bounded by the deferred
// read bound when a bound is given (the deferred path's 1 s) — a nil seam
// reports an error, never 0 (a failed read is never an empty queue).
func (p *Plane) queueRowsFor(ctx context.Context) (int, error) {
	if p.queueRows == nil {
		return 0, context.DeadlineExceeded // no queue seam: unprovable, fail-open path
	}
	return p.queueRows(ctx)
}

// warmResidents warms every card entry's resident (sorted) through the proven
// start/adopt transaction. One entry's refusal is logged and the next entry
// still warms (the boot warm is best-effort by entry; the typed refusal is
// the lifecycle's, never swallowed).
func (p *Plane) warmResidents(ctx context.Context, reason string) {
	entries := make([]string, 0, len(p.cardClients))
	for entry := range p.cardClients {
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	for _, entry := range entries {
		cc := p.cardClients[entry]
		if err := cc.WarmResident(ctx); err != nil {
			log.Printf("boot_residency warm failed entry=%s reason=%s: %v", entry, reason, err)
			continue
		}
		log.Printf("boot_residency warmed entry=%s model=%s", entry, cc.Key())
	}
}

// residencyDone records the warm decision as done (the deferred path never
// fires again).
func (p *Plane) markResidencyDone() {
	p.residencyMu.Lock()
	p.residencyDone = true
	p.residencyMu.Unlock()
}

// residencyDeferredSet defers the warm to the queue's emptying.
func (p *Plane) markResidencyDeferred() {
	p.residencyMu.Lock()
	p.residencyDeferred = true
	p.residencyMu.Unlock()
}

// deferredBootResidency is the profile tick's deferred path (the 2 s cadence):
// while the boot warm is deferred, re-read the queue with a 1 s bound; a read
// error retries silently on the next tick; when the queue empties, warm as at
// boot and clear the flag. It fires ONCE.
func (p *Plane) deferredBootResidency(ctx context.Context) {
	p.residencyMu.Lock()
	if !p.residencyDeferred {
		p.residencyMu.Unlock()
		return
	}
	p.residencyMu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, deferredQueueReadBound)
	rows, err := p.queueRowsFor(readCtx)
	cancel()
	if err != nil {
		return // unprovable: retry silently on the next tick
	}
	if rows > 0 {
		return // still queued: the residents keep serving the queue
	}
	p.warmResidents(ctx, "queue emptied since boot")
	p.residencyMu.Lock()
	p.residencyDeferred = false
	p.residencyDone = true
	p.residencyMu.Unlock()
	log.Printf("boot_residency applied late: queue emptied since boot")
}
