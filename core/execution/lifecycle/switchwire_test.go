package lifecycle

// P5 wiring tests (D14): the Decide -> Switcher.Run path end to end — the
// idle-return fire at grace with phantom-activity immunity, the INV-
// execution-18 demand-at-expiry precedence (the DEMAND's profile, never the
// anchor), the latch/recovery integration (a latch cleared by recovery
// re-enables switching; a restarted actor never double-fires), the cold path
// on the not-idle refusal (the ColdStart gate consulted, its verdict typed),
// the structural preemption-source fallback, and the switch-success activity-
// clock re-anchor. Every fake speaks the REAL control wire through the real
// device.Client (switchtransaction_test.go's fakeSwitchChannel). Mutation notes
// name what each assertion breaks.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
	"github.com/nextark/mg3-core/core/execution/device"
)

const (
	swEntry = "remote-device-b"
	swOwner = "actor-remote-device-b"
)

// swPin maps a fixture profile to its registered pin (identity match).
func swPin(profile string) (model string, ctxTokens int) {
	switch profile {
	case "model-chat":
		return fxChat, 43008
	case "model-small":
		return fxModel, fxContext
	case "agentcpm":
		return "/var/lib/mg3/models/agentcpm.gguf", 32768
	}
	return "", 0
}

// swTargets is the fixture's registered profile set: THREE profiles, so the
// idle-return target (the model-chat anchor) and the demand target (agentcpm) are
// distinguishable byte for byte.
func swTargets() map[string]SwitchTarget {
	m, c := swPin("agentcpm")
	out := fxRegistered()
	out["agentcpm"] = SwitchTarget{Model: m, ContextTokens: c}
	return out
}

// wireFixture is one wiring test's runtime + fakes.
type wireFixture struct {
	clock     *switchClock
	channel   *fakeSwitchChannel
	latch     *SwitchLatch
	idle      *IdleRuntime
	switcher  *Switcher
	wiring    *SwitchWiring
	logged    []string
	launched  []string
	launchErr error // when set, ColdLaunch reports it (the suppressed/failed notice cases)
	running   string
	claims    []string
	coldIn    ColdStartInput
}

func newWireFixture(t *testing.T, preempt time.Duration, calls ...switchCall) *wireFixture {
	t.Helper()
	fx := &wireFixture{
		clock:   &switchClock{now: time.Unix(1_730_000_500, 0)},
		channel: &fakeSwitchChannel{calls: calls},
		// A LONG latch backoff: a latch clear in the tests can never be the
		// backoff expiry (INV-execution-10's third re-enable path).
		latch: NewSwitchLatch(10 * time.Minute),
	}
	log := func(line string) { fx.logged = append(fx.logged, line) }
	rt, err := NewIdleRuntime(ProfilePolicy{Anchor: "model-chat", IdleGrace: 5 * time.Minute},
		preempt, fx.clock.Now, log)
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}
	sw, err := NewSwitcher(SwitcherOptions{
		Entry: swEntry, Owner: swOwner, Registered: swTargets(),
		Control: device.Client{Ch: fx.channel}, Latch: fx.latch,
		Now:    fx.clock.Now,
		Report: func(entry, profile string) {},
		Log:    log,
	})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}
	w, err := NewSwitchWiring(SwitchWiringOptions{
		Entry: swEntry, Owner: swOwner, Idle: rt, Switcher: sw, Latch: fx.latch,
		Running: func() string { return fx.running },
		Claims:  func() []string { return fx.claims },
		ColdEvidence: func() ColdStartInput {
			in := fx.coldIn
			in.UnresolvedOwnership = append([]string(nil), fx.claims...)
			return in
		},
		ColdLaunch: func(frozen string) error {
			fx.launched = append(fx.launched, frozen)
			return fx.launchErr
		},
		Recoverer: NewRecoverer(func(string) error { return nil }, func(string) error { return nil }),
		Now:       fx.clock.Now,
		Log:       log,
	})
	if err != nil {
		t.Fatalf("NewSwitchWiring: %v", err)
	}
	fx.idle, fx.switcher, fx.wiring = rt, sw, w
	return fx
}

// swSwitchScript is the device script of one warm switch from -> to.
func swSwitchScript(t *testing.T, from, to string) []switchCall {
	t.Helper()
	fm, fc := swPin(from)
	tm, tc := swPin(to)
	tr := device.TransitionResult{Status: statusReady(to, tm, tc, false)}
	return []switchCall{
		{response: wireOK(t, statusReady(from, fm, fc, false))},
		{response: wireOK(t, tr)},
		{response: wireOK(t, statusReady(to, tm, tc, false))},
	}
}

// swRelease is the release row of a standing demand (profile: null).
func swRelease(id string) wire.ProfileDemand {
	return wire.ProfileDemand{
		DemandID: id, Entry: swEntry, Profile: nil,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 1_730_000_200,
	}
}

// TestWiringIdleReturnFiresAtGraceDespitePhantomTraffic: the idle-return rule
// (ProfilePolicy.IdleReturn -> Switcher.Run) fires at the grace with NO demand
// required, through the real INV-execution-17 clock — and doomed phantom
// dispatch spam never refreshes that clock.
//
// MUTATION: if the wiring counted phantom observations as activity, idleFor
// would stay below the grace and the switch would never fire here.
func TestWiringIdleReturnFiresAtGraceDespitePhantomTraffic(t *testing.T) {
	fx := newWireFixture(t, lifecyclePreempt75, swSwitchScript(t, "model-small", "model-chat")...)
	t0 := fx.clock.Now()
	fx.idle.Observe(slot.ActivityNotice{
		JobID: "jobA", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: t0,
	})
	// 290s of doomed dispatch spam (the mg3 starve attempt).
	for i := 0; i < 29; i++ {
		fx.clock.Advance(10 * time.Second)
		fx.idle.Observe(slot.ActivityNotice{
			JobID: "spam", Kind: slot.ActivityPhantom, Phase: slot.PhaseActivityPreflight, At: fx.clock.Now(),
		})
	}
	fx.clock.Advance(9 * time.Second) // t0+299s: one second before the grace
	if receipt, err := fx.wiring.Tick(context.Background(), "model-small"); err != nil || receipt.Target != "" {
		t.Fatalf("Tick at grace-1s: receipt=%+v err=%v, want stay", receipt, err)
	}
	if n := len(fx.channel.lines); n != 0 {
		t.Fatalf("device calls before the grace: %v, want none", fx.channel.lines)
	}
	fx.clock.Advance(time.Second) // t0+300s: the grace expires
	receipt, err := fx.wiring.Tick(context.Background(), "model-small")
	if err != nil {
		t.Fatalf("Tick at grace: %v", err)
	}
	if receipt.Target != "model-chat" {
		t.Errorf("idle-return target %q, want the anchor %q", receipt.Target, "model-chat")
	}
	if n := len(fx.channel.lines); n != 3 {
		t.Errorf("device calls %v, want the 3-call switch transaction", fx.channel.lines)
	}
}

// TestWiringDemandAtGraceExpiryTargetsDemandNeverAnchor: INV-execution-18's
// precedence — with preemption disabled and a standing unmet named demand,
// at grace expiry the DEMAND's profile is the switch target while the demand
// stands; the anchor return happens only with NO demand.
//
// MUTATION: a wiring that fell back to IdleReturn at expiry would target the
// model-chat anchor here — this assertion breaks byte for byte.
func TestWiringDemandAtGraceExpiryTargetsDemandNeverAnchor(t *testing.T) {
	fx := newWireFixture(t, 0, /* preemption disabled: only the grace fires */
		swSwitchScript(t, "model-small", "agentcpm")...)
	t0 := fx.clock.Now()
	fx.idle.Observe(slot.ActivityNotice{
		JobID: "jobA", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: t0,
	})
	fx.clock.Advance(10 * time.Second)
	fx.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	fx.clock.Advance(289 * time.Second) // t0+299s
	if receipt, err := fx.wiring.Tick(context.Background(), "model-small"); err != nil || receipt.Target != "" {
		t.Fatalf("Tick at grace-1s with a standing demand: receipt=%+v err=%v, want stay", receipt, err)
	}
	fx.clock.Advance(time.Second) // t0+300s: the grace expires
	receipt, err := fx.wiring.Tick(context.Background(), "model-small")
	if err != nil {
		t.Fatalf("Tick at grace: %v", err)
	}
	if receipt.Target != "agentcpm" {
		t.Errorf("grace-expiry target %q, want the DEMAND's profile %q (never the anchor)", receipt.Target, "agentcpm")
	}
}

// TestDemandPreemptionFromStructuralFallback: the structural config seam
// (INV-execution-18's timing value). An ABSENT source falls back to the
// documented 75s default (the compile-compat path); a PRESENT source reads
// through verbatim — its 0 is the DISABLED value and is never folded back
// into the default (INV-config-15: "a silent policy default would make 'off'
// unexpressible") — and out-of-range values error, never clamp.
//
// MUTATION: folding a present 0 into 75s breaks the disabled assertion.
func TestDemandPreemptionFromStructuralFallback(t *testing.T) {
	type withSource struct{ seconds int }
	// preemptSource is structural: a wrapper that carries the method.
	source := func(secs int) any {
		return demandPreemptionStub{secs: secs}
	}
	cases := []struct {
		name string
		src  any
		want time.Duration
		bad  bool
	}{
		{"nil source falls back to the default", nil, DefaultDemandPreemption, false},
		{"type without the reader falls back to the default", withSource{}, DefaultDemandPreemption, false},
		{"reader absent-key default passes through", source(75), 75 * time.Second, false},
		{"present 0 is disabled, never the default", source(0), 0, false},
		{"upper bound passes", source(3600), 3600 * time.Second, false},
		{"above range errors", source(3601), 0, true},
		{"negative errors", source(-1), 0, true},
	}
	for _, tc := range cases {
		got, err := DemandPreemptionFrom(tc.src)
		if tc.bad {
			if err == nil {
				t.Errorf("%s: accepted %v, want a range error", tc.name, tc.src)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

// demandPreemptionStub is a config source carrying the structural reader.
type demandPreemptionStub struct{ secs int }

func (d demandPreemptionStub) DemandPreemptionSeconds() int { return d.secs }

// lifecyclePreempt75 is the documented default bound (INV-execution-18).
const lifecyclePreempt75 = 75 * time.Second

// TestWiringRecoveryClearsLatchAndReenablesSwitching: the latch/recovery
// integration (INV-execution-10). A latched switch failure refuses within its
// backoff; the finished-owner terminal recovery then applies the latch's two
// clear conditions from the SAME demand view — with the demand released, the
// latch clears AT the recovery and switching proceeds again well within the
// backoff (the clear, not the expiry, re-enabled it).
//
// MUTATION: a recovery that does not clear the latch leaves the second switch
// refused (switch_latched) and this test fails on the device-call count.
func TestWiringRecoveryClearsLatchAndReenablesSwitching(t *testing.T) {
	fx := newWireFixture(t, lifecyclePreempt75)
	fx.latch.Fail(fx.clock.Now())
	fx.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	fx.clock.Advance(80 * time.Second) // past the preemption delay
	_, err := fx.wiring.Tick(context.Background(), "model-small")
	if !IsRefusalCode(err, CodeSwitchLatched) {
		t.Fatalf("Tick while latched: err %v, want %s", err, CodeSwitchLatched)
	}
	if n := len(fx.channel.lines); n != 0 {
		t.Fatalf("device calls while latched: %v, want none", fx.channel.lines)
	}
	// The failed demand is moot (the job left) — then the recovery runs.
	fx.idle.Demand(swRelease("d1"))
	if err := fx.wiring.RecoverTerminal(TerminalRecoveryInput{
		Requester: "job-owner", RetainedOwner: "job-owner",
		DurablyFinished: true, OutcomeFailed: true, IdleHandshakeOK: false,
		WatchdogEnabled: true, FrozenProfile: "model-small", RelaunchProfile: "model-small",
	}); err != nil {
		t.Fatalf("RecoverTerminal: %v", err)
	}
	if fx.latch.Latched() {
		t.Fatal("latch still latched after the recovery cleared it (no demand remains)")
	}
	// A new demand switches within the still-open backoff (10-minute latch,
	// minutes elapsed): only the CLEAR re-enabled this.
	fx.clock.Advance(80 * time.Second)
	fx.channel.calls = append(fx.channel.calls, swSwitchScript(t, "model-small", "agentcpm")...)
	fx.idle.Demand(queueDemandRow("d2", "agentcpm", 3))
	fx.clock.Advance(80 * time.Second)
	receipt, err := fx.wiring.Tick(context.Background(), "model-small")
	if err != nil {
		t.Fatalf("Tick after the recovery clear: %v", err)
	}
	if receipt.Target != "agentcpm" || len(fx.channel.lines) != 3 {
		t.Errorf("post-recovery switch: target=%q device calls %v, want agentcpm via the 3-call transaction",
			receipt.Target, fx.channel.lines)
	}
}

// TestWiringRestartDoesNotDoubleFireSwitch: a restarted actor (all in-memory
// state gone — clock, demand anchors, latch) must not double-fire a switch
// that already completed. Decision layer: the redelivered demand names the
// ALREADY-LOADED profile — satisfied, no pressure, the fresh clock has no
// grace to expire — so no transaction starts (zero device calls).
// Transaction layer: even a re-presented switch to the identity-matched
// loaded profile is the idempotent no-op (no Select sent).
//
// MUTATION: a restart that replays the pre-restart decision would hit the
// exhausted device script (any call fails and is recorded).
func TestWiringRestartDoesNotDoubleFireSwitch(t *testing.T) {
	// Phase A: the original switch completed before the restart.
	first := newWireFixture(t, lifecyclePreempt75, swSwitchScript(t, "model-small", "agentcpm")...)
	first.clock.Advance(80 * time.Second)
	first.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	first.clock.Advance(80 * time.Second)
	if receipt, err := first.wiring.Tick(context.Background(), "model-small"); err != nil || receipt.Target != "agentcpm" {
		t.Fatalf("pre-restart switch: receipt=%+v err=%v", receipt, err)
	}

	// Phase B: the restart — fresh wiring over the same device state; the
	// queue redelivers the standing demand row (deterministic demand id), now
	// naming the loaded profile.
	restarted := newWireFixture(t, lifecyclePreempt75) // zero scripted calls
	restarted.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	receipt, err := restarted.wiring.Tick(context.Background(), "agentcpm")
	if err != nil || receipt.Target != "" {
		t.Fatalf("post-restart Tick: receipt=%+v err=%v, want stay (satisfied demand, fresh clock)", receipt, err)
	}
	if n := len(restarted.channel.lines); n != 0 {
		t.Fatalf("post-restart device calls %v, want none (no double-fire)", restarted.channel.lines)
	}

	// Phase C: the idempotent transaction layer — a forced re-present of the
	// completed switch is the already-loaded no-op (one status, no select).
	model, ctxTokens := swPin("agentcpm")
	restarted.channel.calls = append(restarted.channel.calls, switchCall{
		response: wireOK(t, statusReady("agentcpm", model, ctxTokens, false)),
	})
	receipt, err = restarted.switcher.Run(context.Background(), "agentcpm", SwitchEvidence{Owner: swOwner})
	if err != nil {
		t.Fatalf("re-presented switch: %v", err)
	}
	if !receipt.AlreadyLoaded {
		t.Errorf("re-presented switch receipt %+v, want the idempotent already-loaded no-op", receipt)
	}
	if n := len(restarted.channel.lines); n != 1 {
		t.Errorf("device calls %v, want exactly the one status (never a second select)", restarted.channel.lines)
	}
}

// TestWiringColdPathConsultsColdStartGate: the not-idle refusal is the cold-
// start path (INV-execution-10) — the refusal flows into the ColdStart
// evidence gate and its verdict is typed evidence. Unproven evidence denies
// BY NAME with no relaunch; a complete evidence set relaunches the frozen
// profile; a reachable-but-busy endpoint is denied (cold start is for
// reachability=false only).
func TestWiringColdPathConsultsColdStartGate(t *testing.T) {
	// Denied: the endpoint is unobservable and the fallback demand unproven.
	fx := newWireFixture(t, lifecyclePreempt75,
		switchCall{transport: errors.New("control channel down")})
	fx.coldIn = ColdStartInput{Reachable: false, RegisteredLocalCards: []string{"GPU-a"}}
	fx.clock.Advance(80 * time.Second)
	fx.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	fx.clock.Advance(80 * time.Second)
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatal("Tick on an unobservable endpoint: want the not-idle refusal")
	}
	if len(fx.launched) != 0 {
		t.Fatalf("cold relaunch %v with unproven evidence, want none", fx.launched)
	}
	found := false
	for _, line := range fx.logged {
		if strings.Contains(line, "cold_start") && strings.Contains(line, "outcome=denied") &&
			strings.Contains(line, "code=cold_start_denied") {
			found = true
		}
	}
	if !found {
		t.Errorf("cold-path denial evidence missing in %q", fx.logged)
	}

	// Allowed: the full positive evidence set relaunches the frozen profile.
	full := ColdStartInput{
		Reachable:            false,
		FallbackDemand:       DemandRow{Unit: "unit-a", JobID: "job-a", LiveOwnerProof: "pid-1", Eligible: true},
		RegisteredLocalCards: []string{"GPU-a"},
		LocalCards:           map[string]string{"GPU-a": "lease-1"},
	}
	fxrb := newWireFixture(t, lifecyclePreempt75,
		switchCall{transport: errors.New("control channel down")})
	fxrb.coldIn = full
	fxrb.clock.Advance(80 * time.Second)
	fxrb.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	fxrb.clock.Advance(80 * time.Second)
	if _, err := fxrb.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatal("Tick on an unobservable endpoint: want the not-idle refusal")
	}
	if len(fxrb.launched) != 1 || fxrb.launched[0] != "model-small" {
		t.Errorf("cold relaunch %v, want the frozen profile %q relaunched once", fxrb.launched, "model-small")
	}

	// Reachable-but-busy: denied (cold start is for reachability=false only).
	busy := newWireFixture(t, lifecyclePreempt75,
		switchCall{response: wireOK(t, statusReady("model-small", fxModel, fxContext, true))})
	busy.coldIn = ColdStartInput{Reachable: true}
	busy.clock.Advance(80 * time.Second)
	busy.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	busy.clock.Advance(80 * time.Second)
	if _, err := busy.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatal("Tick on a busy endpoint: want the not-idle refusal")
	}
	if len(busy.launched) != 0 {
		t.Errorf("cold relaunch %v on a reachable endpoint, want none", busy.launched)
	}
}

// TestNewSwitchWiringEnforcesConstructionOwnership: construction binds one
// switcher to one entry's serial actor (P3's review residual — ownership was
// enforced at Run only). A missing seam is a construction error; a switcher
// bound to another entry or owner is refused, never silently adopted.
func TestNewSwitchWiringEnforcesConstructionOwnership(t *testing.T) {
	rt, err := NewIdleRuntime(ProfilePolicy{Anchor: "model-chat", IdleGrace: time.Minute},
		lifecyclePreempt75, time.Now, func(string) {})
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}
	latch := NewSwitchLatch(0)
	mk := func(entry, owner string) *Switcher {
		sw, err := NewSwitcher(SwitcherOptions{
			Entry: entry, Owner: owner, Registered: swTargets(),
			Control: device.Client{Ch: &fakeSwitchChannel{}}, Latch: latch,
			Now: time.Now, Report: func(string, string) {}, Log: func(string) {},
		})
		if err != nil {
			t.Fatalf("NewSwitcher: %v", err)
		}
		return sw
	}
	base := SwitchWiringOptions{
		Entry: swEntry, Owner: swOwner, Idle: rt, Switcher: mk(swEntry, swOwner), Latch: latch,
		Running: func() string { return "" }, Claims: func() []string { return nil },
		ColdEvidence: func() ColdStartInput { return ColdStartInput{} },
		ColdLaunch:   func(string) error { return nil },
		Now:          time.Now, Log: func(string) {},
	}
	if _, err := NewSwitchWiring(base); err != nil {
		t.Fatalf("NewSwitchWiring(valid): %v", err)
	}
	broken := map[string]func(*SwitchWiringOptions){
		"entry":         func(o *SwitchWiringOptions) { o.Entry = "" },
		"owner":         func(o *SwitchWiringOptions) { o.Owner = "" },
		"idle":          func(o *SwitchWiringOptions) { o.Idle = nil },
		"switcher":      func(o *SwitchWiringOptions) { o.Switcher = nil },
		"latch":         func(o *SwitchWiringOptions) { o.Latch = nil },
		"running":       func(o *SwitchWiringOptions) { o.Running = nil },
		"claims":        func(o *SwitchWiringOptions) { o.Claims = nil },
		"cold evidence": func(o *SwitchWiringOptions) { o.ColdEvidence = nil },
		"cold launch":   func(o *SwitchWiringOptions) { o.ColdLaunch = nil },
		"now":           func(o *SwitchWiringOptions) { o.Now = nil },
		"log":           func(o *SwitchWiringOptions) { o.Log = nil },
		"foreign owner switcher": func(o *SwitchWiringOptions) {
			o.Switcher = mk(swEntry, "actor-other")
		},
		"foreign entry switcher": func(o *SwitchWiringOptions) {
			o.Switcher = mk("remote-other", swOwner)
		},
	}
	for name, breakIt := range broken {
		opts := base
		breakIt(&opts)
		if _, err := NewSwitchWiring(opts); err == nil {
			t.Errorf("NewSwitchWiring with broken %s: accepted, want a construction error", name)
		}
	}
}

// TestWiringIdentityReanchorOnlyOnRealPhysicalChange: the activity identity
// re-anchor (PLAN §2.4's "physical identity change") fires ONLY on a real
// physical identity change after the first observation. The first Tick only
// synchronizes (a restart's fresh clock is never re-anchored by it); a
// repeated identical identity is quiet; a positively-observed change — a
// different name, or an identity appearing/disappearing — re-anchors exactly
// once per change.
//
// MUTATION: an always-firing guard (the review's Finding-1a — key/profile
// flips) starves the idle return by re-anchoring the clock every cycle; the
// exact counts below break.
func TestWiringIdentityReanchorOnlyOnRealPhysicalChange(t *testing.T) {
	fx := newWireFixture(t, lifecyclePreempt75)
	count := func() int {
		n := 0
		for _, l := range fx.logged {
			if strings.Contains(l, "phase=identity") {
				n++
			}
		}
		return n
	}
	tick := func(loaded string) {
		t.Helper()
		if _, err := fx.wiring.Tick(context.Background(), loaded); err != nil {
			t.Fatalf("Tick(%q): %v", loaded, err)
		}
	}
	fx.clock.Advance(10 * time.Second)
	tick("model-small") // first observation: sync only
	if n := count(); n != 0 {
		t.Fatalf("first observation re-anchored (%d phase=identity lines, want 0)", n)
	}
	tick("model-small") // same identity: quiet
	if n := count(); n != 0 {
		t.Fatalf("same-identity observation re-anchored (%d, want 0)", n)
	}
	tick("agentcpm") // real physical change
	if n := count(); n != 1 {
		t.Fatalf("real identity change: %d phase=identity lines, want 1", n)
	}
	tick("agentcpm")
	if n := count(); n != 1 {
		t.Fatalf("same identity after the change: %d, want 1 (quiet)", n)
	}
	tick("")         // positively unloaded: a physical change too
	tick("agentcpm") // positively loaded again
	if n := count(); n != 3 {
		t.Fatalf("identity appearing/disappearing: %d phase=identity lines, want 3 (one per change)", n)
	}
}

// TestWiringSwitchSuccessReanchorsGrace: a verified switch is REAL activity
// (PLAN §2.4) — the idle grace re-anchors at the receipt, so the freshly
// loaded profile is not immediately idle-returned.
//
// MUTATION: without the receipt's clock refresh the second Tick sees
// idleFor >= grace with a satisfied demand, idle-returns to the anchor and
// issues a second transaction — the call-count assertion breaks.
func TestWiringSwitchSuccessReanchorsGrace(t *testing.T) {
	fx := newWireFixture(t, lifecyclePreempt75, swSwitchScript(t, "model-small", "agentcpm")...)
	t0 := fx.clock.Now()
	fx.idle.Observe(slot.ActivityNotice{
		JobID: "jobA", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: t0,
	})
	fx.clock.Advance(400 * time.Second) // idleFor already past the 300s grace
	fx.idle.Demand(queueDemandRow("d1", "agentcpm", 3))
	fx.clock.Advance(75 * time.Second) // unmetFor reaches the preemption delay
	receipt, err := fx.wiring.Tick(context.Background(), "model-small")
	if err != nil || receipt.Target != "agentcpm" {
		t.Fatalf("demand switch: receipt=%+v err=%v", receipt, err)
	}
	// The next observation: demand satisfied, nothing running — stay.
	receipt, err = fx.wiring.Tick(context.Background(), "agentcpm")
	if err != nil || receipt.Target != "" {
		t.Fatalf("post-switch Tick: receipt=%+v err=%v, want stay (the receipt re-anchored the grace)", receipt, err)
	}
	if n := len(fx.channel.lines); n != 3 {
		t.Errorf("device calls %v, want exactly the one 3-call transaction (no idle-return thrash)", fx.channel.lines)
	}
}
