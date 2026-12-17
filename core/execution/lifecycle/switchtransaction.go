package lifecycle

// The remote profile switch transaction (INV-execution-19; the device-b port's P3,
// core/execution/PLAN.md §2.2-1). The remote entry's serial actor is the
// ONLY switcher (INV-execution-9's serial actor, one per entry): one
// transaction at a time, offers answered busy/hold for its whole span by the
// actor's serial boundary.
//
// The transaction is host-side only. The device-side atomic transition —
// refuse-when-busy, the KV save/restore receipts, the atomic selection write
// and the rollback reaching the failed phase — is the device pack's
// (installer/device-b's Transition semantics); this file CALLS it through the typed
// control wire (installer/device-b's client.Client) and never writes device state
// directly. Host-side it owns: the precondition adjudication (each gap refused
// BY NAME), the flip call, the post-verify (a FRESH status whose identity
// matches the registry pin), the profile.state re-report, the compensating
// rollback on a post-flip verification failure, and the 60s failure latch
// (recovery.go's SwitchLatch — extended, never duplicated — with its two clear
// conditions).
//
// A switch is never execution authority: dispatch still requires the INV-
// queue-14 hold to clear on the EXACT reported profile (queue/namedmodel.go's
// fail-closed comparison).
//
// INV-execution-5 reconciliation (PLAN §2.3): runtime.grant is NOT extended to
// remote endpoints. A lease-free frozen endpoint's flip authority is the
// serial actor's exclusive entry ownership + positive idle evidence + the
// INV-execution-12 policy — there is no grant identity for a device that holds
// no lease. The arbiter owns local cards only (INV-execution-9).

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/device"
)

// Typed refusal codes: additions to the execution plane's closed vocabulary
// (hostram.go). Each names one INV-execution-19 precondition or verification
// gap; the message names the exact missing evidence (INV-config-4's
// discipline applied to execution).
const (
	// CodeSwitchNotOwner: the caller is not the entry's serial actor. The
	// serial actor is the ONLY switcher (INV-execution-19).
	CodeSwitchNotOwner = "switch_not_owner"
	// CodeSwitchRunningJob: a job is running on the entry — a switch
	// requires no running job on the entry.
	CodeSwitchRunningJob = "switch_running_job"
	// CodeSwitchUnresolvedOwnership: unresolved ownership claims are open on
	// the entry (_remote_profile_control.py's _admitted semantics): unknown
	// or unproven ownership is never a switch authority.
	CodeSwitchUnresolvedOwnership = "switch_unresolved_ownership"
	// CodeSwitchNotIdle: the endpoint is not POSITIVELY idle (a fresh
	// device status reports busy or not-ready, or none can be obtained).
	// A stopped endpoint is the cold-start path (INV-execution-10), never a
	// warm switch. Absence of evidence never reads idle.
	CodeSwitchNotIdle = "switch_not_idle"
	// CodeSwitchUnknownProfile: the demanded target is not a registered
	// profile of the entry (INV-config-8 `profiles`): an unregistered name
	// is never selected blind.
	CodeSwitchUnknownProfile = "switch_unknown_profile"
	// CodeSwitchIdentityMismatch: the physical identity does not match the
	// registered pin (profile + model + context): pre-flip this is registry
	// drift (refused, never "fixed" by a blind re-select); post-flip it is a
	// failed post-verify (the compensating rollback runs and the failure
	// latches).
	CodeSwitchIdentityMismatch = "switch_identity_mismatch"
)

// SwitchControl is the device control seam the transaction flips through —
// a device-runtime adapter's client satisfies it structurally (the real wire,
// strict response validation). Narrow on purpose: the transaction reads status
// and selects profiles; start/stop and lifecycle are the device pack's and the
// recovery machinery's verbs.
type SwitchControl interface {
	Status(ctx context.Context) (device.Status, error)
	Select(ctx context.Context, profile string) (device.TransitionResult, error)
}

// SwitchTarget is one registered profile's pinned identity (INV-config-14),
// marshaled from the registry's slot profiles (config.Slot.Profiles — the one
// named reader) by SwitchTargetsFrom. The post-verify matches the device's
// reported identity against exactly these pins. The pinned BINARY is the
// device's own positive argv attestation: every returned device status proves
// the process owns the pinned model and binary (the device pack refuses a
// status otherwise), and the wire body carries no binary field — so the host
// match covers the fields the wire carries (profile + model + context) and
// rests the binary half on that attestation (named split, P2's boundary).
type SwitchTarget struct {
	// Model is the pinned model artifact path (the profile's `model`).
	Model string
	// ContextTokens is the pinned context size (the profile's `context_tokens`).
	ContextTokens int
}

// SwitchTargetsFrom marshals the registry's registered profile set into the
// transaction's pinned identities (names preserved verbatim — opaque
// identities, INV-config-5).
func SwitchTargetsFrom(profiles map[string]*config.Profile) map[string]SwitchTarget {
	out := make(map[string]SwitchTarget, len(profiles))
	for name, p := range profiles {
		if p == nil {
			continue
		}
		out[name] = SwitchTarget{Model: p.Model(), ContextTokens: p.ContextTokens()}
	}
	return out
}

// ClaimEvidenceTTL is the bounded staleness window of open-ownership-claim
// evidence (the claims reaper's bound below). Derivation: every dispatched
// offer is adjudicated within bounded time — the pending-observation hold
// terminates within the actor's maxObservationHold (600s,
// core/execution/slot/actor.go) and every other terminal is immediate —
// so a claim still open past this bound cannot be an offer awaiting
// adjudication: it is STALE EVIDENCE, reaped BY NAME and logged. Without the
// bound, one claim whose terminal never landed refuses every later switch
// until process restart (the 2026-10-30 remote-device-a
// switch_unresolved_ownership class): a latched or leaked claim must never
// freeze the actor forever (the INV-execution-10 latch rule's twin).
const ClaimEvidenceTTL = 15 * time.Minute

// ClaimReapNotice is the typed log evidence of one reaped stale claim
// (ClaimEvidenceTTL's named-evidence discipline — a reap is loud, never a
// silent drop): `claims_reaped job=<id> age_s=<g> ttl_s=<g>`.
type ClaimReapNotice struct {
	// Job is the reaped claim's job id.
	Job string
	// Age is how long the claim had been continuously open at the reap.
	Age time.Duration
	// TTL is the bound that authorized the reap.
	TTL time.Duration
}

// Line renders the structured, greppable evidence line.
func (n ClaimReapNotice) Line() string {
	return fmt.Sprintf("claims_reaped job=%s age_s=%g ttl_s=%g",
		n.Job, n.Age.Seconds(), n.TTL.Seconds())
}

// ClaimsReaper is the bounded staleness adjudicator of open-ownership-claim
// evidence (INV-execution-19's CodeSwitchUnresolvedOwnership precondition).
// It ages each claim name from its FIRST observation and reaps names older
// than the TTL — monotonic across absences, so a claim that keeps being
// re-observed (an intermittent re-offer of one queued job) cannot stay young
// forever and freeze the switch; a name absent from the evidence for a full
// TTL is evicted (a later claim is plausibly a NEW dispatch and earns a fresh
// window) and the bookkeeping stays bounded. Aging is evidence adjudication,
// not state repair: the reaper never hides a stale claim — the reap is
// reported (ClaimReapNotice) and the underlying missing terminal stays a
// defect at its own owner. Safe for concurrent use.
type ClaimsReaper struct {
	mu    sync.Mutex
	ttl   time.Duration
	first map[string]time.Time
}

// NewClaimsReaper builds the reaper with the given TTL; 0 selects
// ClaimEvidenceTTL (a negative TTL is the same default — a bound is always
// active, never unbounded evidence).
func NewClaimsReaper(ttl time.Duration) *ClaimsReaper {
	if ttl <= 0 {
		ttl = ClaimEvidenceTTL
	}
	return &ClaimsReaper{ttl: ttl, first: map[string]time.Time{}}
}

// Filter adjudicates one observed claims set at now and splits it into the
// FRESH names (still open ownership evidence — authority to refuse) and the
// REAPED stale ones (older than the TTL; returned as named notices for the
// caller to log). Fresh is sorted for deterministic refusal messages.
func (r *ClaimsReaper) Filter(now time.Time, names []string) (fresh []string, reaped []ClaimReapNotice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	present := make(map[string]bool, len(names))
	for _, n := range names {
		if n == "" {
			continue // never a claim identity (fail closed at its producer)
		}
		present[n] = true
		seen, known := r.first[n]
		if !known {
			r.first[n] = now
			fresh = append(fresh, n)
			continue
		}
		age := now.Sub(seen)
		if age > r.ttl {
			reaped = append(reaped, ClaimReapNotice{Job: n, Age: age, TTL: r.ttl})
			continue
		}
		fresh = append(fresh, n)
	}
	for n, seen := range r.first {
		if !present[n] && now.Sub(seen) > r.ttl {
			delete(r.first, n)
		}
	}
	sort.Strings(fresh)
	return fresh, reaped
}

// SwitchEvidence is the actor-side positive evidence one transaction requires.
// It is typed evidence adjudicated purely (the ColdStartInput precedent): a
// callable or a claim is not authority — the presenting actor names itself and
// the entry's own state, and every gap refuses BY NAME. The latch clear-
// condition evidence (NoDemand / LoadedSatisfies) comes from the actor's own
// demand view (the IdleRuntime): the latch clears only there (INV-execution-10
// — a latched failure must never freeze the actor).
type SwitchEvidence struct {
	// Owner is the presenting actor's identity (must be the entry's serial
	// actor — the ONLY switcher).
	Owner string
	// RunningJob is the job running on the entry right now ("" = positively
	// none).
	RunningJob string
	// UnresolvedOwnership names open ownership claims on the entry. A switch
	// requires the empty set (unknown or unproven ownership is not authority).
	// Evidence older than ClaimEvidenceTTL is STALE and is reaped by name
	// (ClaimsReaper) — a claim whose terminal can no longer be pending is
	// never a switch authority and never a permanent freeze.
	UnresolvedOwnership []string
	// NoDemand: no standing named-profile demand remains (latch clear
	// condition 1).
	NoDemand bool
	// LoadedSatisfies: the loaded profile already satisfies the request
	// (latch clear condition 2).
	LoadedSatisfies bool
}

// SwitchReceipt is the retained transaction evidence (PLAN §2.2-1: receipts
// are retained). It is populated on success AND failure — the KV save/restore
// receipts of the flip and the outcome of the compensating rollback survive
// the error return for explicit reconciliation.
type SwitchReceipt struct {
	// Target is the demanded registered profile.
	Target string
	// Previous is the positively-observed selection before the flip (the
	// rollback target).
	Previous string
	// AlreadyLoaded: the target was already loaded and identity-matched —
	// the idempotent no-op (P2's idempotent select); no flip was sent.
	AlreadyLoaded bool
	// KVSave / KVRestore are the device's transition receipts of the flip
	// (nil when the device produced none).
	KVSave    *device.SaveReceipt
	KVRestore *device.RestoreReceipt
	// Verified is the identity-matched post-verify status (zero on failure).
	Verified device.Status
	// RollbackAttempted / RollbackOK record the compensating rollback after
	// a post-flip verification failure (INV-execution-19).
	RollbackAttempted bool
	RollbackOK        bool
}

// switchEvidenceFacts renders the evidence a switch was adjudicated on (the
// running job and the unresolved ownerships) so a refusal is never opaque: the
// journal names the job that held the entry. Empty facts render empty.
func switchEvidenceFacts(ev SwitchEvidence) string {
	return fmt.Sprintf("entry_owner=%s running_job=%q unresolved=%d", ev.Owner, ev.RunningJob, len(ev.UnresolvedOwnership))
}

// SwitchNotice is the typed log evidence of one transaction outcome (one line
// per outcome — the package's evidence discipline).
type SwitchNotice struct {
	// Profile / Previous name the target and the observed previous selection.
	Profile  string
	Previous string
	// Phase is the closed outcome: verified | already_loaded | refused |
	// failed | rolled_back.
	Phase string
	// Code is the typed refusal/failure code ("" on success).
	Code string
	// Facts are the decision's evidence at the moment of the outcome — the
	// running job that refused a switch, the endpoint state that refused idle,
	// the unresolved ownerships. They are rendered only when set, so the
	// success lines stay unchanged and a refusal is never opaque: the
	// 2026-12-10 wedge was a switch refused code=switch_running_job that the
	// journal could not say WHICH job held the entry. Empty on success.
	Facts string
}

// Line renders the structured, greppable evidence line:
// `switch_transaction profile=model-small previous=model-chat phase=verified code=` — and,
// for a refusal, the decision's facts: `… phase=refused code=… running_job=…
// unresolved=[…]`. Facts are the reason a switch was refused, rendered only
// when present so a success line never carries them.
func (n SwitchNotice) Line() string {
	if n.Facts == "" {
		return fmt.Sprintf("switch_transaction profile=%s previous=%s phase=%s code=%s",
			n.Profile, n.Previous, n.Phase, n.Code)
	}
	return fmt.Sprintf("switch_transaction profile=%s previous=%s phase=%s code=%s %s",
		n.Profile, n.Previous, n.Phase, n.Code, n.Facts)
}

// rolledBackCode renders the greppable outcome code of a post-flip
// verification failure after the compensating rollback (P3 review residual,
// evidence precision added in P5's rework): the failure CAUSE — an
// unobservable post-verify, a NOT-READY post-verify (the endpoint answered
// but the backend is not ready), or a ready-but-mismatched identity — and the
// ROLLBACK outcome (restored vs failed) are distinguishable in the evidence
// line, while the receipt stays the authoritative record (RollbackAttempted /
// RollbackOK / Verified).
func rolledBackCode(verifyErr error, after device.Status, rollbackErr error) string {
	cause := CodeSwitchIdentityMismatch
	switch {
	case verifyErr != nil:
		cause = "switch_postverify_unobservable"
	case after.State != "ready":
		cause = "switch_postverify_not_ready"
	}
	if rollbackErr != nil {
		return cause + "_rollback_failed"
	}
	return cause + "_rolled_back"
}

// Switcher is one remote entry's switch transaction owner (INV-execution-19).
// It is constructed for exactly one entry and driven ONLY by that entry's
// serial actor (Owner is the actor's identity, checked on every run). Safe for
// concurrent use; runs serialize (one transaction at a time per entry).
type Switcher struct {
	mu         sync.Mutex
	entry      string
	owner      string
	registered map[string]SwitchTarget
	control    SwitchControl
	latch      *SwitchLatch
	claims     *ClaimsReaper
	now        func() time.Time
	report     func(entry, profile string)
	log        func(string)
}

// SwitcherOptions is the construction data (the seams and identities). Every
// seam is required: a missing clock, evidence sink, report seam, control
// channel, latch or identity is a construction error, never a silent default.
type SwitcherOptions struct {
	// Entry is the chain entry the actor owns (`remote-<name>`).
	Entry string
	// Owner is the entry's serial actor's identity (the ONLY switcher).
	Owner string
	// Registered is the entry's registered profile set with its pinned
	// identities (SwitchTargetsFrom — the registry is the only pin source).
	Registered map[string]SwitchTarget
	// Control is the device control channel (installer/device-b's client).
	Control SwitchControl
	// Latch is the switch-failure latch (recovery.go's SwitchLatch,
	// INV-execution-10). Owned per entry and shared with the actor's view.
	Latch *SwitchLatch
	// Now is the injected clock (banned idiom 7).
	Now func() time.Time
	// Report re-reports the verified loaded profile (wire.profile.state).
	Report func(entry, profile string)
	// Log is the typed evidence sink.
	Log func(string)
}

// NewSwitcher builds one entry's switcher.
func NewSwitcher(opts SwitcherOptions) (*Switcher, error) {
	if opts.Entry == "" {
		return nil, fmt.Errorf("lifecycle: switcher entry is required")
	}
	if opts.Owner == "" {
		return nil, fmt.Errorf("lifecycle: switcher owner (the entry's serial actor identity) is required")
	}
	if len(opts.Registered) == 0 {
		return nil, fmt.Errorf("lifecycle: switcher for %s registers no profile: an entry with no registered profile never switches", opts.Entry)
	}
	for name, t := range opts.Registered {
		if name == "" || t.Model == "" || t.ContextTokens <= 0 {
			return nil, fmt.Errorf("lifecycle: switcher for %s carries an invalid registered profile %q (model + positive context required)", opts.Entry, name)
		}
	}
	if opts.Control == nil {
		return nil, fmt.Errorf("lifecycle: switcher control channel is required")
	}
	if opts.Latch == nil {
		return nil, fmt.Errorf("lifecycle: switcher latch is required")
	}
	if opts.Now == nil {
		return nil, fmt.Errorf("lifecycle: switcher clock is required")
	}
	if opts.Report == nil {
		return nil, fmt.Errorf("lifecycle: switcher profile-state report seam is required")
	}
	if opts.Log == nil {
		return nil, fmt.Errorf("lifecycle: switcher evidence sink is required")
	}
	return &Switcher{
		entry:      opts.Entry,
		owner:      opts.Owner,
		registered: opts.Registered,
		control:    opts.Control,
		latch:      opts.Latch,
		claims:     NewClaimsReaper(0),
		now:        opts.Now,
		report:     opts.Report,
		log:        opts.Log,
	}, nil
}

// authorize adjudicates the preconditions BEFORE the transaction begins (no
// device call — the only state it advances is the claims reaper's evidence
// bookkeeping, on the injected clock). A refused transaction never began — it
// never touches the device and never latches (a refusal is not a failed switch;
// the latch is a failed-switch backoff, INV-execution-10). The latch gate is
// evaluated here: a latched failure refuses within its backoff unless a clear
// condition applies first (the latch must never freeze the actor).
func (s *Switcher) authorize(target string, ev SwitchEvidence) *Refusal {
	if ev.Owner != s.owner {
		return refuse(CodeSwitchNotOwner,
			"presenting actor %q is not entry %q's serial actor %q: the serial actor is the ONLY switcher (INV-execution-19)", ev.Owner, s.entry, s.owner)
	}
	if ev.RunningJob != "" {
		return refuse(CodeSwitchRunningJob,
			"job %s is running on entry %q: a switch requires no running job on the entry", ev.RunningJob, s.entry)
	}
	if len(ev.UnresolvedOwnership) > 0 {
		// Stale claim evidence is reaped BY NAME (ClaimEvidenceTTL, loud —
		// never a silent drop) and no longer refuses: a claim whose terminal
		// can no longer be pending is not open ownership and must never
		// freeze the switch forever.
		fresh, reaped := s.claims.Filter(s.now(), ev.UnresolvedOwnership)
		for _, n := range reaped {
			s.log(n.Line())
		}
		if len(fresh) > 0 {
			names := append([]string(nil), fresh...)
			sort.Strings(names)
			return refuse(CodeSwitchUnresolvedOwnership,
				"unresolved ownership %v on entry %q: unknown or unproven ownership is not a switch authority", names, s.entry)
		}
	}
	if _, ok := s.registered[target]; !ok {
		return refuse(CodeSwitchUnknownProfile,
			"profile %q is not registered on entry %q (INV-config-8 profiles): an unregistered name is never selected blind", target, s.entry)
	}
	if ok, code := s.latch.MaySwitch(s.now(), ev.NoDemand, ev.LoadedSatisfies); !ok {
		return refuse(code,
			"a switch failure is latched within its backoff (it clears when no demand remains or the loaded profile already satisfies the request, and re-opens after the backoff)")
	}
	return nil
}

// Run executes one INV-execution-19 switch transaction to the demanded
// registered profile.
//
// Phases (failure injection reaches each named one):
//
//  1. preconditions (authorize): every gap refuses BY NAME; nothing begins;
//  2. positive-idle observation: a FRESH device status (never cached), ready
//     and not busy — anything else refuses switch_not_idle;
//  3. idempotent short-circuit: already loaded AND identity-matched is the
//     no-op success (P2's idempotent select), still re-reported;
//  4. the flip: Select(target) — the device's own atomic transition with its
//     KV receipts and device-side rollback (P2's; never reimplemented here);
//  5. host-side post-verify: a FRESH status whose identity matches the
//     registry pin (profile + model + context; the pinned binary is the
//     device's positive argv attestation inside the status), then the
//     profile.state re-report;
//  6. any failure once the flip began (select error, unobservable or
//     mismatched post-verify) latches 60s (never blindly retried; the
//     SwitchLatch's two clear conditions apply) and — for a post-flip
//     verification failure — drives the compensating rollback Select back to
//     the positively-observed previous selection (P2's device rollback covers
//     only the device's own transition failures; a host-verified mismatch is
//     repaired host-side). A failure never re-reports profile.state (state is
//     never invented — the tracker re-probes).
//
// A successful switch is REAL activity (the actor's activity clock refreshes
// from the receipt — INV-execution-17's clock, wired by the actor).
func (s *Switcher) Run(ctx context.Context, target string, ev SwitchEvidence) (SwitchReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	receipt := SwitchReceipt{Target: target}
	if r := s.authorize(target, ev); r != nil {
		// A refusal is never opaque: it carries the evidence that refused it
		// (the running job, the unresolved ownerships) so the journal says WHY
		// the backend switch did not happen (2026-12-10 wedge: a switch refused
		// code=switch_running_job that the journal could not say WHICH job held
		// the entry).
		s.log(SwitchNotice{Profile: target, Phase: "refused", Code: r.Code,
			Facts: switchEvidenceFacts(ev)}.Line())
		return receipt, r
	}
	want := s.registered[target]

	// Phase 2: the positive-idle precondition (fresh, never cached).
	before, err := s.control.Status(ctx)
	if err != nil {
		// Not positively observable = positive idle is MISSING: refused
		// (absence of evidence never reads idle), never latched (nothing
		// began).
		r := refuse(CodeSwitchNotIdle,
			"endpoint %q is not positively observable (%v): positive idle is a switch precondition", s.entry, err)
		s.log(SwitchNotice{Profile: target, Phase: "refused", Code: r.Code,
			Facts: fmt.Sprintf("entry=%s status_unobservable=true running_job=%q", s.entry, ev.RunningJob)}.Line())
		return receipt, r
	}
	if before.State != "ready" || before.Busy {
		r := refuse(CodeSwitchNotIdle,
			"endpoint %q is not positively idle (state=%s busy=%v): a warm switch requires a running, positively idle endpoint; a stopped endpoint is the cold-start path (INV-execution-10)", s.entry, before.State, before.Busy)
		s.log(SwitchNotice{Profile: target, Phase: "refused", Code: r.Code,
			Facts: fmt.Sprintf("entry=%s state=%s busy=%v running_job=%q", s.entry, before.State, before.Busy, ev.RunningJob)}.Line())
		return receipt, r
	}
	receipt.Previous = before.Profile

	// Phase 3: the idempotent no-op (already loaded and identity-matched).
	if before.Profile == target {
		if verifyIdentity(before, target, want) {
			receipt.AlreadyLoaded = true
			receipt.Verified = before
			s.report(s.entry, target)
			s.log(SwitchNotice{Profile: target, Previous: before.Profile, Phase: "already_loaded"}.Line())
			return receipt, nil
		}
		// Loaded name matches but the physical identity does not match the
		// registered pin: registry drift — refused BY NAME. A blind re-select
		// would verify against the device's own registry and the mismatch
		// would repeat; drift is fixed at the registry, never by a flip.
		r := refuse(CodeSwitchIdentityMismatch,
			"loaded profile %q on %q does not match the registered pin (model %q context %d vs model %q context %d): registry drift is refused, never re-selected blind",
			target, s.entry, before.Model, before.ContextTokens, want.Model, want.ContextTokens)
		s.log(SwitchNotice{Profile: target, Previous: before.Profile, Phase: "refused", Code: r.Code,
			Facts: fmt.Sprintf("entry=%s loaded=%q running_job=%q", s.entry, before.Profile, ev.RunningJob)}.Line())
		return receipt, r
	}

	// Phase 4: the flip. From here ANY failure latches 60s (INV-execution-19:
	// a failed switch backs off; receipts are retained; never blindly retried).
	tr, err := s.control.Select(ctx, target)
	if err != nil {
		s.latch.Fail(s.now())
		s.log(SwitchNotice{Profile: target, Previous: before.Profile, Phase: "failed", Code: CodeSwitchLatched,
			Facts: fmt.Sprintf("entry=%s select_error=%q", s.entry, err.Error())}.Line())
		return receipt, fmt.Errorf("lifecycle: switch transaction to %q on %q: select failed (the device rolled its own transition back): %w", target, s.entry, err)
	}
	receipt.KVSave, receipt.KVRestore = tr.KVSave, tr.KVRestore

	// Phase 5: the host-side post-verify (a FRESH status — never the flip's
	// own receipt) and the profile.state re-report.
	after, err := s.control.Status(ctx)
	if err == nil && verifyIdentity(after, target, want) {
		receipt.Verified = after
		s.report(s.entry, target)
		s.log(SwitchNotice{Profile: target, Previous: before.Profile, Phase: "verified"}.Line())
		return receipt, nil
	}

	// Phase 6: a post-flip verification failure (mismatch or unobservable):
	// the compensating rollback restores the positively-observed previous
	// selection; the failure latches either way.
	s.latch.Fail(s.now())
	receipt.RollbackAttempted = true
	rbErr := error(nil)
	if _, rbErr = s.control.Select(ctx, before.Profile); rbErr == nil {
		receipt.RollbackOK = true
	}
	s.log(SwitchNotice{Profile: target, Previous: before.Profile, Phase: "rolled_back", Code: rolledBackCode(err, after, rbErr),
		Facts: fmt.Sprintf("entry=%s verify_err=%v rollback_ok=%v", s.entry, err, receipt.RollbackOK)}.Line())
	rollback := "rolled back to " + before.Profile
	if rbErr != nil {
		rollback = fmt.Sprintf("compensating rollback to %q failed: %v", before.Profile, rbErr)
	}
	if err != nil {
		return receipt, fmt.Errorf("lifecycle: switch transaction to %q on %q: post-verify observation failed (%v); %s",
			target, s.entry, err, rollback)
	}
	return receipt, refuse(CodeSwitchIdentityMismatch,
		"post-verify: %q reports profile %q model %q context %d, want the registered pin for %q (model %q context %d); %s",
		s.entry, after.Profile, after.Model, after.ContextTokens, target, want.Model, want.ContextTokens, rollback)
}

// verifyIdentity matches one device status against the registered pin (the
// host half of the identity match, INV-execution-19): the profile name, the
// pinned model path and the pinned context. The pinned binary is the device's
// positive argv attestation inside the status (SwitchTarget's note): a status
// that could not verify it is an error at the device, never a body here.
func verifyIdentity(st device.Status, name string, want SwitchTarget) bool {
	return st.State == "ready" && st.Profile == name &&
		st.Model == want.Model && st.ContextTokens == want.ContextTokens
}
