package arbiter

// excludedpeer_test.go: a host-RAM-excluded swappable peer's decision records
// (docs/contracts/excluded_runtime.md). The peer's start must consume a record naming the
// peer, and the peer must never stay loaded behind its lease's host lock.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

const excludedPeerKey = "peer.excluded"

// newExcludedPeerArb builds an arbiter whose fixture card serves its resident
// plus one host-RAM-excluded peer.
func newExcludedPeerArb(t *testing.T) (*Arbiter, *fakeClock, *fakeVram) {
	t.Helper()
	return newExcludedPeerArbQueue(t, "")
}

// newExcludedPeerArbBandWaits is newExcludedPeerArb whose cards.json declares
// the queue's band wait windows (INV-queue-6, docs/QUEUE_PLAN.md R2).
func newExcludedPeerArbBandWaits(t *testing.T, w [5]int) (*Arbiter, *fakeClock, *fakeVram) {
	t.Helper()
	return newExcludedPeerArbQueue(t, fmt.Sprintf(`"queue": {"band_wait_secs": {"1": %d, "2": %d, "3": %d, "4": %d, "5": %d}}, `,
		w[0], w[1], w[2], w[3], w[4]))
}

func newExcludedPeerArbQueue(t *testing.T, queue string) (*Arbiter, *fakeClock, *fakeVram) {
	t.Helper()
	dir := t.TempDir()
	if raw, err := os.ReadFile(filepath.Join("regdir", "personas.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "personas.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("regdir", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var models map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &models); err != nil {
		t.Fatal(err)
	}
	models["models"][excludedPeerKey] = json.RawMessage(`{"path":"/m/peer.gguf","quantization":"Q","context":1,"kv_type":"K",
		"mtp":false,"vision":false,"size_bytes":1,"host_ram_exclusion":true}`)
	rawModels, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(dir, "models.json"), rawModels, 0o644); err != nil {
		t.Fatal(err)
	}
	cards := `{` + queue + `"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "swappable_model_keys": ["` + excludedPeerKey + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200},
  {"uuid": "` + thirdCard + `", "bdf": "00000000:02:00.0",
   "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200}
]}`
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(cards), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	vr := newFakeVram()
	a, err := NewWithDeps(reg, []string{fixtureCard, thirdCard}, nil, newFakeLiveness(), vr, newRegistryHostram(reg), "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	clk := newClock()
	a.clockOver = clk.now
	return a, clk, vr
}

func TestExcludedPeerFlipEndsInASwitchNamingThePeer(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 30000

	demand := reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)
	first := a.Acquire(demand)
	if first.State != "busy" || first.Grant == nil || first.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the flip must first ship the resident's stop, got %q grant=%+v", first.State, first.Grant)
	}
	resident := first.Grant.Runtime
	a.disarmResident(fixtureCard) // the stop landed

	second := a.Acquire(demand)
	if second.State != "granted" || second.Grant == nil {
		t.Fatalf("the retry must grant, got %q grant=%+v", second.State, second.Grant)
	}
	g := second.Grant
	if g.Decision != wire.RuntimeDecisionSwitch || g.Runtime != excludedPeerKey ||
		len(g.StoppedUnits) != 1 || g.StoppedUnits[0] != resident {
		t.Fatalf("record = %+v, want a switch to the peer stopping %q", g, resident)
	}
}

func TestExcludedPeerOnAColdCardIsAPlainStartNamingThePeer(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard] = 30000
	res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000))
	if res.State != "granted" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart ||
		res.Grant.Runtime != excludedPeerKey {
		t.Fatalf("got %q grant=%+v, want a start naming the peer", res.State, res.Grant)
	}
}

func TestExcludedPeerDeferredReleaseActuatesItsStop(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard] = 30000
	demand := reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)
	if res := a.Acquire(demand); res.State != "granted" {
		t.Fatalf("grant = %q", res.State)
	}
	res := a.Release(Request{Owner: "peer"})
	if res.State != "released" || res.Grant == nil {
		t.Fatalf("release = %q grant=%+v", res.State, res.Grant)
	}
	if res.Restore == "deferred" {
		if res.Grant.Decision != wire.RuntimeDecisionStop || res.Grant.ExpiresAt <= 0 {
			t.Fatalf("a deferred release must ship a live stop, got %+v", res.Grant)
		}
		return
	}
	if res.Grant.Decision != wire.RuntimeDecisionStart {
		t.Fatalf("an immediate release restores the resident, got %+v", res.Grant)
	}
}

func TestOrdinaryDeferredReleaseKeepsTheLapsedMarker(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 30000
	borrower := req("lane", 2, 1000)
	if res := a.Acquire(borrower); res.State != "granted" {
		t.Fatalf("grant = %q", res.State)
	}
	res := a.Release(Request{Owner: borrower.Owner})
	if res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStop && res.Grant.ExpiresAt > 0 {
		t.Fatalf("an ordinary release must never actuate a stop, got %+v", res.Grant)
	}
}

// The exclusion itself: an excluded runtime and an external renderer are never resident
// together, whichever card each is on and whichever arrives first.

func borrowerOn(card, owner string, prio, pid int) Request {
	r := reqOn(card, owner, prio, pid)
	r.Unit = ""
	return r
}

func TestExcludedAdmissionIsRefusedWhileAnExternalLeaseLivesOnEitherCard(t *testing.T) {
	t.Parallel()
	for name, card := range map[string]string{"other card": thirdCard, "same card": fixtureCard} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, vr := newExcludedPeerArb(t)
			vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
			if res := a.Acquire(borrowerOn(card, "render", 1, 1000)); res.State != "granted" {
				t.Fatalf("render grant = %q", res.State)
			}
			res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1001))
			if res.State != refusalKindHostLock {
				t.Fatalf("excluded admission beside a live render = %q, want %q", res.State, refusalKindHostLock)
			}
			if res.Grant != nil {
				t.Fatalf("a refused admission must start nothing, got %+v", res.Grant)
			}
			a.Release(Request{Owner: "render"})
			if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1001)); res.State == refusalKindHostLock {
				t.Fatalf("the ended render must stop blocking, got %q", res.State)
			}
		})
	}
}

func TestExternalAdmissionIsRefusedOnEitherCardWhileAnExcludedLeaseLives(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("peer grant = %q", res.State)
	}
	for _, card := range []string{fixtureCard, thirdCard} {
		if res := a.Acquire(borrowerOn(card, "render", 1, 1001)); res.State != refusalKindHostLock {
			t.Fatalf("render on %s = %q, want %q", card, res.State, refusalKindHostLock)
		}
	}
}

func TestObservedGPUWorkRefusesExcludedAdmission(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		procs int
		err   error
	}{
		"work outliving its lease": {1, nil},
		"unobservable card":        {0, errors.New("nvidia-smi failed")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, vr := newExcludedPeerArb(t)
			vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
			a.SetBlockingProcsProbe(func(card string) (int, error) {
				if card == thirdCard {
					return tc.procs, tc.err
				}
				return 0, nil
			})
			res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1000))
			if res.State != refusalKindHostLock {
				t.Fatalf("got %q, want %q", res.State, refusalKindHostLock)
			}
		})
	}
}

func TestALoadedExcludedUnitBlocksEveryoneAfterItsLeaseIsGone(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	loaded := excludedPeerKey
	a.SetExcludedResidencyProbe(func() (string, error) { return loaded, nil })

	res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1000))
	if res.State != refusalKindHostLock {
		t.Fatalf("render beside a loaded unit = %q", res.State)
	}
	g := res.Grant
	if g == nil || g.Decision != wire.RuntimeDecisionStop || g.Runtime != excludedPeerKey || g.Entry != fixtureCard || g.ExpiresAt <= 0 {
		t.Fatalf("the refusal must ship the orphan's live stop, got %+v", g)
	}
	loaded = "" // the stop landed
	if res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1000)); res.State != "granted" {
		t.Fatalf("after the unload = %q, want granted", res.State)
	}
}

func TestAnUnreadableExcludedUnitRefusesAndStopsNothing(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[thirdCard] = 40000
	a.SetExcludedResidencyProbe(func() (string, error) { return "", errors.New("no systemd") })
	res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1000))
	if res.State != refusalKindHostLock || res.Grant != nil {
		t.Fatalf("got %q grant=%+v, want refused with no stop", res.State, res.Grant)
	}
}

func TestALiveExcludedLeaseOwnsItsUnloadSoNoStopIsMinted(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("peer grant = %q", res.State)
	}
	a.SetExcludedResidencyProbe(func() (string, error) { return excludedPeerKey, nil })
	res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1001))
	if res.State != refusalKindHostLock || res.Grant != nil {
		t.Fatalf("got %q grant=%+v, want refused with no stop of live work", res.State, res.Grant)
	}
}

func TestRenewYieldsTheHostAcrossCards(t *testing.T) {
	t.Parallel()
	t.Run("an excluded holder yields to stronger work on the other card", func(t *testing.T) {
		t.Parallel()
		a, _, vr := newExcludedPeerArb(t)
		vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
		a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000))
		a.Acquire(borrowerOn(thirdCard, "render", 1, 1001))
		res := a.Renew(Request{Card: fixtureCard, Owner: "peer", TTLSeconds: 900, OwnerPID: 1000, JobID: "job-peer"})
		if !res.Yielded || res.YieldReason != "host_ram_priority" {
			t.Fatalf("renew = %+v", res)
		}
	})
	t.Run("a busy excluded holder keeps its turn against equal work", func(t *testing.T) {
		t.Parallel()
		a, _, vr := newExcludedPeerArb(t)
		vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
		a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1000))
		a.Acquire(borrowerOn(thirdCard, "render", 1, 1001))
		res := a.Renew(Request{Card: fixtureCard, Owner: "peer", TTLSeconds: 900, OwnerPID: 1000, JobID: "job-peer"})
		if res.Yielded {
			t.Fatalf("a running turn is never taken by equal demand: %+v", res)
		}
	})
	t.Run("an idle excluded holder yields to equal work", func(t *testing.T) {
		t.Parallel()
		a, clk, vr := newExcludedPeerArb(t)
		vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
		a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1000))
		a.Acquire(borrowerOn(thirdCard, "render", 1, 1001))
		a.idleSince = map[string]time.Time{"peer": clk.now().Add(-time.Hour)}
		res := a.Renew(Request{Card: fixtureCard, Owner: "peer", TTLSeconds: 900, OwnerPID: 1000})
		if !res.Yielded || res.YieldReason != "host_ram_priority" {
			t.Fatalf("renew = %+v", res)
		}
	})
	t.Run("an external holder yields to stronger excluded demand", func(t *testing.T) {
		t.Parallel()
		a, _, vr := newExcludedPeerArb(t)
		vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
		a.Acquire(borrowerOn(thirdCard, "render", 2, 1000))
		if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1001)); res.State != refusalKindHostLock {
			t.Fatalf("excluded demand = %q", res.State)
		}
		res := a.Renew(Request{Card: thirdCard, Owner: "render", TTLSeconds: 900, OwnerPID: 1000, JobID: "job-render"})
		if !res.Yielded || res.YieldReason != "host_ram_priority" {
			t.Fatalf("renew = %+v", res)
		}
	})
	t.Run("an ordinary managed holder is untouched by other cards", func(t *testing.T) {
		t.Parallel()
		a, _, vr := newExcludedPeerArb(t)
		vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
		a.Acquire(reqUnit(thirdCard, "coder", "model-coding", 2, 1000))
		a.Acquire(borrowerOn(fixtureCard, "render", 1, 1001))
		res := a.Renew(Request{Card: thirdCard, Owner: "coder", TTLSeconds: 900, OwnerPID: 1000, JobID: "job-coder"})
		if res.Yielded {
			t.Fatalf("no exclusion is in play: %+v", res)
		}
	})
}

// Comfy (the external runtime) is shut down for an excluded admission, never
// waited for, and never while a lease of its own is live.

func comfyFixture(a *Arbiter) (up *atomic.Bool, stops *atomic.Int32, release chan struct{}) {
	up, stops, release = &atomic.Bool{}, &atomic.Int32{}, make(chan struct{})
	up.Store(true)
	a.SetExternalEviction(func() (bool, error) { return up.Load(), nil }, func() {
		stops.Add(1)
		<-release
		up.Store(false)
	})
	return up, stops, release
}

func TestAnUnleasedComfyIsShutDownForAnExcludedAdmission(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	up, stops, release := comfyFixture(a)
	demand := reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1000)

	if res := a.Acquire(demand); res.State != refusalKindHostLock {
		t.Fatalf("Comfy up = %q, want refused while it goes down", res.State)
	}
	// While the stop runs, Persona-A cannot take a lease on a process about to die,
	// on either card, and a retry starts no second stop.
	for _, card := range []string{fixtureCard, thirdCard} {
		if res := a.Acquire(borrowerOn(card, "render", 1, 1001)); res.State != refusalKindHostLock {
			t.Fatalf("render during the shutdown on %s = %q", card, res.State)
		}
	}
	if res := a.Acquire(demand); res.State != refusalKindHostLock {
		t.Fatalf("retry during the shutdown = %q", res.State)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for up.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the stop never finished")
		}
		time.Sleep(time.Millisecond)
	}
	for {
		a.mu.Lock()
		done := !a.evicting
		a.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shutdown never cleared")
		}
		time.Sleep(time.Millisecond)
	}
	if n := stops.Load(); n != 1 {
		t.Fatalf("stops = %d, want exactly one", n)
	}
	if res := a.Acquire(demand); res.State != "granted" {
		t.Fatalf("Comfy down = %q, want granted", res.State)
	}
}

func TestComfyIsNeverStoppedUnderItsOwnLease(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	_, stops, release := comfyFixture(a)
	defer close(release)
	if res := a.Acquire(borrowerOn(thirdCard, "render", 1, 1000)); res.State != "granted" {
		t.Fatalf("render grant = %q", res.State)
	}
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1001)); res.State != refusalKindHostLock {
		t.Fatalf("excluded beside a render = %q", res.State)
	}
	if n := stops.Load(); n != 0 {
		t.Fatalf("a render's Comfy was stopped %d times", n)
	}
}

func TestAnUnreadableComfyRefusesAndStopsNothing(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	stopped := false
	a.SetExternalEviction(func() (bool, error) { return true, errors.New("no systemd") }, func() { stopped = true })
	if res := a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 1, 1000)); res.State != refusalKindHostLock {
		t.Fatalf("got %q", res.State)
	}
	if stopped {
		t.Fatal("an unknown state must never act")
	}
}

func TestOrdinaryWorkNeverTouchesComfy(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	_, stops, release := comfyFixture(a)
	defer close(release)
	if res := a.Acquire(reqUnit(thirdCard, "coder", "model-coding", 1, 1000)); res.State != "granted" {
		t.Fatalf("coder = %q", res.State)
	}
	if n := stops.Load(); n != 0 {
		t.Fatalf("an ordinary grant stopped Comfy %d times", n)
	}
}
