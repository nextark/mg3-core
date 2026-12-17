package queue

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// Doomed-source circuit breaker (INV-queue-18).
//
// INV-queue-18: one submitter source — the (subject, job_class, persona)
// identity the durable row already carries (the ported mg3
// (submitter family, job class, persona) key) — whose run outcomes are a
// CONSECUTIVE run of hard measured-capacity refusals (the typed
// `context_length_exceeded` job.error terminal, INV-execution-15's hard class)
// is misconfigured for every backend it can reach: re-measuring the same
// prepared prompt can never admit it. Such a source must not keep re-spamming
// preflight work, so its queued and newly admitted jobs hold with the typed
// reason `source_budget_exhausted` (holds.go, a correctness hold).
//
// This is generic dispatch self-protection, not feed semantics: no prompt,
// payload, persona or submission policy changes here. The streak counts only
// hard context-refusal run outcomes; ANY other run outcome (a done completion,
// a cancelled terminal, a non-hard error terminal) resets it, so a mixed
// success/failure (flapping) source never trips. The trip itself is
// independent of the streak: once tripped, resetting the streak does not
// clear the hold.
//
// Release is EXPLICIT (ReleaseSource / ReleaseAllSources) or the safety-net
// cooldown (queue.source_breaker_hold_seconds; zero or less = explicit-release-
// only). The 2026-10-28 mg3 incident taught the shape: a short cooldown
// re-released doomed sources into the same unchanged payloads, so every
// release re-spammed preflight work for another refusal run; a trip is now a
// hold until explicit release or the long cooldown lapses. The breaker state
// is in-memory (a queue restart clears it) and never durable policy.
//
// Enforcement is the INV-queue-14 discipline: the hold is enforced in
// selectNext (the job is skipped, never refused at admission), it never
// reorders peers, and being a correctness hold the band wait window never
// releases it (INV-queue-7). Owner: core/control/queue.

// SourceIdentity is one submitter source (INV-queue-18): the (subject,
// job_class, persona) identity carried on the durable row. Each field is
// opaque data, compared never interpreted (INV-config-5).
type SourceIdentity struct {
	Subject  string
	JobClass string
	Persona  string
}

// SourceOf returns the job's submitter source identity.
func SourceOf(j Job) SourceIdentity {
	return SourceIdentity{Subject: j.Subject, JobClass: j.JobClass, Persona: j.Persona}
}

// format renders the source as the greppable `subject|job_class|persona`.
func (s SourceIdentity) format() string {
	return s.Subject + "|" + s.JobClass + "|" + s.Persona
}

// SourceBreakerNotice is the typed, structured evidence of one source trip
// (INV-queue-18): exactly one line per trip, rendered at the injected
// SourceBreakerLog sink (Options.SourceBreakerLog). The hold and release words
// are the typed vocabulary's canonical values, so the line never carries free
// text.
type SourceBreakerNotice struct {
	// Source is the tripped submitter source.
	Source SourceIdentity
	// HardRefusals is the streak length at the trip.
	HardRefusals int
	// HoldSeconds is the configured safety-net cooldown (<= 0 = explicit-
	// release-only).
	HoldSeconds int
}

// Line renders the structured, greppable evidence line:
// `source_breaker held source=a|chat.interactive|model-chat hard_context_refusals=5 hold=source_budget_exhausted release=explicit_or_after_s=86400`.
func (n SourceBreakerNotice) Line() string {
	release := fmt.Sprintf("explicit_or_after_s=%d", n.HoldSeconds)
	if n.HoldSeconds <= 0 {
		release = "explicit_only"
	}
	return fmt.Sprintf("source_breaker held source=%s hard_context_refusals=%d hold=%s release=%s",
		n.Source.format(), n.HardRefusals, SourceBudgetExhausted, release)
}

// breakerPolicy is the source breaker's config seam (INV-config-6 readers,
// construction data never compiled behavior): *config.Registry implements it
// (SourceBreakerConsecutive / SourceBreakerHoldSeconds).
type breakerPolicy interface {
	// SourceBreakerConsecutive is queue.source_breaker_consecutive (INV-queue-18).
	SourceBreakerConsecutive() int
	// SourceBreakerHoldSeconds is queue.source_breaker_hold_seconds
	// (INV-queue-18; <= 0 = explicit-release-only).
	SourceBreakerHoldSeconds() int
}

// defaultSourceBreakerConsecutive is the trip threshold the breaker falls back
// to for a degenerate construction policy — the documented
// queue.source_breaker_consecutive default (INV-config-11). It is not a config
// default: the registry owns those.
const defaultSourceBreakerConsecutive = 5

// sourceBreaker is the in-memory doomed-source state (INV-queue-18): the per-
// source consecutive hard-refusal streak and the tripped set. It is safe for
// concurrent use.
type sourceBreaker struct {
	limit    int // queue.source_breaker_consecutive (clamped to 1..100)
	holdSecs int // queue.source_breaker_hold_seconds (<= 0 = explicit-release-only)
	log      func(SourceBreakerNotice)

	mu      sync.Mutex
	streaks map[SourceIdentity]int
	tripped map[SourceIdentity]time.Time
}

// newSourceBreaker builds the breaker from its policy seam and evidence sink.
// The policy values arrive from the validated registry (INV-config-11); the
// breaker itself only guards the degenerate construction (a non-positive trip
// threshold would arm a broken breaker) — out-of-range CONFIG values never
// reach here (the load boundary fails naming the field). A nil sink falls back
// to the standard library logger so the trip evidence line exists in every
// deployment.
func newSourceBreaker(policy breakerPolicy, sink func(SourceBreakerNotice)) *sourceBreaker {
	limit := policy.SourceBreakerConsecutive()
	if limit < 1 {
		limit = defaultSourceBreakerConsecutive
	}
	holdSecs := policy.SourceBreakerHoldSeconds()
	if sink == nil {
		sink = func(n SourceBreakerNotice) { log.Print(n.Line()) }
	}
	return &sourceBreaker{
		limit:    limit,
		holdSecs: holdSecs,
		log:      sink,
		streaks:  map[SourceIdentity]int{},
		tripped:  map[SourceIdentity]time.Time{},
	}
}

// recordHard counts one hard context-refusal run outcome for the job's source
// and reports the typed trip notice when this refusal is exactly the trip
// (the Nth consecutive; a source already tripped never re-trips or re-logs).
func (b *sourceBreaker) recordHard(j Job, now time.Time) (SourceBreakerNotice, bool) {
	if j.IsRender() {
		return SourceBreakerNotice{}, false
	}
	id := SourceOf(j)
	b.mu.Lock()
	b.streaks[id]++
	streak := b.streaks[id]
	if streak < b.limit {
		b.mu.Unlock()
		return SourceBreakerNotice{}, false
	}
	if _, already := b.tripped[id]; already {
		b.mu.Unlock()
		return SourceBreakerNotice{}, false
	}
	b.tripped[id] = now
	b.mu.Unlock()
	notice := SourceBreakerNotice{Source: id, HardRefusals: streak, HoldSeconds: b.holdSecs}
	return notice, true
}

// recordBenign records a non-hard run outcome for the job's source: it breaks
// the consecutive-refusal streak (a mixed success/failure source never trips,
// INV-queue-18). It never clears an existing trip (the hold's named unblock
// condition is release or cooldown only).
func (b *sourceBreaker) recordBenign(j Job) {
	if j.IsRender() {
		return
	}
	id := SourceOf(j)
	b.mu.Lock()
	b.streaks[id] = 0
	b.mu.Unlock()
}

// held reports whether the job's source is tripped and its hold is active
// (INV-queue-18). The safety-net cooldown lapse is applied lazily here: a
// source past its cooldown stops holding and its streak is cleared (a
// genuinely fixed source recovers without queue surgery). <= 0 cooldown =
// explicit-release-only.
func (b *sourceBreaker) held(j Job, now time.Time) bool {
	if j.IsRender() {
		return false // the breaker skips render rows (QUEUE_PLAN C.3)
	}
	id := SourceOf(j)
	b.mu.Lock()
	defer b.mu.Unlock()
	trippedAt, ok := b.tripped[id]
	if !ok {
		return false
	}
	if b.holdSecs > 0 && now.Sub(trippedAt) >= time.Duration(b.holdSecs)*time.Second {
		delete(b.tripped, id)
		b.streaks[id] = 0
		return false
	}
	return true
}

// release is the explicit release path (INV-queue-18's named unblock
// condition): it clears one source's trip and streak and reports whether a
// hold was cleared.
func (b *sourceBreaker) release(id SourceIdentity) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.streaks[id] = 0
	_, wasTripped := b.tripped[id]
	delete(b.tripped, id)
	return wasTripped
}

// releaseAll is the explicit release-all path; it returns the number of holds
// cleared.
func (b *sourceBreaker) releaseAll() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.tripped)
	b.streaks = map[SourceIdentity]int{}
	b.tripped = map[SourceIdentity]time.Time{}
	return n
}
