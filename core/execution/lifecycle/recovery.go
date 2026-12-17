package lifecycle

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// DefaultSwitchBackoff is the latched switch-failure backoff (INV-
// execution-10; config switch_backoff_secs, default 60).
const DefaultSwitchBackoff = 60 * time.Second

// StateRecoveringBackend is the terminal-recovery state of a remote slot
// (INV-execution-10): the finished owner is reclaiming its stuck backend.
const StateRecoveringBackend = "recovering_backend"

// DemandRow is one typed demand-ledger row (INV-execution-6): the resident
// unit, its job id, and a live owner proof. Unknown or unproven demand is not
// authority: nothing in this package acts on a row that is not Proven.
type DemandRow struct {
	// Unit is the resident unit the demand belongs to.
	Unit string
	// JobID is the job driving the demand.
	JobID string
	// LiveOwnerProof is the live owner proof of the demand's holder.
	LiveOwnerProof string
	// Eligible marks the demand as eligible fallback demand (INV-
	// execution-10's cold-start requirement).
	Eligible bool
}

// Proven reports whether the row is a proven eligible demand.
func (d DemandRow) Proven() bool {
	return d.Unit != "" && d.JobID != "" && d.LiveOwnerProof != "" && d.Eligible
}

// ColdStartInput is the evidence an unreachable remote backend may be
// cold-started WITHOUT waiting out the idle-grace window (INV-execution-10):
// that window protects an already-loaded backend from thrash, so the bypass
// applies only to reachability=false.
type ColdStartInput struct {
	// Reachable: the controller can reach the backend at all. Cold start
	// requires false (cannot reach at all) — reachable-but-wrong-model is a
	// loaded-backend situation and waits out the grace like every switch.
	Reachable bool
	// FallbackDemand is the proven eligible fallback demand the cold start
	// serves. Unproven demand is not authority.
	FallbackDemand DemandRow
	// RegisteredLocalCards is the complete set of registered local cards
	// (INV-config-2, built from the config registry). LocalCards carries each
	// one's busy proof: a cold start requires ALL local cards proven busy
	// ("both local cards proven busy" in the deployment's two-card shape).
	RegisteredLocalCards []string
	// LocalCards maps every registered local card to its busy proof (a live
	// lease id OR the residency busy-proof — a card occupied by its loaded
	// resident, the original's resident queue-ownership lease — G4
	// 2026-10-30; "" = not proven busy). A proof for a card outside the
	// registered set is unknown and is not authority.
	LocalCards map[string]string
	// UnresolvedOwnership names open ownership claims on the remote backend
	// (jobs whose owner is unresolved). A cold start requires none.
	UnresolvedOwnership []string
}

// ColdStart authorizes a cold start (nil) or names the exact missing evidence
// as a typed CodeColdStartDenied refusal. It never consults and never consumes
// the idle-grace window: the cold-start path bypasses it by contract.
func ColdStart(in ColdStartInput) error {
	if in.Reachable {
		return refuse(CodeColdStartDenied,
			"backend is reachable: cold start is for reachability=false only (the idle-grace window protects a loaded backend from thrash)")
	}
	if !in.FallbackDemand.Proven() {
		return refuse(CodeColdStartDenied,
			"fallback demand is unproven (resident unit + job id + live owner proof + eligibility required): unknown or unproven demand is not authority")
	}
	if len(in.RegisteredLocalCards) == 0 {
		return refuse(CodeColdStartDenied,
			"no registered local cards: a cold start requires all local cards proven busy")
	}
	registered := map[string]bool{}
	for _, c := range in.RegisteredLocalCards {
		registered[c] = true
	}
	cards := make([]string, 0, len(in.RegisteredLocalCards))
	cards = append(cards, in.RegisteredLocalCards...)
	sort.Strings(cards)
	for _, c := range cards {
		if in.LocalCards[c] == "" {
			return refuse(CodeColdStartDenied,
				"local card %q is not proven busy: a cold start requires all local cards proven busy", c)
		}
	}
	proved := make([]string, 0, len(in.LocalCards))
	for c := range in.LocalCards {
		if !registered[c] {
			proved = append(proved, c)
		}
	}
	if len(proved) > 0 {
		sort.Strings(proved)
		return refuse(CodeColdStartDenied,
			"busy proofs for unregistered cards %v: unknown demand is not authority", proved)
	}
	if len(in.UnresolvedOwnership) > 0 {
		owners := append([]string(nil), in.UnresolvedOwnership...)
		sort.Strings(owners)
		return refuse(CodeColdStartDenied,
			"unresolved ownership %v: a cold start requires no unresolved ownership", owners)
	}
	return nil
}

// SwitchLatch is the latched switch failure (INV-execution-10): a failed
// profile switch backs off switch_backoff_secs (default 60) and clears when no
// demand remains OR when the loaded profile already satisfies the request — a
// latched failure must never freeze the actor.
type SwitchLatch struct {
	mu       sync.Mutex
	backoff  time.Duration
	failedAt time.Time
	latched  bool
}

// NewSwitchLatch builds the latch with its configured backoff
// (0 = DefaultSwitchBackoff).
func NewSwitchLatch(backoff time.Duration) *SwitchLatch {
	if backoff <= 0 {
		backoff = DefaultSwitchBackoff
	}
	return &SwitchLatch{backoff: backoff}
}

// Fail records a latched switch failure at now.
func (s *SwitchLatch) Fail(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latched = true
	s.failedAt = now
}

// Latched reports whether a switch failure is currently latched.
func (s *SwitchLatch) Latched() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latched
}

// Clear applies the two latch-clear conditions (INV-execution-10) and reports
// whether the latch is clear afterwards: it clears when no demand remains (the
// failed demand is moot) or when the loaded profile already satisfies the
// request (no switch is needed).
func (s *SwitchLatch) Clear(noDemand, loadedSatisfies bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latched && (noDemand || loadedSatisfies) {
		s.latched = false
	}
	return !s.latched
}

// MaySwitch reports whether a profile switch may start at now (and the typed
// refusal code when not). An unlatched machine may switch. A latched one may
// not within its backoff (CodeSwitchLatched) — unless a clear condition
// applies first: the latch then clears and the request proceeds (the latch
// must never freeze the actor). After the backoff a retry is allowed; a new
// failure re-latches.
func (s *SwitchLatch) MaySwitch(now time.Time, noDemand, loadedSatisfies bool) (bool, string) {
	if s.Clear(noDemand, loadedSatisfies) {
		return true, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.failedAt) >= s.backoff {
		s.latched = false
		return true, ""
	}
	return false, CodeSwitchLatched
}

// TerminalRecoveryInput is the finished-owner terminal recovery evidence
// (INV-execution-10): the retained original owner of a durably finished,
// FAILED remote request reclaims its own stuck backend when the idle
// handshake fails. The recovery may only gracefully close and relaunch the
// exact frozen profile; the failed outcome itself is immutable and never
// replayed.
type TerminalRecoveryInput struct {
	// Requester is the owner asking to reclaim the backend.
	Requester string
	// RetainedOwner is the retained exclusive owner of the finished request.
	RetainedOwner string
	// DurablyFinished: the request's terminal outcome is durably recorded.
	DurablyFinished bool
	// OutcomeFailed: that recorded outcome is a failure (the reclaim case).
	OutcomeFailed bool
	// IdleHandshakeOK: the normal idle handshake succeeded (then the normal
	// path applies and no terminal recovery is due).
	IdleHandshakeOK bool
	// WatchdogEnabled: the watchdog policy entry gates this recovery.
	WatchdogEnabled bool
	// FrozenProfile is the stuck backend's exact frozen profile.
	FrozenProfile string
	// RelaunchProfile is the profile to relaunch (must equal FrozenProfile).
	RelaunchProfile string
}

// AuthorizeTerminalRecovery authorizes finished-owner terminal recovery (nil)
// or names the exact missing evidence as a typed CodeTerminalRecoveryDenied
// refusal (INV-execution-10).
func AuthorizeTerminalRecovery(in TerminalRecoveryInput) error {
	if in.RetainedOwner == "" || in.Requester != in.RetainedOwner {
		return refuse(CodeTerminalRecoveryDenied,
			"requester %q is not the retained exclusive owner %q: terminal recovery is owner-only",
			in.Requester, in.RetainedOwner)
	}
	if !in.WatchdogEnabled {
		return refuse(CodeTerminalRecoveryDenied,
			"watchdog policy entry is absent: terminal recovery is watchdog-gated")
	}
	if !in.DurablyFinished {
		return refuse(CodeTerminalRecoveryDenied,
			"request is not durably finished: live work runs on the normal path")
	}
	if !in.OutcomeFailed {
		return refuse(CodeTerminalRecoveryDenied,
			"finished request outcome is not a failure: terminal recovery reclaims only a stuck failed backend")
	}
	if in.IdleHandshakeOK {
		return refuse(CodeTerminalRecoveryDenied,
			"idle handshake succeeded: the normal idle path applies, not terminal recovery")
	}
	if in.FrozenProfile == "" || in.RelaunchProfile != in.FrozenProfile {
		return refuse(CodeTerminalRecoveryDenied,
			"relaunch profile %q is not the exact frozen profile %q: terminal recovery may only gracefully close and relaunch the exact frozen profile",
			in.RelaunchProfile, in.FrozenProfile)
	}
	return nil
}

// Recoverer executes one authorized finished-owner terminal recovery (INV-
// execution-10): gracefully close and relaunch the exact frozen profile, in
// the recovering_backend state. It carries no job surface at all — the failed
// outcome is immutable and the recovery never replays it. Physical readiness
// is NOT execution release: dispatch stays gated on the normal idle handshake
// and the atomic resource receipt.
type Recoverer struct {
	mu        sync.Mutex
	closeFn   func(profile string) error
	launchFn  func(profile string) error
	state     string
	ready     bool
	handshook bool
	receipted bool
}

// NewRecoverer builds a recoverer with its graceful-close and relaunch seams.
func NewRecoverer(closeFn, launchFn func(profile string) error) *Recoverer {
	return &Recoverer{closeFn: closeFn, launchFn: launchFn}
}

// State is the recovery state (recovering_backend while reclaiming).
func (r *Recoverer) State() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Recover runs the authorized recovery: graceful close, then relaunch of the
// EXACT frozen profile (INV-execution-10). The gates reset on every recovery —
// physical readiness is not execution release.
func (r *Recoverer) Recover(in TerminalRecoveryInput) error {
	if err := AuthorizeTerminalRecovery(in); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = StateRecoveringBackend
	r.ready = false
	r.handshook = false
	r.receipted = false
	if err := r.closeFn(in.FrozenProfile); err != nil {
		return fmt.Errorf("lifecycle: terminal recovery close of %q: %w", in.FrozenProfile, err)
	}
	if err := r.launchFn(in.FrozenProfile); err != nil {
		return fmt.Errorf("lifecycle: terminal recovery relaunch of %q: %w", in.FrozenProfile, err)
	}
	return nil
}

// Ready records the positive physical readiness proof of the relaunched
// backend (INV-execution-10). A non-positive proof is refused: readiness is
// positive or absent, never "started".
func (r *Recoverer) Ready(proven bool) error {
	if !proven {
		return refuse(CodeGateNotPositive, "physical readiness not positively proven")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready = true
	return nil
}

// IdleHandshake records the NORMAL idle handshake of the recovered backend
// (INV-execution-10: the normal idle handshake still gates dispatch).
func (r *Recoverer) IdleHandshake(proven bool) error {
	if !proven {
		return refuse(CodeGateNotPositive, "idle handshake not positively proven")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handshook = true
	return nil
}

// ResourceReceipt records the atomic resource receipt of the recovered
// backend (INV-execution-10: the atomic resource receipt still gates
// dispatch).
func (r *Recoverer) ResourceReceipt(proven bool) error {
	if !proven {
		return refuse(CodeGateNotPositive, "atomic resource receipt not positively proven")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.receipted = true
	return nil
}

// DispatchAllowed reports whether dispatch may proceed (INV-execution-10):
// physical readiness is not execution release — the normal idle handshake and
// the atomic resource receipt still gate dispatch.
func (r *Recoverer) DispatchAllowed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ready && r.handshook && r.receipted
}
