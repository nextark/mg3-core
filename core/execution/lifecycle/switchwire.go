package lifecycle

// The Decide -> Switcher.Run wiring (the device-b port's P5, PLAN.md §2.4 + §3 P5):
// one remote entry's actor-bound switch path — the transaction's CALLER that
// P3 left unwired. The decision path is exactly the landed seams, CALLED and
// never duplicated:
//
//	IdleRuntime.Observe  — the INV-execution-17 real-work activity clock
//	                       (slot/activity.go's typed vocabulary; phantom
//	                       immunity is the clock's own — the actor's Activity
//	                       seam already feeds it);
//	IdleRuntime.Demand   — the standing named-profile demand rows
//	                       (wire.ProfileDemand, INV-queue-17's feed);
//	IdleRuntime.Decide   — the pure INV-execution-12/18 decision
//	                       (ProfilePolicy.IdleReturn / Switch);
//	Switcher.Run         — the INV-execution-19 switch transaction.
//
// What this file BUILDS is the wiring itself (the missing caller):
//
//   - the latch/recovery integration (INV-execution-10): the SwitchLatch's two
//     clear conditions come from the actor's demand view on every observation
//     and at every recovery, so a latch cleared by recovery immediately
//     re-enables switching (a latched failure must never freeze the actor);
//   - the cold path on the not-idle refusal (INV-execution-10): an endpoint
//     that cannot be positively observed idle is never a warm switch — the
//     refusal flows into the ColdStart evidence gate and, when authorized,
//     the relaunch executor;
//   - the activity-clock re-anchors the landed clock does not emit itself
//     (PLAN §2.4's activity set: "physical identity change + successful
//     switch"): a verified switch receipt and an observed non-empty identity
//     change are REAL activity, so a freshly loaded profile is not
//     immediately idle-returned (and a flapping probe can never masquerade as
//     activity — only non-empty -> different non-empty refreshes);
//   - the structural config seam for INV-execution-18's timing value
//     (DemandPreemptionFrom) that compiles and behaves whether or not the
//     parallel config reader's method has landed.
//
// Owner: core/execution/lifecycle.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/execution/device"
)

// preemptSource is the structural view of the one config reader of
// `execution.demand_preemption_seconds` (INV-execution-18's timing value;
// INV-config-15's Registry.DemandPreemptionSeconds). It is STRUCTURAL on
// purpose: the wiring compiles and behaves whether or not the parallel
// config packet's reader has landed — DemandPreemptionFrom asserts it at
// runtime and falls back to the documented default when absent.
type preemptSource interface {
	DemandPreemptionSeconds() int
}

// DemandPreemptionFrom maps the config source's answer to the INV-execution-18
// preemption bound. Exact semantics (execution.md INV-execution-18: "default
// 75, range 0..3600 seconds validated; 0 disables preemption — the demand
// then waits out the grace like every switch"; INV-config-15's reader: "a
// present 0 is the DISABLED value and is read through as 0 — never folded
// back into the default"):
//
//   - source absent (nil, or its type carries no reader yet) -> the documented
//     DefaultDemandPreemption (75s) — the compile-compat fallback;
//   - source present -> the reader's value VERBATIM: its absent-key default is
//     applied at the reader, and a present 0 reads through as 0 = preemption
//     DISABLED (folding it back into the default would make "off"
//     unexpressible);
//   - a negative or out-of-range (> 3600) value is an error at the wiring
//     boundary: validated, never silently clamped.
func DemandPreemptionFrom(src any) (time.Duration, error) {
	s, ok := src.(preemptSource)
	if !ok {
		return DefaultDemandPreemption, nil
	}
	const maxSeconds = int(maxDemandPreemption / time.Second)
	secs := s.DemandPreemptionSeconds()
	if secs < 0 || secs > maxSeconds {
		return 0, fmt.Errorf("lifecycle: demand preemption %d s is outside the validated range 0..%d (INV-execution-18)", secs, maxSeconds)
	}
	return time.Duration(secs) * time.Second, nil
}

// ActorIdentity is the serial actor's switch-owner identity for one chain
// entry (INV-execution-19: the entry's serial actor is the ONLY switcher).
// The composition constructs the entry's Switcher and SwitchWiring with
// exactly this identity — construction IS the ownership binding (P3's review
// residual: ownership was enforced at Run only).
func ActorIdentity(entry string) string { return "actor-" + entry }

// DeviceControl is the device control channel the wiring composes the switch
// transaction AND the recovery paths around: the transaction's Status/Select
// (SwitchControl) plus the lifecycle verbs the finished-owner terminal recovery
// gracefully closes and relaunches through. A device-runtime adapter's client
// satisfies it structurally (the real wire).
type DeviceControl interface {
	SwitchControl
	Start(ctx context.Context) (device.TransitionResult, error)
	Stop(ctx context.Context) (device.TransitionResult, error)
}

// DefaultRecoveryVerbTimeout bounds one graceful-close / relaunch verb of the
// device-side terminal recovery (a hung device must not stall the recovery).
const DefaultRecoveryVerbTimeout = 60 * time.Second

// NewDeviceRecoverer builds the finished-owner terminal recovery executor on
// the device control channel (INV-execution-10): gracefully close, then
// relaunch the exact frozen profile. The device relaunches its own frozen
// selection — the relaunch never SELECTS a profile (Select is the switch
// transaction's verb alone); the frozen-profile identity discipline is
// enforced at the recovery's own evidence gate (AuthorizeTerminalRecovery).
func NewDeviceRecoverer(ctl DeviceControl, timeout time.Duration) *Recoverer {
	if timeout <= 0 {
		timeout = DefaultRecoveryVerbTimeout
	}
	verb := func(call func(context.Context) (device.TransitionResult, error)) func(string) error {
		return func(string) error {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_, err := call(ctx)
			return err
		}
	}
	return NewRecoverer(verb(ctl.Stop), verb(ctl.Start))
}

// ColdStartNotice is the typed log evidence of one cold-path adjudication
// (INV-execution-10's cold start on the switch transaction's not-idle
// refusal): one line per adjudication — the outcome and, when denied, the
// typed code naming the exact missing evidence.
//
// NAMING TRUTH (2026-10-31): `outcome=allowed` means "the gate allowed the
// cold start AND the wake was published to the actor" — it is NOT a relaunch
// receipt. The relaunch's own outcome is the separate `wake_recover …` line
// (wakerecover.go, the actor's recover seam: recovered | suppressed | denied
// | failed). Evidence readers must join the two lines to see what the device
// actually did.
type ColdStartNotice struct {
	// Target is the demanded profile the warm switch wanted; Frozen is the
	// positively-observed frozen profile ("" = none observed).
	Target string
	Frozen string
	// Outcome is the closed adjudication: allowed | denied | suppressed |
	// launch_failed. allowed = gate allowed + wake published (the relaunch
	// outcome is the `wake_recover …` line); suppressed = the wake was
	// dropped as fire-and-forget demand (the actor's typed wake-busy: a
	// recover already in flight or a full queue — the caller's bounded retry
	// re-drives it), not a relaunch failure; launch_failed = the wake itself
	// failed to publish.
	Outcome string
	// Code is the typed denial code ("" when allowed).
	Code string
	// Detail names the exact gap (the ColdStart refusal message or the
	// executor's error).
	Detail string
}

// Line renders the structured, greppable evidence line:
// `cold_start target=model-small frozen=model-chat outcome=denied code=cold_start_denied …`.
func (n ColdStartNotice) Line() string {
	return fmt.Sprintf("cold_start target=%s frozen=%s outcome=%s code=%s detail=%q",
		n.Target, n.Frozen, n.Outcome, n.Code, n.Detail)
}

// RecoveryNotice is the typed log evidence of one finished-owner terminal
// recovery outcome (INV-execution-10).
type RecoveryNotice struct {
	// Profile is the exact frozen profile relaunched.
	Profile string
	// Outcome is the closed outcome: recovered | denied.
	Outcome string
	// Code is the typed denial code ("" when recovered).
	Code   string
	Detail string
}

// Line renders the structured, greppable evidence line:
// `terminal_recovery profile=model-chat outcome=recovered code=`.
func (n RecoveryNotice) Line() string {
	return fmt.Sprintf("terminal_recovery profile=%s outcome=%s code=%s detail=%q",
		n.Profile, n.Outcome, n.Code, n.Detail)
}

// SwitchWiringOptions is the wiring's construction data. Every seam is
// required except Recoverer (the finished-owner terminal recovery executor —
// absent = that recovery path is refused BY NAME, never silently pretended).
type SwitchWiringOptions struct {
	// Entry is the chain entry the actor owns (`remote-<name>`).
	Entry string
	// Owner is the entry's serial actor's identity (ActorIdentity — the ONLY
	// switcher). It must equal the Switcher's construction-bound owner: the
	// wiring refuses to compose a switcher bound elsewhere.
	Owner string
	// Idle is the entry's idle/demand runtime (INV-execution-17/18).
	Idle *IdleRuntime
	// Switcher is the entry's INV-execution-19 transaction owner.
	Switcher *Switcher
	// Latch is the entry's switch-failure latch (INV-execution-10) — the same
	// instance the Switcher gates on.
	Latch *SwitchLatch
	// Running reports the job running on the entry right now ("" = positively
	// none). Positive evidence only: a live job refuses the switch BY NAME.
	Running func() string
	// Claims reports the open ownership claims on the entry (jobs whose
	// boundary is still open). A switch requires the empty set.
	Claims func() []string
	// ColdEvidence assembles the cold-start gate's positive evidence
	// (INV-execution-10). An unproven source denies the cold start BY NAME.
	ColdEvidence func() ColdStartInput
	// ColdLaunch is the cold path's relaunch executor (the actor's own wake
	// seam in production): it publishes the authenticated wake — the relaunch
	// itself is the actor's recover seam and its `wake_recover …` outcome
	// line (ColdStartNotice's naming truth) — and never selects a profile.
	ColdLaunch func(frozen string) error
	// Recoverer is the finished-owner terminal recovery executor
	// (NewDeviceRecoverer). nil = that path is refused by name.
	Recoverer *Recoverer
	// Now is the injected clock (banned idiom 7).
	Now func() time.Time
	// Log is the typed evidence sink.
	Log func(string)
}

// SwitchWiring is one remote entry's actor-bound Decide -> Switcher.Run path
// (P5). It is driven only by the entry's serial actor: Tick and
// RecoverTerminal serialize on the actor's boundary (the Switcher's own lock
// is the second line — one transaction at a time per entry, INV-execution-19).
type SwitchWiring struct {
	entry      string
	owner      string
	idle       *IdleRuntime
	sw         *Switcher
	latch      *SwitchLatch
	running    func() string
	claims     func() []string
	cold       func() ColdStartInput
	coldLaunch func(string) error
	recoverer  *Recoverer
	now        func() time.Time
	log        func(string)

	mu   sync.Mutex
	last string // the last positively-observed loaded identity ("" = positively none)
	seen bool   // an identity has been observed at least once (the first Tick only synchronizes)

	// The precondition backoff (G4, 2026-10-30): a switch_not_idle /
	// cold_start_denied cycle re-attempts at this bounded cadence, never the
	// actor's hot tick (2s x 3,740 + 3,296 refusals in one morning). The
	// refused transaction never began, so the refusal is returned as-is
	// during the window and the attempt (Run + the cold gate) happens at the
	// backoff's expiry — exponential from the base to the cap (the study's
	// rec. row 16: "back off like OfferBusy (bounded backoff, cap 5 s)").
	preFail  int
	preUntil time.Time
	preErr   error
}

// The precondition backoff's bounds (bounded exponential, cap 5s — the
// scheduling study's recommendation table row 16).
const (
	preconditionBackoffBase = 250 * time.Millisecond
	preconditionBackoffCap  = 5 * time.Second
)

// NewSwitchWiring wires one entry's switch path. The ownership binding is a
// construction invariant: the wiring refuses to compose a Switcher bound to a
// different entry or owner (construction enforces serial-actor ownership, not
// only the Run-time Owner check).
func NewSwitchWiring(opts SwitchWiringOptions) (*SwitchWiring, error) {
	if opts.Entry == "" {
		return nil, fmt.Errorf("lifecycle: switch wiring entry is required")
	}
	if opts.Owner == "" {
		return nil, fmt.Errorf("lifecycle: switch wiring owner (the entry's serial actor identity) is required")
	}
	if opts.Idle == nil || opts.Switcher == nil || opts.Latch == nil {
		return nil, fmt.Errorf("lifecycle: switch wiring for %s requires the idle runtime, the switcher and the latch", opts.Entry)
	}
	if opts.Switcher.entry != opts.Entry || opts.Switcher.owner != opts.Owner {
		return nil, fmt.Errorf("lifecycle: switch wiring for %s owned by %s refuses a switcher bound to entry %q owner %q: construction binds one switcher to one entry's serial actor (INV-execution-19)",
			opts.Entry, opts.Owner, opts.Switcher.entry, opts.Switcher.owner)
	}
	if opts.Running == nil || opts.Claims == nil {
		return nil, fmt.Errorf("lifecycle: switch wiring for %s requires the positive running-job and ownership-claim evidence seams", opts.Entry)
	}
	if opts.ColdEvidence == nil || opts.ColdLaunch == nil {
		return nil, fmt.Errorf("lifecycle: switch wiring for %s requires the cold-start evidence and relaunch seams (the cold path is on the not-idle refusal, INV-execution-10)", opts.Entry)
	}
	if opts.Now == nil {
		return nil, fmt.Errorf("lifecycle: switch wiring clock is required")
	}
	if opts.Log == nil {
		return nil, fmt.Errorf("lifecycle: switch wiring evidence sink is required")
	}
	return &SwitchWiring{
		entry:      opts.Entry,
		owner:      opts.Owner,
		idle:       opts.Idle,
		sw:         opts.Switcher,
		latch:      opts.Latch,
		running:    opts.Running,
		claims:     opts.Claims,
		cold:       opts.ColdEvidence,
		coldLaunch: opts.ColdLaunch,
		recoverer:  opts.Recoverer,
		now:        opts.Now,
		log:        opts.Log,
	}, nil
}

// Tick runs one idle-wait observation end to end (the actor's idle-wait tick,
// PLAN §2.4): the latch's clear conditions from the actor's demand view, the
// pure decision over the INV-execution-17 activity clock and the standing
// named demand (IdleRuntime.Decide), and — when the decision names a profile —
// the INV-execution-19 switch transaction with positive actor-side evidence.
//
// The returned receipt is zero when no decision fired. A refusal is returned
// as-is (a refused transaction never began; a failed one latches inside the
// transaction); the cold path runs on the not-idle refusal and its verdict is
// the typed evidence — the warm refusal stays the return value either way.
func (w *SwitchWiring) Tick(ctx context.Context, loaded string) (SwitchReceipt, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	// The precondition backoff (G4): a refused switch/cold-start cycle paces
	// its re-attempt through the bounded window below — the actor's hot tick
	// never re-drives the device while the window stands. The refusal is
	// returned as-is (a refused transaction never began).
	if w.preErr != nil && w.now().Before(w.preUntil) {
		return SwitchReceipt{}, w.preErr
	}

	// Physical identity change is REAL activity (PLAN §2.4): once an
	// identity has been observed, a CHANGED positively-observed identity
	// means the backend was physically replaced and the grace re-anchors at
	// the change. The FIRST observation only synchronizes (a restart's fresh
	// clock is never re-anchored by it); an unobservable moment never changes
	// the tracker's identity, so it can never fake a change (INV-
	// execution-17: absence of evidence is not execution).
	if w.seen && loaded != w.last {
		w.idle.Observe(slot.ActivityNotice{Kind: slot.ActivityReal, Phase: slot.PhaseActivityIdentity, At: w.now()})
	}
	w.seen = true
	w.last = loaded

	// The latch's two clear conditions (INV-execution-10) come from the
	// actor's demand view on EVERY observation — the same view the recovery
	// path consults — so a latch whose clear condition holds clears here and
	// re-enables switching immediately (a latched failure must never freeze
	// the actor).
	noDemand, loadedSatisfies := w.idle.LatchView(loaded)
	w.latch.Clear(noDemand, loadedSatisfies)

	target := w.idle.Decide(loaded)
	if target == "" {
		return SwitchReceipt{}, nil
	}
	receipt, err := w.sw.Run(ctx, target, SwitchEvidence{
		Owner:               w.owner,
		RunningJob:          w.running(),
		UnresolvedOwnership: w.claims(),
		NoDemand:            noDemand,
		LoadedSatisfies:     loadedSatisfies,
	})
	if err == nil {
		// A successful switch is REAL activity (PLAN §2.4's activity set and
		// the Run contract): the idle grace re-anchors at the receipt, so the
		// freshly loaded profile is not immediately idle-returned.
		w.idle.Observe(slot.ActivityNotice{Kind: slot.ActivityReal, Phase: slot.PhaseActivitySwitch, At: w.now()})
		w.last = target
		w.clearPrecondition()
		return receipt, nil
	}
	// INV-execution-10/19's cold path: an endpoint that cannot be positively
	// observed idle is never a warm switch ("a stopped or unobservable
	// endpoint is the cold-start path, never a warm switch"). The refusal
	// flows into the ColdStart evidence gate; the warm refusal stays the
	// return value (the warm switch did not happen).
	if IsRefusalCode(err, CodeSwitchNotIdle) {
		w.coldPath(target, loaded)
		// The measured hot loop (G4): the actor re-drove this refusal every
		// ~2s (3,740 switch_not_idle + 3,296 cold_start_denied in one
		// morning). Pace the precondition cycle: the cold gate above already
		// adjudicated; the next attempt waits out the bounded backoff.
		w.pacePrecondition(err)
	}
	return receipt, err
}

// pacePrecondition arms the bounded exponential backoff after a precondition
// refusal cycle (switch_not_idle + its cold-gate adjudication). Each
// consecutive refusal doubles the window to the cap; a success clears it.
func (w *SwitchWiring) pacePrecondition(err error) {
	w.preFail++
	shift := w.preFail - 1
	if shift > 16 {
		shift = 16 // never overflow the doubling
	}
	d := preconditionBackoffBase << shift
	if d > preconditionBackoffCap || d <= 0 {
		d = preconditionBackoffCap
	}
	w.preUntil = w.now().Add(d)
	w.preErr = err
}

// clearPrecondition resets the precondition backoff (a switch that went
// through is real progress — the next refusal starts at the base window).
func (w *SwitchWiring) clearPrecondition() {
	w.preFail = 0
	w.preUntil = time.Time{}
	w.preErr = nil
}

// coldPath adjudicates the cold-start gate on the not-idle refusal
// (INV-execution-10). The gate never consults the idle-grace window (the cold
// path bypasses it by contract); its verdict and the relaunch outcome are the
// typed evidence. The relaunch serves the device's FROZEN selection — the
// demanded profile is served by the subsequent warm switch once the endpoint
// is positively observable again.
func (w *SwitchWiring) coldPath(target, frozen string) {
	notice := ColdStartNotice{Target: target, Frozen: frozen}
	if err := ColdStart(w.cold()); err != nil {
		notice.Outcome = "denied"
		notice.Code = CodeColdStartDenied
		notice.Detail = err.Error()
		w.log(notice.Line())
		return
	}
	if err := w.coldLaunch(frozen); err != nil {
		notice.Outcome = "launch_failed"
		if errors.Is(err, slot.ErrWakeBusy) {
			// The wake was SUPPRESSED, not failed: fire-and-forget demand
			// dropped at delivery (a recover already in flight or the
			// actor's full queue) — the caller's bounded wake retry re-drives
			// it. Labeling it launch_failed would invent a relaunch failure.
			notice.Outcome = "suppressed"
		}
		notice.Detail = err.Error()
		w.log(notice.Line())
		return
	}
	notice.Outcome = "allowed"
	w.log(notice.Line())
}

// RecoverTerminal runs one authorized finished-owner terminal recovery
// (INV-execution-10) and integrates it with the switch latch: the recovery's
// relaunch is REAL activity (the grace re-anchors at the relaunch) and the
// latch's two clear conditions are re-evaluated from the actor's demand view,
// so a latch cleared by recovery immediately re-enables switching. Without a
// wired Recoverer the path is refused BY NAME.
func (w *SwitchWiring) RecoverTerminal(in TerminalRecoveryInput) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.recoverer == nil {
		err := refuse(CodeTerminalRecoveryDenied,
			"no terminal-recovery executor is wired on entry %q", w.entry)
		w.log(RecoveryNotice{Profile: in.FrozenProfile, Outcome: "denied", Code: err.Code, Detail: err.Msg}.Line())
		return err
	}
	if err := w.recoverer.Recover(in); err != nil {
		code := CodeTerminalRecoveryDenied
		if r, ok := err.(*Refusal); ok {
			code = r.Code
		}
		w.log(RecoveryNotice{Profile: in.FrozenProfile, Outcome: "denied", Code: code, Detail: err.Error()}.Line())
		return err
	}
	w.idle.Observe(slot.ActivityNotice{Kind: slot.ActivityReal, Phase: slot.PhaseActivityRecovery, At: w.now()})
	noDemand, loadedSatisfies := w.idle.LatchView(in.FrozenProfile)
	w.latch.Clear(noDemand, loadedSatisfies)
	w.last = in.FrozenProfile
	w.seen = true
	w.log(RecoveryNotice{Profile: in.FrozenProfile, Outcome: "recovered"}.Line())
	return nil
}
