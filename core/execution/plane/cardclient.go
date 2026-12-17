package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// cardClient is one local card entry's slot.ExecutionClient (INV-execution-
// 5/9): it serves the card's configured runtime SET — the resident model
// (config.Card.ResidentModelKey) plus its swappable peers
// (config.Card.SwappableModelKeys — the retired card_config.py
// `swappable_peer_units` law: "exactly one of resident_unit / these peers may
// be loaded at a time") — and materializes the LOADED backend ON DEMAND (the
// first offer's admission probe starts the backend child; "started" is never
// readiness — the fresh positive probe is, INV-execution-5/9). Which runtime
// of the set is loaded is the swap transaction (lifecycle.Manager.Swap — the
// old runtime drains and stops before the new one starts, never two resident).
//
// Load-on-demand is the composition's start trigger for the entry's TARGET
// runtime (the admitted job's persona binding, set by EnsureRuntime; the
// resident before any swap request). The Manager's start transaction still
// refuses what execution may not start on its own: a host-RAM-excluded
// resident without a proven live grant (host_ram_busy, INV-execution-6) and a
// model with no launch spec (no_launch_spec — external/reserved). Those
// refusals answer every offer busy (the queue re-offers) and stay named on
// the typed refusal recorded here; they are never papered over with a default.
//
// The job boundary's drain (Release) reports the run's positive drain WITHOUT
// unloading the resident: the model STAYS LOADED across consecutive jobs (the
// retired `_resident_actor`'s release semantics — `_slot_actor.py`'s
// `_release_resident`: "The service stays running (resident) — only stopped by
// Persona-A when it needs the GPU"). A stop is the ARBITER's decision (the flip's
// runtime.grant stop, INV-execution-5) — never the job boundary, and never
// this process's shutdown for a unit that outlives it (`shutdown` below).
type cardClient struct {
	// jobDeltaSinks is the live token delta routing for CONCURRENT runs
	// (slot.JobDeltaSink): one sink per admitted job id, so each run's deltas
	// route to its own caller and a finishing run's clear can never take a peer
	// run's sink. A card entry can serve a concurrent model (max_concurrent_jobs
	// > 1), so the single-sink DeltaSink path below is the SERIAL floor only —
	// the concurrent path is this map.
	jobDeltaSinks map[string]func(delta string)
	// deltaSink is the live token delta sink of a SERIAL run (slot.DeltaSink),
	// correct for a capacity-1 entry (the actor installs one run at a time).
	deltaSink func(delta string)
	entry     string
	card      string
	// key is the card's RESIDENT runtime key (config.Card.ResidentModelKey)
	// — Key()'s answer and the release-side restore's target.
	key string
	// serve is the entry's serve set: the resident plus its swappable peers
	// (config truth — never a caller model name).
	serve map[string]bool
	mgr   *lifecycle.Manager

	// launchMu serializes ensure bodies (one swap/spawn at a time; waiters
	// share the in-flight launch — the demand-start wire).
	launchMu sync.Mutex
	mu       sync.Mutex
	backend  *lifecycle.Backend
	// target is the runtime ensure() materializes: the admitted job's bound
	// runtime (EnsureRuntime), the resident before any swap request and at
	// the release-side restore.
	target           string
	refusal          *lifecycle.Refusal
	refusalRetry     time.Time
	refusalAuthority lifecycle.StartAuthority
	refusalTarget    string
	// crashedAt is the last observed self-death of a loaded backend (the
	// crash cool-off — a broken launch respawns at most once per
	// refusalRetryWindow, never a spawn storm).
	crashedAt time.Time
	// log is the plane's evidence sink (nil = the entry's demand-start stays
	// silent). The 2026-12-10 wedge was a job whose backend was never brought
	// back, and the journal could not say whether ensure() fired, refused or
	// cooled off. Every demand-start decision below emits one line when a log
	// seam is wired, so the next such wedge is readable, not reconstructed.
	log func(string)
	// readyWait is the demand-start readiness ceiling resolver (a test seam):
	// nil resolves through mgr.ModelReadyWaitSecs (the registry fact). It lets
	// a test drive the per-model ceiling without a real registry.
	readyWait func(model string) int
	// readyFallback is the ceiling a model that declares none falls back to;
	// nil is the backendReadyWait constant. A test seam only.
	readyFallback time.Duration
}

// Key is the runtime key this entry serves as its IDENTITY (the resident
// model key). What the entry can serve is the set (Serves); what is loaded
// right now is the swap target (targetKey).
func (c *cardClient) Key() string { return c.key }

// Card is the local card the backend runs on (INV-execution-7).
func (c *cardClient) Card() string { return c.card }

// Serves reports whether runtimeKey is one of this entry's configured
// runtimes — the resident plus its swappable peers (slot.RuntimeSet).
// config.ModelCurrent ("whatever model is loaded", the 2026-10-31 ruling) is
// served by EVERY entry: the binding pins nothing, so whatever the device
// holds IS the runtime and there is nothing to match against.
func (c *cardClient) Serves(runtimeKey string) bool {
	if runtimeKey == config.ModelCurrent {
		return true
	}
	return c.serve[runtimeKey]
}

// EnsureRuntime makes runtimeKey the entry's LOADED runtime
// (slot.RuntimeSet): a different loaded runtime drains and stops first (one
// swap transaction — never two resident), the requested one materializes on
// demand. It reports whether a backend for it now exists ("started" is never
// readiness — the probe answers that). A runtime outside the serve set is
// refused here (the actor's gate answers busy long before calling this).
func (c *cardClient) EnsureRuntime(ctx context.Context, runtimeKey string) bool {
	// a no-pin binding materializes nothing: the loaded runtime serves it
	// ("started" is never readiness — the probe answers that).
	if runtimeKey == config.ModelCurrent {
		// Nothing is loaded for a stale swap target to name: a refused or
		// finished peer's target must not make this job wait on that peer.
		// Nor does a no-pin job ride an excluded runtime: an excluded runtime profiles learn
		// from their own traffic, and only their own lease holds the host lock.
		c.mu.Lock()
		b := c.backend
		leave := b == nil || b.Stopped() || c.mgr.Excluded(b.ModelKey)
		if leave {
			c.target = c.key
		}
		c.mu.Unlock()
		if leave && b != nil && !b.Stopped() {
			return c.ensure(ctx) != nil
		}
		return true
	}
	if !c.serve[runtimeKey] {
		return false
	}
	c.mu.Lock()
	c.target = runtimeKey
	loaded := c.backend != nil && !c.backend.Stopped() && c.backend.ModelKey == runtimeKey
	c.mu.Unlock()
	if !loaded {
		waitCtx, cancel := context.WithTimeout(ctx, grantArrivalBound)
		c.mgr.AwaitGrant(waitCtx, c.card, runtimeKey)
		cancel()
	}
	return c.ensure(ctx) != nil
}

// targetKey is the runtime ensure() materializes right now (the admitted
// job's bound runtime; the resident before any swap request).
func (c *cardClient) targetKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.target == "" {
		return c.key
	}
	return c.target
}

// Readiness is the actor's admission probe (INV-execution-5/9): it first
// materializes the entry's resident backend on demand (the cold-start
// trigger), then returns a FRESH positive readiness observation of it. A
// backend that is still loading, refused to start, or probing unverified
// reads false (answered busy; the queue re-offers with backoff).
func (c *cardClient) Readiness(ctx context.Context) bool {
	b := c.ensure(ctx)
	if b == nil {
		return false
	}
	return b.Readiness(ctx)
}

// Probe is the profile-state probe (probe-only): it never starts a backend and
// never admits anything — it reports whether a live backend is positively
// ready RIGHT NOW (the profile-state truth's source).
func (c *cardClient) Probe(ctx context.Context) bool {
	c.mu.Lock()
	b := c.backend
	c.mu.Unlock()
	if b == nil {
		return false // nothing loaded: the truthful state at boot
	}
	return b.Readiness(ctx)
}

// ObserveReadiness is the typed readiness observation (INV-execution-16): it
// materializes the entry's resident backend on demand exactly like Readiness
// (the cold-start trigger — now under the granted lease, the lease-based
// start path) and reports the typed probe observation (the classification is
// the lifecycle probe's, refusalclass.go). A PENDING observation is NEVER
// recorded as a refusal — the latched refusal set (typed start refusals,
// terminal until state changes) stays untouched and the actor holds the offer
// and re-observes; a recorded start refusal (no backend can exist) stays the
// transient not-ready answer (busy; the queue re-offers).
func (c *cardClient) ObserveReadiness(ctx context.Context) slot.ReadinessState {
	b := c.ensure(ctx)
	if b == nil {
		return slot.ReadinessNotReady
	}
	return b.ObserveReadiness(ctx)
}

// Complete runs the admitted generation through the backend (INV-execution-5)
// — the demand-start wire (2026-10-30): before forwarding, the backend is
// ENSURED (materialized on demand per its documented launcher profile) and a
// bounded readiness wait holds the forward until the endpoint is positively
// up. Concurrent completions share one launch (ensure serializes it and the
// waiters wait on the same backend). A genuine launch failure is the clear
// retryable error below — never a bare Post error into a dark port.
//
// The delta callback is resolved FOR THIS JOB (jobDeltaFn(jobID)), never the
// card-wide sink read after the readiness wait: on a concurrent entry two runs
// can be in flight at once, and reading one card-wide field would let job A
// forward job B's deltas (the cross-job bleed Reviewer found, 2026-12-05).
func (c *cardClient) Complete(ctx context.Context, jobID string, payload json.RawMessage, entry string) (slot.ClientResult, error) {
	b := c.ensure(ctx)
	if b == nil {
		return slot.ClientResult{}, fmt.Errorf("plane: entry %s: backend for %q not started (%s) — retryable: the next request re-attempts the launch",
			c.entry, c.targetKey(), c.refusalText())
	}
	// The job is admitted and this backend is its own until its boundary: an
	// instructed stop defers from here on, not only once the generation
	// request is in flight (the readiness wait below can take minutes).
	if !b.Reserve() {
		return slot.ClientResult{}, slot.NewRunError(slot.ClassTransient, wire.CodeRunFailed,
			"backend is stopped or an arbiter stop is in progress")
	}
	defer b.Unreserve()
	if err := c.waitReady(ctx, b); err != nil {
		return slot.ClientResult{}, err
	}
	return b.CompleteStream(ctx, jobID, payload, entry, c.jobDeltaFn(jobID))
}

// SetDeltaSink implements slot.DeltaSink: the live token delta sink of a
// SERIAL run (the actor installs it for a capacity-1 entry's single run; nil
// clears it). A concurrent entry's runs route through SetJobDeltaSink below —
// the actor prefers that seam whenever a client implements it, so the shared
// field is never the routing for more than one run.
func (c *cardClient) SetDeltaSink(f func(delta string)) {
	c.mu.Lock()
	c.deltaSink = f
	c.mu.Unlock()
}

// SetJobDeltaSink implements slot.JobDeltaSink: the per-job live token delta
// routing of a CONCURRENT entry (INV-execution-1 as amended). The actor
// installs each admitted run's sink under its own job id and clears it with nil
// when that run ends, so one run's deltas reach only its own caller and a
// finishing run's clear never touches a peer run's sink.
func (c *cardClient) SetJobDeltaSink(jobID string, f func(delta string)) {
	c.mu.Lock()
	if f == nil {
		delete(c.jobDeltaSinks, jobID)
	} else {
		if c.jobDeltaSinks == nil {
			c.jobDeltaSinks = map[string]func(delta string){}
		}
		c.jobDeltaSinks[jobID] = f
	}
	c.mu.Unlock()
}

// jobDeltaFn resolves the delta callback for ONE job: its per-job sink when a
// JobDeltaSink routing is installed (a concurrent entry's runs), else the
// serial floor's single sink. Resolving per job is what keeps a concurrent
// entry's deltas from crossing callers.
func (c *cardClient) jobDeltaFn(jobID string) func(string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.jobDeltaSinks[jobID]; ok {
		return f
	}
	return c.deltaSink
}

func (c *cardClient) deltaFn() func(string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deltaSink
}

// waitReady is the demand-start's bounded readiness wait. The ceiling is
// the model's declared ready_wait_secs (CORE_REQUESTS 2026-12-12,
// lifecycle.Manager.ModelReadyWaitSecs → config.Model.ReadyWaitSecs), and
// the backendReadyWait constant is the fallback for a model that declares
// none (0). The deadline is anchored at the launch — the readiness-wait
// start (time.Now() here) — never the grant (the grant may have waited for
// the lease; the launch budget is the backend's own cold load).
func (c *cardClient) waitReady(ctx context.Context, b *lifecycle.Backend) error {
	var ceiling time.Duration
	if fn := c.readyWait; fn != nil {
		if secs := fn(b.ModelKey); secs > 0 {
			ceiling = time.Duration(secs) * time.Second
		}
	} else if secs := c.mgr.ModelReadyWaitSecs(b.ModelKey); secs > 0 {
		ceiling = time.Duration(secs) * time.Second
	}
	if ceiling <= 0 {
		ceiling = c.readyCeiling()
	}
	deadline := time.Now().Add(ceiling)
	for {
		if b.Readiness(ctx) {
			return nil
		}
		if !b.Alive() {
			return fmt.Errorf("plane: entry %s: backend %q exited before readiness — retryable: the next request relaunches it", c.entry, b.ModelKey)
		}
		if time.Now().After(deadline) {
			return slot.NewRunError(slot.ClassTransient, wire.CodeLaunchBudgetExceeded,
				fmt.Sprintf("plane: entry %s: backend %q did not become ready within %s — retryable: bounded launch failure", c.entry, b.ModelKey, ceiling))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("plane: entry %s: backend %q readiness wait ended (%v) — retryable", c.entry, b.ModelKey, ctx.Err())
		case <-time.After(readyPollInterval):
		}
	}
}

// readyCeiling is the readiness ceiling a model that declares none falls back
// to: the backendReadyWait constant, or the test seam's readyFallback.
func (c *cardClient) readyCeiling() time.Duration {
	if c.readyFallback > 0 {
		return c.readyFallback
	}
	return backendReadyWait
}

// Release is the job boundary's drain (INV-execution-5's warm residency —
// the retired `_release_resident`'s "lease release only" semantics): the run's
// generation completed and the boundary's quiescence proof already landed, so
// the drain reads proven and the resident STAYS LOADED for the next job (the
// load-on-demand reuse above). It never stops the child: the only stops are
// the arbiter's flip decision (the runtime.grant stop actuated through the
// lifecycle manager); the plane's shutdown (`shutdown` below) leaves it
// loaded. It is
// idempotent and a proven drain stays proven.
func (c *cardClient) Release() (slot.DrainProof, error) {
	return slot.DrainProof{Proven: true}, nil
}

// Present is the flip gate's presence evidence for this entry's configured
// resident — the original's `_unit_active` semantics exactly: ACTIVE INCLUDES
// STARTING. A materialized backend of this process (starting or ready) is
// present; so is a resident whose configured unit is active (a legacy
// mg3-* resident "however it was started"). Foreign residents that merely
// SERVE at the endpoint are covered by the endpoint probe (the reach seam);
// a foreign orphan with a dark endpoint is the documented residual.
func (c *cardClient) Present(ctx context.Context) bool {
	c.mu.Lock()
	b := c.backend
	c.mu.Unlock()
	if b != nil && !b.Stopped() {
		return true // this process's own resident: present while starting
	}
	return c.mgr.ResidentUnitActive(ctx, c.card)
}

// Loaded is the runtime materialized on the card right now, and whether there is
// one: the backend's key while it is starting or ready (the resident or a swappable
// peer — a card serves one runtime of its set at a time, not always its resident),
// else the resident while its configured unit answers active, else nothing. It is
// the profile report's identity seam: the report names what the card RUNS, never the
// resident by assumption (2026-11-03: the card-1 reported card-a-q5 all afternoon while
// its card-a-q6 unit answered every job).
func (c *cardClient) Loaded(ctx context.Context) (string, bool) {
	c.mu.Lock()
	b := c.backend
	c.mu.Unlock()
	if b != nil && !b.Stopped() {
		return b.ModelKey, true
	}
	if c.mgr.ResidentUnitActive(ctx, c.card) {
		return c.key, true
	}
	return "", false
}

// WarmResident is the boot-residency warm (the operator's 2026-12-10 policy,
// plane.bootResidency's only start path on an EMPTY boot queue): the RESIDENT
// comes back through the proven start/adopt transaction — `target` names it
// (exactly as at a fresh boot and at the release-side restore) and `ensure`
// materializes it, ADOPTING an active unit and serializing with any in-flight
// offer-path launch under launchMu. It is the one autonomous boot load: the
// queue gate in bootResidency decides WHETHER it runs (a nonempty queue is
// served first — the resident returns via the deferred warm or the ordinary
// restore-grace path). A refused or failed start is reported, never swallowed.
func (c *cardClient) WarmResident(ctx context.Context) error {
	c.mu.Lock()
	c.target = c.key
	c.mu.Unlock()
	if c.ensure(ctx) == nil {
		return fmt.Errorf("plane: entry %s: boot warm of resident %q did not materialize (%s)",
			c.entry, c.key, c.refusalText())
	}
	return nil
}

// grantArrivalBound bounds the wait for a decision record already in flight on the
// stream; the unit's own start has the rest of the swap's budget.
const grantArrivalBound = 30 * time.Second

// DrainRuntime implements slot.RuntimeDrainer: the loaded runtime's proven unload.
func (c *cardClient) DrainRuntime(ctx context.Context, runtimeKey string) error {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()
	c.mu.Lock()
	b := c.backend
	c.mu.Unlock()
	if b == nil || b.ModelKey != runtimeKey || b.Stopped() {
		return nil
	}
	if _, err := c.mgr.Stop(ctx, b, "lease_end"); err != nil {
		return err
	}
	c.mu.Lock()
	if c.backend == b {
		c.backend = nil
	}
	c.target = c.key
	c.mu.Unlock()
	return nil
}

// Restore is the release-side restore (INV-arbiter-5 — the wire's unclaimed
// on-demand load record): the RESIDENT comes back "however it was stopped" —
// through its unit, directly (the manager's unit half — the original restore.py's
// `start_unit`) or, once this process holds a record for it, through the
// Start transaction (ensure). A loaded swappable peer makes the restore a
// SWAP back to the resident (exactly one loaded at a time) — never a parallel
// unit start beside a live peer.
func (c *cardClient) Restore(ctx context.Context) {
	c.mu.Lock()
	c.target = c.key
	b := c.backend
	c.mu.Unlock()
	if b != nil && !b.Stopped() && b.Alive() && b.ModelKey != c.key {
		_ = c.ensure(ctx) // a peer is loaded: the swap path returns the resident
		return
	}
	if c.mgr.RestoreUnitResident(ctx, c.card, c.key) {
		return
	}
	if !c.mgr.RestoreFloorProven(ctx, c.card, c.key) {
		return
	}
	_ = c.ensure(ctx)
}

// shutdown lets go of the card at plane shutdown. The loaded unit stays loaded
// unless it does not outlive the plane (Manager.OutlivesPlane): the resident and
// an ordinary peer keep serving and the next plane adopts them; a
// host-RAM-excluded runtime is drained here while this process's lease still
// holds the host lock, and an unproven drain is an error, never swallowed. The
// backend record is this process's and goes either way.
func (c *cardClient) shutdown(ctx context.Context) error {
	c.mu.Lock()
	b := c.backend
	c.mu.Unlock()
	if b == nil {
		return nil
	}
	if !c.mgr.OutlivesPlane(b.ModelKey) {
		proof, err := c.mgr.Stop(ctx, b, "plane_shutdown")
		if err != nil {
			return err
		}
		if !proof.Proven {
			return fmt.Errorf("backend %q drain not proven at shutdown", b.ModelKey)
		}
	}
	c.mu.Lock()
	if c.backend == b {
		c.backend = nil
	}
	c.mu.Unlock()
	return nil
}

// live reports whether a backend is currently materialized.
func (c *cardClient) live() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.backend != nil
}

// ensure materializes the entry's TARGET backend on demand (the admitted
// job's bound runtime — config truth set by EnsureRuntime, never a caller
// model name; the resident before any swap request). Exactly one runtime of
// the serve set is ever loaded: a live backend serving ANOTHER runtime of the
// set is swapped out through the lifecycle's swap transaction (drain, stop,
// start — the retired swappable_peer_units law, never two resident).
//
// A typed refusal is retried after its bounded window (the old "terminal
// until state changes" latch had no state-change clear and bricked the entry
// forever); a transient failure retries on the next call. A STOPPED backend
// is never warm (the flip's stop or a prior drain) and a CRASHED one is not
// warm either (its endpoint is dark — the 2026-10-30 demand-start defect):
// both are dropped and rematerialized, never reused as if loaded — and a
// SELF-DEATH anchors the crash cool-off so a launch dying at birth can never
// spawn-storm the card (the 2026-10-30 observation wedge class).
func (c *cardClient) ensure(ctx context.Context) *lifecycle.Backend {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()

	target := c.targetKey()
	c.mu.Lock()
	b := c.backend
	crashedAt := c.crashedAt
	refusal, refusalRetry := c.refusal, c.refusalRetry
	failedAuthority, failedTarget := c.refusalAuthority, c.refusalTarget
	c.mu.Unlock()

	authority := c.mgr.PendingStartAuthority(c.card, target)
	if refusal != nil && failedTarget == target && time.Now().Before(refusalRetry) &&
		(authority == (lifecycle.StartAuthority{}) || authority == failedAuthority) {
		// The demand-start refusal stands: a job whose backend was refused to
		// start is held behind this until the window lapses. Emit it once per
		// window so the journal says the entry is being paced, not dead.
		c.ensureLog("demand_start_refused", target, fmt.Sprintf("refusal=%q retry_in=%s", refusal.Error(), time.Until(refusalRetry).Truncate(time.Second)))
		return nil // retire the refusal early only for a different live grant
	}
	if b != nil && !b.Stopped() && b.Alive() {
		if b.ModelKey == target {
			return b
		}
		// The swap: the loaded runtime drains and stops, the target starts
		// (Manager.Swap — one host-lock transaction).
		c.ensureLog("demand_start_swap", target, fmt.Sprintf("from=%s", b.ModelKey))
		_, nb, err := c.mgr.Swap(ctx, b, lifecycle.Decision{ModelKey: target, Card: c.card})
		c.mu.Lock()
		c.backend = nil
		c.mu.Unlock()
		if err != nil {
			c.noteStartFailure(target, authority, err)
			c.ensureLog("demand_start_swap_failed", target, fmt.Sprintf("from=%s err=%v", b.ModelKey, err))
			return nil
		}
		c.mu.Lock()
		c.backend = nb
		c.refusal = nil
		c.mu.Unlock()
		c.ensureLog("demand_start_swapped", target, fmt.Sprintf("from=%s", b.ModelKey))
		return nb
	}
	if b != nil {
		// A stopped or self-died backend is never warm: drop it, and a
		// self-death (crashed, not ordered) anchors the crash cool-off.
		if !b.Stopped() && !b.Alive() {
			c.mu.Lock()
			c.crashedAt = time.Now()
			c.mu.Unlock()
			c.ensureLog("demand_start_backend_died", target, fmt.Sprintf("was=%s (crash cool-off anchored)", b.ModelKey))
		} else {
			c.ensureLog("demand_start_backend_stopped", target, fmt.Sprintf("was=%s (dropped, not warm)", b.ModelKey))
		}
		c.mu.Lock()
		c.backend = nil
		c.mu.Unlock()
	}
	// Crash cool-off: a launch that died on its own is not respawned within
	// the window (the queue re-offers under its own bounded backoff
	// meanwhile — INV-queue-8).
	if !crashedAt.IsZero() && time.Since(crashedAt) < refusalRetryWindow {
		c.ensureLog("demand_start_crash_cooldown", target, fmt.Sprintf("retry_in=%s", (refusalRetryWindow-time.Since(crashedAt)).Truncate(time.Second)))
		return nil
	}
	c.ensureLog("demand_start_launch", target, "starting backend")
	nb, err := c.mgr.Start(ctx, lifecycle.Decision{ModelKey: target, Card: c.card})
	if err != nil {
		c.noteStartFailure(target, authority, err)
		c.ensureLog("demand_start_launch_failed", target, fmt.Sprintf("err=%v", err))
		return nil
	}
	c.mu.Lock()
	c.backend = nb
	c.refusal = nil
	c.mu.Unlock()
	c.ensureLog("demand_start_started", target, "backend materialized")
	return nb
}

// ensureLog emits one demand-start evidence line when a log seam is wired
// (the plane's stderr logger). The 2026-12-10 wedge was a job whose backend
// was never brought back and the journal could not say whether ensure() fired,
// refused or cooled off; every decision below names itself so the next such
// wedge is readable from the journal. Nil log = silent (the tests, and a
// hand-built client).
func (c *cardClient) ensureLog(event, target, facts string) {
	if c.log == nil {
		return
	}
	c.log(fmt.Sprintf("demand_start entry=%s card=%s target=%s event=%s %s", c.entry, c.card, target, event, facts))
}

// noteStartFailure records a typed start refusal for its bounded retry
// window (the latched failure class — a transient spawner error retries on
// the next call unwindowed, exactly as before).
func (c *cardClient) noteStartFailure(target string, authority lifecycle.StartAuthority, err error) {
	var r *lifecycle.Refusal
	if errors.As(err, &r) {
		c.mu.Lock()
		c.refusal = r
		c.refusalTarget, c.refusalAuthority = target, authority
		c.refusalRetry = time.Now().Add(refusalRetryWindow)
		c.mu.Unlock()
	}
}

// refusalRetryWindow bounds the start-refusal retry cadence (the "terminal
// until state changes" latch is cleared by the window: a refusal is terminal
// for the window, never forever — the entry must not brick on one bad moment).
const refusalRetryWindow = 30 * time.Second

// backendReadyWait bounds the demand-start readiness wait (the measured cold
// switch tops out at ~168 s (the scheduling study's measurements: cold switch
// 31 s avg, real switch up to 168 s) — a launch that is not ready within it
// fails with the clear retryable error, never a bare Post error).
const backendReadyWait = 3 * time.Minute

// readyPollInterval is the bounded wait's probe cadence (loopback probes).
const readyPollInterval = 500 * time.Millisecond

// refusalText renders the recorded typed refusal for a named error.
func (c *cardClient) refusalText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refusal == nil {
		return "no start attempted"
	}
	return c.refusal.Error()
}

// compile-time checks: the card client is the slot actor's client (the typed
// readiness observer, INV-execution-16, and the serve-set entry — resident +
// swappable peers, slot.RuntimeSet).
var _ slot.ExecutionClient = (*cardClient)(nil)
var _ slot.ReadinessObserver = (*cardClient)(nil)
var _ slot.RuntimeSet = (*cardClient)(nil)
var _ slot.RuntimeDrainer = (*cardClient)(nil)
var _ slot.JobDeltaSink = (*cardClient)(nil)
