package arbiter

// exclusionspares_test.go: the host-RAM exclusion holds back what would take RAM
// and nothing else (operator 2026-11-06: "excluded_runtime may prevent persona-a from getting
// a ram lease on either card but excluded_runtime does not need both cards"; "excluded_runtime should
// not prevent an LLM loaded on card-1"). The fixture is newExcludedPeerArb: the
// fixture card serves its resident plus the excluded peer (an excluded runtime on the card-2),
// the third card serves its own resident (the LLM on the card-1).

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

const otherResident = "model-coding" // the resident the third card serves in the fixture

// ridesTheLoadedRuntime fails unless a grant leaves the card as it is: every fresh
// grant carries a start record for its runtime (grant.go), which the execution
// plane's ensure() answers with the live backend when that runtime is already
// up; it must name the loaded runtime and stop or switch nothing.
func ridesTheLoadedRuntime(t *testing.T, what string, g *wire.RuntimeGrant) {
	t.Helper()
	if g == nil {
		return
	}
	if g.Decision == wire.RuntimeDecisionStop || g.Decision == wire.RuntimeDecisionSwitch ||
		len(g.StoppedUnits) > 0 || g.Runtime != otherResident {
		t.Fatalf("%s must ride the loaded %s and stop nothing, got %+v", what, otherResident, g)
	}
}

// withPeerHoldingTheLock grants the excluded peer on the fixture card and then
// reports what each card has loaded, as the runtime plane does once it starts.
func withPeerHoldingTheLock(t *testing.T, loaded map[string]string) (*Arbiter, *fakeClock) {
	t.Helper()
	a, clk, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("peer grant = %q", res.State)
	}
	a.SetLoadedRuntimeReporter(func(card string) string { return loaded[card] })
	if a.hostLockHolder(clk.now()) != "peer" {
		t.Fatalf("the peer must hold the host lock")
	}
	return a, clk
}

func TestTheLLMLoadedOnTheOtherCardKeepsWorkingBesideTheExclusion(t *testing.T) {
	t.Parallel()
	a, clk := withPeerHoldingTheLock(t, map[string]string{
		fixtureCard: excludedPeerKey, thirdCard: otherResident})
	for _, job := range []string{"llm-1", "llm-2"} { // per-job leases: one after another
		res := a.Acquire(reqUnit(thirdCard, job, otherResident, 2, 1001))
		if res.State != "granted" {
			t.Fatalf("%s on the loaded LLM beside the exclusion = %q, want granted", job, res.State)
		}
		ridesTheLoadedRuntime(t, job, res.Grant)
		if rel := a.Release(Request{Owner: job}); rel.State != "released" {
			t.Fatalf("release %s = %q", job, rel.State)
		}
	}
	if a.hostLockHolder(clk.now()) != "peer" {
		t.Fatalf("the exclusion must still hold the lock after the other card's work")
	}
}

func TestTheExclusionStillHoldsBackWhatWouldTakeRAM(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		loaded map[string]string
		req    Request
	}{
		"an external renderer on the other card": {
			map[string]string{fixtureCard: excludedPeerKey, thirdCard: otherResident},
			borrowerOn(thirdCard, "render", 1, 1001)},
		"an external renderer on the exclusion's card": {
			map[string]string{fixtureCard: excludedPeerKey, thirdCard: otherResident},
			borrowerOn(fixtureCard, "render", 1, 1001)},
		"a runtime the other card has not loaded": {
			map[string]string{fixtureCard: excludedPeerKey, thirdCard: otherResident},
			reqUnit(thirdCard, "swap", "model-coding-4", 1, 1001)},
		"a load on an empty card": {
			map[string]string{fixtureCard: excludedPeerKey},
			reqUnit(thirdCard, "cold", otherResident, 1, 1001)},
		"the exclusion's own card, even while its old resident reads loaded": {
			map[string]string{fixtureCard: "model-coding", thirdCard: otherResident},
			reqUnit(fixtureCard, "resident", "model-coding", 1, 1001)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _ := withPeerHoldingTheLock(t, tc.loaded)
			res := a.Acquire(tc.req)
			if res.State != refusalKindHostLock {
				t.Fatalf("got %q, want %q", res.State, refusalKindHostLock)
			}
			if res.Refusal == nil || res.Refusal.Message != "host_ram_busy" {
				t.Fatalf("the refusal must name host admission, got %+v", res.Refusal)
			}
		})
	}
}

func TestWithoutARuntimeReportNothingIsSpared(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("peer grant = %q", res.State)
	}
	if res := a.Acquire(reqUnit(thirdCard, "llm", otherResident, 2, 1001)); res.State != refusalKindHostLock {
		t.Fatalf("with no report of what is loaded = %q, want %q", res.State, refusalKindHostLock)
	}
}

func TestProfile_SStillStartsBesideABusyLLMOnTheOtherCard(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	a.SetLoadedRuntimeReporter(func(card string) string {
		if card == thirdCard {
			return otherResident
		}
		return ""
	})
	if res := a.Acquire(reqUnit(thirdCard, "llm", otherResident, 2, 1001)); res.State != "granted" {
		t.Fatalf("the LLM job = %q", res.State)
	}
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("the exclusion beside a running LLM job on the other card = %q, want granted", res.State)
	}
}

func TestTheExclusionYieldsOnlyToWorkItHoldsBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		unit  string
		yield bool
	}{
		"a job waiting for the busy loaded LLM": {otherResident, false},
		"an external renderer":                  {"", true},
		"a runtime the other card must load":    {"model-coding-4", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, clk := withPeerHoldingTheLock(t, map[string]string{
				fixtureCard: excludedPeerKey, thirdCard: otherResident})
			if err := a.store.insertClaim(thirdCard, waitClaim{
				ClaimID: "c:w:job-w", OwnerID: "w", ClientID: "w", JobID: "job-w", Unit: tc.unit,
				Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now().Add(-30 * time.Second),
			}); err != nil {
				t.Fatalf("insert claim: %v", err)
			}
			res := a.Renew(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000))
			if res.State != "renewed" {
				t.Fatalf("renew = %q", res.State)
			}
			if res.Yielded != tc.yield {
				t.Fatalf("yielded = %v, want %v (reason %q)", res.Yielded, tc.yield, res.YieldReason)
			}
			if tc.yield && res.YieldReason != "host_ram_priority" {
				t.Fatalf("yield reason = %q, want host_ram_priority", res.YieldReason)
			}
		})
	}
}

func TestALeaselessLoadedExclusionStillLetsTheLoadedLLMWork(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	a.SetExcludedResidencyProbe(func() (string, error) { return excludedPeerKey, nil })
	a.SetLoadedRuntimeReporter(func(card string) string {
		return map[string]string{fixtureCard: excludedPeerKey, thirdCard: otherResident}[card]
	})
	res := a.Acquire(reqUnit(thirdCard, "llm", otherResident, 2, 1001))
	if res.State != "granted" {
		t.Fatalf("the loaded LLM beside a leaseless exclusion = %q, want granted", res.State)
	}
	ridesTheLoadedRuntime(t, "the loaded LLM beside a leaseless exclusion", res.Grant)
	if res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1002)); res.State != refusalKindHostLock {
		t.Fatalf("a renderer beside it = %q, want %q", res.State, refusalKindHostLock)
	}
}

// While the exclusion's residency cannot be read, work riding a loaded runtime
// still runs (it takes no host RAM whether an excluded runtime is up or not), and a load
// still waits: unknown residency fails closed for whatever would take RAM.
func TestAnUnreadableExclusionStillLetsTheLoadedLLMWork(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	a.SetExcludedResidencyProbe(func() (string, error) { return "", errors.New("no systemd") })
	a.SetLoadedRuntimeReporter(func(card string) string {
		return map[string]string{thirdCard: otherResident}[card]
	})
	res := a.Acquire(reqUnit(thirdCard, "llm", otherResident, 2, 1001))
	if res.State != "granted" {
		t.Fatalf("the loaded LLM while the residency is unreadable = %q, want granted", res.State)
	}
	ridesTheLoadedRuntime(t, "the loaded LLM while the residency is unreadable", res.Grant)
	if res := a.Acquire(reqUnit(fixtureCard, "cold", "model-coding", 2, 1002)); res.State != refusalKindHostLock {
		t.Fatalf("a load while the residency is unreadable = %q, want %q", res.State, refusalKindHostLock)
	}
}

// The spare's line names a decision: one per request it lets take the card,
// none for an ask the card's own rules then refuse (2026-11-13 13:28:12-54: 26
// host_lock_spared lines beside one grant).
func TestTheSpareIsOneLinePerGrant(t *testing.T) {
	t.Parallel()
	a, clk := withPeerHoldingTheLock(t, map[string]string{
		fixtureCard: excludedPeerKey, thirdCard: otherResident})
	lines := traced(a)
	first := reqUnit(thirdCard, "llm-1", otherResident, 2, 1001)
	second := reqUnit(thirdCard, "llm-2", otherResident, 3, 1002)
	if res := a.Acquire(first); res.State != "granted" {
		t.Fatalf("llm-1 beside the exclusion = %q, want granted", res.State)
	}
	for i := 0; i < 3; i++ {
		if res := a.Acquire(second); res.State == "granted" {
			t.Fatalf("llm-2 behind llm-1's live P2 lease was granted")
		}
	}
	if rel := a.Release(Request{Owner: "llm-1"}); rel.State != "released" {
		t.Fatalf("release llm-1 = %q", rel.State)
	}
	// The release of a managed lease arms the flip cool-off's hot-model
	// evidence (release.go). This test is about the spare lines, not the
	// cool-off: let the window lapse so the strictly weaker second ask is
	// weighed on the spare alone (operator ruling 2026-12-06: a strictly
	// weaker warm-adopt waits out the cool-off — cooloff_work_test.go pins it).
	clk.advance(a.cardFlipCooloff(thirdCard) + time.Second)
	if res := a.Acquire(second); res.State != "granted" {
		t.Fatalf("llm-2 after llm-1's release = %q, want granted", res.State)
	}
	var spared []string
	for _, l := range *lines {
		if strings.Contains(l, " event=host_lock_spared ") {
			spared = append(spared, l)
		}
	}
	if len(spared) != 2 {
		t.Fatalf("two grants beside the exclusion must be two spare lines, got:\n%s", strings.Join(spared, "\n"))
	}
	wantFields(t, spared[0], "owner=peer", "reason=runtime="+otherResident, "requester=llm-1")
	wantFields(t, spared[1], "owner=peer", "requester=llm-2")
}
