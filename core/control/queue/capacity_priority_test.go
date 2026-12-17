package queue

import (
	"testing"
	"time"
)

// The capacity counts only waiting work at the new job's priority or stronger
// (2026-11-25 23:30: the operator's P1 coder turns were refused while P4/P5
// background rows held all Capacity places).
func TestCapacityNeverRefusesAStrongerJobForWeakerWork(t *testing.T) {
	t.Parallel()
	q := newHarness(t, NewFakeClock(time.Unix(1_795_600_000, 0)))
	for i := 0; i < Capacity; i++ {
		admitQueued(t, q, "bg", "model-coding", 5)
	}
	five := 5
	if r := q.Admit(AdmitInput{Subject: "bg", Persona: "model-coding", Priority: &five, NativeSession: fixtureIdentity(q, "model-coding")}); r.Error == nil || !r.Retryable {
		t.Fatalf("a P5 admit with Capacity P5 rows waiting must be refused, retryable: %+v", r)
	}
	one := 1
	r := q.Admit(AdmitInput{Subject: "operator", Persona: "model-coding", Priority: &one, NativeSession: fixtureIdentity(q, "model-coding")})
	if r.Error != nil {
		t.Fatalf("a P1 admit must not be refused by weaker waiting work: %v", r.Error)
	}
	for i := 1; i < Capacity; i++ {
		admitQueued(t, q, "operator", "model-coding", 1)
	}
	if r := q.Admit(AdmitInput{Subject: "operator", Persona: "model-coding", Priority: &one, NativeSession: fixtureIdentity(q, "model-coding")}); r.Error == nil || !r.Retryable {
		t.Fatalf("a P1 admit with Capacity P1 rows waiting must be refused, retryable: %+v", r)
	}
}
