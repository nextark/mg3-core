package main

// Gateway wiring (the control-plane servers the gateway packet adds). It is a
// separate file so the registry-only entry point (main.go) stays free of the
// gateway/queue/arbiter imports and cannot drift from the config contract.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/gateway"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// streamPoll is the control-side stream listener's dispatch-loop FALLBACK
// poll interval (2026-10-30): the loop now sleeps on the queue's
// event-driven wake (Queue.RegisterWake — new work) and only falls back to
// this bounded poll for eventless state changes (a refused job's cooldown
// lapsing, a card freeing). The old 10ms poll was the mg3-control CPU/GC
// burn root: an idle queue hammered full-table scans 100×/second per
// listener whether or not anything changed.
const streamPoll = 250 * time.Millisecond

// wireGateway composes the durable queue, the arbiter and the gateway HTTP
// server for a validated registry, wiring the real /proc liveness seam and the
// production nvidia-smi exact-card VRAM probe (arbiter.New's vram parameter —
// INV-arbiter-6 proved positively before every load) and the gateway's
// generation store. It also builds the control-side D15 stream listener, which
// binds its own listener on opts.StreamAddr. It returns the ready HTTP handler
// and the stream listener so main binds the HTTP door and drives the stream
// listener.
//
// This wrapper is the PRODUCTION boot entry: after the composition it runs the
// boot recovery (INV-queue-9's consumption path — Queue.Recover re-derives the
// durable state and the interrupted running identities are re-adopted or
// terminalized with a named reason) and then the render lane's rebuild and
// sweeper. `--dry-run` composes through wireGatewayListen only: it never
// recovers, rebuilds or sweeps, so it writes no job row and no lease in the
// store its state directory holds.
//
// The registry (config.Load — the one validated reader, INV-config-5/6) is the
// only source of card identity; nothing here parses a config file.
func wireGateway(reg *config.Registry, stateDir, streamAddr string) (http.Handler, *gateway.StreamListener, error) {
	handler, sl, err := wireGatewayListen(reg, stateDir, streamAddr, func(addr string) (net.Listener, error) {
		return net.Listen("tcp", addr)
	})
	if err != nil {
		return nil, nil, err
	}
	// Boot recovery (INV-queue-9; the ported mark_unfinished_lost): the queue's
	// strict Recover (corrupt rows fail loud, prepared rows past the lease
	// window CAS-expire) plus the running-row disposition (gateway/recovery.go)
	// against the execution-plane epoch (exec_epoch.go). A corrupt row fails
	// the boot with its named error — never a silent skip.
	epoch, epochKnown := execEpochStart()
	rep, rerr := sl.BootRecover(gateway.BootRecoveryEvidence{
		ExecEpochStart: epoch,
		ExecEpochKnown: epochKnown,
	})
	if rerr != nil {
		sl.Stop()
		return nil, nil, fmt.Errorf("boot recovery: %w", rerr)
	}
	log.Print(rep.Summary() + " epoch_known=" + strconv.FormatBool(epochKnown))
	for id, code := range rep.LostCodes() {
		log.Printf("boot_recovery terminalized job=%s code=%s", id, code)
	}
	for _, id := range rep.Readopted {
		log.Printf("boot_recovery readopted job=%s", id)
	}
	// The render lane rebuilds its running jobs from the queue's rows and the
	// arbiter's leases, then its stall sweeper starts; a rebuild that could
	// not read the rows is repeated by the sweeper. Serving boot only: until
	// 2026-12-01 both ran in the composition --dry-run shares, so a dry run
	// released render leases in the store its --state-dir named (the live
	// one by default) and left a sweeper running.
	if lane := sl.RenderLane(); lane != nil {
		if err := lane.Rebuild(); err != nil {
			log.Printf("render_rebuild failed: %v (repeated by the sweeper until it succeeds)", err)
		}
		go lane.Run(nil)
	}
	return handler, sl, nil
}

// wireGatewayListen is wireGateway with the stream listener's SOCKET as the
// one seam. Production passes net.Listen; --dry-run passes unboundListen so
// the identical composition (stores, arbiter, gateway, stream wiring) is
// verified without any OS socket — a dry-run can never bind a port and can
// never collide with a host that is already serving.
func wireGatewayListen(reg *config.Registry, stateDir, streamAddr string, listen func(string) (net.Listener, error)) (http.Handler, *gateway.StreamListener, error) {
	return wireGatewayWithHost(reg, stateDir, streamAddr, listen, showUnits, hostRAMProbe(showUnit, cgroupRoot, meminfoPath))
}

func wireGatewayWithHost(reg *config.Registry, stateDir, streamAddr string, listen func(string) (net.Listener, error), units showUnitsFunc, ram arbiter.HostRAMProbe) (http.Handler, *gateway.StreamListener, error) {
	queueStore := filepath.Join(stateDir, "queue.sqlite3")
	genStore := filepath.Join(stateDir, "generations.sqlite3")

	cards := governedCards(reg)

	// INV-queue-14 readiness seam: the execution plane's REPORTED profile
	// state over the D15 stream (gateway.ReportedProfiles, fed by the
	// listener's routed profile.state path below). At boot — and whenever no
	// execution peer is attached
	// — nothing is loaded: a named-model demand holds (fail-closed truth,
	// never fiction).
	profiles := gateway.NewReportedProfiles(reg)

	// arbiter.New's store parameter is the SQLite store FILE path (its name
	// says stateDir, but newStore opens it as one file — the arbiter contract
	// tests root it under their state dir the same way), so root it beside the
	// queue and generation stores. The vram parameter is this composition's
	// production exact-card probe (INV-arbiter-6: proved before every load).
	vramProbe := newVRAMProbe(reg)
	arb, err := arbiter.New(reg, cards, filepath.Join(stateDir, "arbiter.sqlite3"), vramProbe)
	if err != nil {
		return nil, nil, fmt.Errorf("arbiter.New: %w", err)
	}
	// The flip's gate is the retired arbiter's _unit_active check on the
	// card's configured resident: loaded per the runtime plane's report.
	// G2's activity truth for EXTERNAL holders (persona_a's window-hold class):
	// real GPU work processes (the original's gpu_blocking_procs — "for persona_a
	// we don't use a grace period").
	arb.SetBlockingProcsProbe(vramProbe.BlockingProcs)
	// The host-RAM exclusion's residency truth: the excluded units themselves.
	arb.SetExcludedResidencyProbe(excludedResidencyProbe(reg, units))
	// An unleased warm Comfy is shut down for an excluded runtime when it is in
	// the way (its usage makes the fit, or it holds a needed card).
	// No managed unit means no exclusion to serve.
	if len(reg.ManagedUnits()) > 0 {
		arb.SetExternalEviction(comfyUp(units, cgroupRoot), stopComfy)
		// A Comfy in the way of the cards a grant needs goes from those
		// cards alone; the other card's Comfy stays up.
		arb.SetCardEviction(comfyOn(reg, runNvidiaSMI, os.ReadFile),
			stopComfyOn(reg, runNvidiaSMI, os.ReadFile, stopComfyUnits))
	}
	// The host-RAM ledger (INV-arbiter-13): declared needs are admitted against
	// MemAvailable and each holder's measured anon, never a blanket exclusion.
	arb.SetHostRAMProbe(ram)
	// A card is "resident-occupied" when ANY runtime of its serve set is
	// loaded: the configured resident or a swappable peer. A peer left loaded
	// with no lease row read as an unmanaged squatter before 2026-11-04 and
	// fenced the card for every external claim (`card-a-q6` on the card-1,
	// insufficient_vram for 10 minutes with 449 renders queued). The flip
	// stops the loaded runtime (the plane actuates on the card's live child)
	// and the release-side restore brings the configured resident back.
	arb.SetResidencyReporter(func(card string) bool {
		c, ok := reg.Card(card)
		if !ok || c.ResidentModelKey() == "" {
			return false
		}
		loaded := profiles.Snapshot().Loaded[card]
		return loaded != "" && (loaded == c.ResidentModelKey() || c.Serves(loaded))
	})
	arb.SetLoadedRuntimeReporter(func(card string) string {
		return profiles.Snapshot().Loaded[card]
	})

	ledger := &leaseDemandLedger{arb: arb}
	// The INV-queue-17 profile-demand feed (2026-10-29 final-wire decision):
	// the queue's named-profile demand rides the D15 stream to the named
	// entry's actor, enriched with the cold gate's lease-id busy proofs (the
	// arbiter's read-only OpenLeases projection — one live lease id per
	// registered local card). The sender binds after the stream listener is
	// built (the queue is constructed first).
	demandFeed := &profileDemandFeed{
		cards:      cards,
		leases:     arb.OpenLeases,
		liveHolder: ownerAliveProof,
		resident:   arb.ResidentBusyProof,
	}
	q, err := queue.New(reg, queue.Options{Path: queueStore,
		P1Turns:         os.Getenv("MG3_P1_TURNS") == "1",
		P1TurnTelemetry: true,
		// The per-conversation continuation claims (D47, the 04:40 2026-12-13
		// incident): the SAME env gate as P1Turns — the claim machine lives on
		// the P1 turns state, and the knob's zero value keeps the old behavior
		// (a partially applied tree must not enable the new protection).
		P1Claims: os.Getenv("MG3_P1_TURNS") == "1",
		// The measured-context shadow budget gate (budget_shadow.go):
		// observe-only. The live ceiling gate stays the authority; the shadow
		// records what the measured-context budget would decide beside it.
		BudgetShadow: os.Getenv("MG3_BUDGET_SHADOW") == "1",
		// The elastic go-live (D39, MG3_BUDGET_MEASURED=1): the measured-context
		// charge becomes budgetRoom's admission authority. Unset = the ceiling
		// gate stands as before (the rollback is removing the flag).
		BudgetMeasured: os.Getenv("MG3_BUDGET_MEASURED") == "1",
		Profiles:       profiles,
		OnTerminal:     arb.ReleaseJob,
		// INV-arbiter-12 / INV-execution-6 demand seam (D15): the exclusion
		// class's typed waiting-demand rows are carried to the arbiter's
		// demand ledger by the control wiring's lease client — in-process,
		// through the agreed lease API (Acquire lands the durable waiting
		// claim; Release withdraws the terminal (client, job) claim). The
		// queue imports no arbiter code.
		Demand: ledger,
		// INV-queue-17 named-profile demand (2026-10-29 final-wire): the
		// queue publishes its standing named-profile demand over the D15
		// stream (demand data, never authority) — the demand + the cold
		// gate's evidence ride the same frames.
		ProfileDemand: demandFeed,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("queue.New: %w", err)
	}
	// The interactive grace is the operator's:
	// HIS coding or HIS chat keeps the warm holds; every other job is batch
	// and earns none. The classification is the R1 union, read from the
	// durable row: the stored `Interactive` flag (the gateway's admission
	// computed it — a native session, a fork session, or a configured
	// `interactive_personas` persona) OR the coder-turn fact a job's session
	// carries (queue.Job.CoderTurn — pre-v10 rows stored before the flag
	// still read it). A job the queue cannot find (a park, a pruned job) is
	// not his coding session: it earns no warm hold (R2, item 2 — unknown is
	// batch).
	// The read is the row without its blobs: the reporter runs per claim under
	// the arbiter's lock and needs two facts of the row.
	arb.SetCoderTurnReporter(func(jobID string) bool {
		j, err := q.GetLight(jobID)
		return err == nil && (j.Interactive || j.CoderTurn())
	})

	// Bind the stream listener's socket here and hand it to the listener,
	// which routes the execution peer's profile.state frames to the readiness
	// provider directly (the routeFrame sink). It is built BEFORE the gateway
	// server so both arbiter-result consumers below can bind the SAME
	// decision sink (sl.SendDecision — the arbiter's decision sink into the
	// stream outbox).
	streamLn, err := listen(streamAddr)
	if err != nil {
		_ = q.Close()
		return nil, nil, fmt.Errorf("stream listener: bind %s: %w", streamAddr, err)
	}
	epoch, err := processEpoch(os.Getpid())
	if err != nil {
		_ = streamLn.Close()
		_ = q.Close()
		return nil, nil, fmt.Errorf("stream listener: %w", err)
	}
	sl, err := gateway.NewStreamListener(q, gateway.StreamOptions{
		GenStorePath: genStore,
		Addr:         streamAddr,
		Poll:         streamPoll,
		Conn:         streamLn,
		Profiles:     profiles,
		Epoch:        epoch,
		ExecEpoch:    execEpochStart,
	})
	if err != nil {
		_ = streamLn.Close()
		_ = q.Close()
		return nil, nil, fmt.Errorf("stream listener: %w", err)
	}

	// The arbiter's runtime decision records (Result.Grant) are Go-side
	// decision data the closed lease response cannot carry: forwarding them
	// into the stream outbox is composition wiring, at BOTH arbiter-result
	// consumers of this process — the lease API's handler (the gateway's
	// DecisionSink) and the demand ledger's own Release decisions.
	ledger.setDecisionSink(sl.SendDecision)
	// CO-9: the end of a hold on a card (a lease released or reaped, a claim
	// withdrawn or lapsed) lifts the listener's entry hold on it.
	arb.SetHoldEnded(sl.HoldEnded)
	// The INV-queue-17 demand feed's transport binds the same stream (the
	// named entry's actor consumes the demand rows and their cold-gate
	// evidence).
	demandFeed.setSender(sl.PublishProfileDemand)

	// The periodic reaper sweep (G1 — the original's start_reaper_thread, "the gateway calls this from its serve entrypoint"):
	// a 30s daemon ticker drives the arbiter's Acquire-independent
	// classify-and-reap + deferred-restore check (sweep.go), so stale lease
	// rows can never outlive a sweep interval with zero incoming traffic
	// (2026-10-30: rows > 1h past expiry fed the switch/cold-start hot loop).
	// The sweep's minted restores ship through the SAME decision outbox the
	// grant's Result.Grant rides; a failed sweep or ship never dies the ticker
	// ("reap failures are swallowed so the reaper never dies").
	go func() {
		t := time.NewTicker(arbiter.ReapInterval)
		defer t.Stop()
		for range t.C {
			for _, g := range arb.ReapSweep() {
				_ = sl.SendDecision(g) // a refused ship is retried by the next sweep
			}
		}
	}()

	// The wake route's seam is the SAME outbox's sender (SendWake), presenting
	// the runtime-state wake token to the named entry's actor.
	wakeToken, err := resolveWakeToken(stateDir)
	if err != nil {
		sl.Stop()
		_ = q.Close()
		return nil, nil, err
	}

	gw, err := gateway.New(reg, q, arb, gateway.Options{
		GenStorePath: genStore,
		DecisionSink: sl.SendDecision,
		WakeSink:     wakeSender(sl, wakeToken),
		// The Device-A lifecycle route family's stop/start demands: the same stream outbox's senders — the disclosed
		// runtime.stop / runtime.start events to the named slot's entry's
		// device control channel.
		StopSink:  stopSender(sl),
		StartSink: startSender(sl),
		// The config-driven resident restart demand: the same stream outbox's sender
		// — the disclosed runtime.restart event to the execution plane's
		// Manager.Restart verb (drain at the job boundary, restore the card's
		// CONFIGURED resident). A restart is NOT grant-family: no token gates it (the
		// grant gate must never see one).
		RestartSink: restartSender(sl),
		// The client-gone clear path's running-job half (the original's
		// request_job_cancel): the job.cancel frame to the execution peer.
		CancelSink: sl.SendCancel,
	})
	if err != nil {
		sl.Stop()
		_ = q.Close()
		return nil, nil, fmt.Errorf("gateway.New: %w", err)
	}
	gw.SetProfiles(profiles)    // the stream-fed truth for GET /api/gpu/status `profiles`
	gw.SetEntryReachability(sl) // the wake receipt reads the listener's unreachable hold
	// The Device-A lifecycle verbs' correlated-result read (review 2026-12-11 blocker 1): the stop/start routes read the
	// execution plane's actor's device-transition proof (or refusal) and fence
	// the drain/idle guard against an offer in flight (the listener's busy marks
	// include QUEUED outstanding offers).
	gw.SetLifecycleResults(sl)
	// The config-driven resident restart's correlated-result read: the route reads
	// the execution plane's Manager.Restart drain proof (`restored`) or the named
	// refusal so the caller reads restored or the refusal instead of only a
	// submission receipt. The arbiter's bounded restart window clears at the
	// correlated result (the PRIMARY clear — the unit is back): the stream listener's
	// restart sink calls the arbiter's NoteRestartResult.
	gw.SetRestartResults(sl)
	sl.SetRestartSink(func(res wire.RestartResult) {
		arb.NoteRestartResult(res.Entry, res.Unit, res.OK, res.Epoch, time.Now())
	})

	// The render lane: the pumps' seam
	// offers render jobs through it and the profile truth reads its runtime
	// on each card. Its rebuild and its stall sweeper are the serving boot's
	// (wireGateway): they write leases, and this composition is --dry-run's
	// too.
	lane := gw.RenderLane()
	sl.SetRenderLane(lane)
	profiles.SetRenderRuntime(lane.RenderRuntime)

	// INV-installer-6: /healthz passes from config files alone (config loaded,
	// stream listening, store open); ?deep=1 requires the execution plane's
	// reported readiness.
	storeOpen := queueStoreCheck(q)
	handler := withHealthz(gw.Handler(), func() healthzState {
		return healthzState{
			ConfigLoaded:    true,
			StreamListening: sl.Addr() != "",
			StoreOpen:       storeOpen(),
			ExecutionReady:  profiles.Ready(),
			Draining:        gw.Draining(),
			ConfigError:     bootConfigError,
		}
	})

	return drainableHandler{Handler: handler, drain: gw.Drain, responsive: gw.Responsive}, sl, nil
}

// drainableHandler is the gateway door with its shutdown verb: main.go ends
// the in-flight chat waits in-band (gateway.Server.Drain — the runs keep
// executing, the callers re-attach on retry) BEFORE closing the listener, so
// a restart never kills a stream mid-answer and never waits out the HTTP
// shutdown grace on a held connection (FINISH_PLAN 1.4).
type drainableHandler struct {
	http.Handler
	drain      func()
	responsive func()
}

// Responsive returns once the arbiter's lock could be taken (main's stall watch).
func (h drainableHandler) Responsive() { h.responsive() }

// Drain ends every blocking chat wait with the retryable gateway_restarting
// terminal. Idempotent.
func (h drainableHandler) Drain() { h.drain() }

// wakeTokenEnv names the environment source of the wake token; the state-dir
// file below is the alternative source. The token is RUNTIME STATE
// (deployment-owned): never a compiled constant, never printed, never
// committed — the MG3_GATEWAY_CREDENTIAL / `gateway-credential` precedent
// (core/cmd/mg3-execution). The execution side reads the SAME sources into its
// actors' wake token (plane.Options.WakeAuth), so both ends hold one
// provisioned secret and nothing in the tree does.
const wakeTokenEnv = "MG3_WAKE_TOKEN"

// wakeTokenFile is the state-dir file source of the same token (relative to
// the state dir).
const wakeTokenFile = "wake-token"

// resolveWakeToken reads the wake token from runtime state: the environment
// first, then the state-dir file. Unlike the gateway credential (every lease
// call needs it) the wake seam is an optional recovery surface: an ABSENT
// source reads as "" and the seam then refuses every demand (fail closed — the
// route answers 503, never a fake success). A present-but-unreadable or empty
// file is a named error: a mis-provisioned credential never silently
// downgrades. The value is a secret surface: it is returned, never formatted
// into an error or a log line.
func resolveWakeToken(stateDir string) (string, error) {
	if tok := strings.TrimSpace(os.Getenv(wakeTokenEnv)); tok != "" {
		return tok, nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, wakeTokenFile))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read the wake token file: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("the wake token file %s is empty",
			filepath.Join(stateDir, wakeTokenFile))
	}
	return tok, nil
}

// wakeSender is the gateway's WakeSink: the stream-outbox sender for the wake
// route's demand (SendWake — the runtime.wake event to the named entry's
// actor). With no provisioned token it refuses every demand (fail closed: the
// route answers 503 wake_unavailable/wake_refused, never a fake success). A
// SendWake error is the delivery status (retained-for-retransmit, exactly like
// the decision sink) surfaced to the route as "not delivered now" so its
// caller retries.
func wakeSender(sl *gateway.StreamListener, token string) func(string) error {
	return func(slot string) error {
		if token == "" {
			return errors.New("wake: no wake token provisioned (runtime state: " + wakeTokenEnv + " or the state-dir file)")
		}
		return sl.SendWake(wire.RuntimeWake{Entry: slot, Token: token})
	}
}

// stopSender is the gateway's StopSink: the stream-outbox sender for the Device-A
// lifecycle route family's stop demand (SendRuntimeStop — the runtime.stop event to the named slot's entry's device control channel). A stop is a device-side graceful demand, never grant-
// family: no token gates it (the grant gate must never see one). A
// SendRuntimeStop error is the delivery status surfaced to the route as "not
// delivered now" (the route answers 503, never a fake stopped).
func stopSender(sl *gateway.StreamListener) func(string) error {
	return func(slot string) error {
		return sl.SendRuntimeStop(wire.RuntimeStop{Slot: slot})
	}
}

// startSender is the gateway's StartSink: the stream-outbox sender for the Device-A
// lifecycle route family's start demand (SendRuntimeStart — the runtime.start
// event to the named slot's entry's registered frozen startup). A start is the
// wake seam's own relaunch — no model or profile selection, no token.
func startSender(sl *gateway.StreamListener) func(string) error {
	return func(slot string) error {
		return sl.SendRuntimeStart(wire.RuntimeStart{Slot: slot})
	}
}

// restartSender is the gateway's RestartSink: the stream-outbox sender for the
// config-driven resident restart demand (SendRuntimeRestart — the runtime.restart
// event to the execution plane's Manager.Restart verb). A restart is NOT
// grant-family: no token gates it (the grant gate must never see one). A
// SendRuntimeRestart error is the delivery status surfaced to the route as "not
// delivered now" (the route answers 503, never a fake restored).
func restartSender(sl *gateway.StreamListener) func(wire.RuntimeRestart) error {
	return func(r wire.RuntimeRestart) error {
		return sl.SendRuntimeRestart(r)
	}
}

// demandTTLSeconds is the TTL a waiting-demand lease request carries (the
// demand row is a WAITING request — its claim is what must persist; a TTL
// bounds any accidental admission the INV-arbiter-6 VRAM fence would refuse).
const demandTTLSeconds = 300

// profileDemandFeed is the control wiring's queue.ProfileDemandFeed
// (INV-queue-17; 2026-10-29 final-wire decision): the queue's named-profile
// demand rows ride the D15 stream to the named entry's actor. It is
// late-bound (the queue is constructed before the stream listener) and
// enriches every batch with the arbiter's lease-id busy proofs — the cold
// gate's LocalCards evidence (one live lease id per registered local card,
// "" = not proven busy).
//
// LIVE-HOLDER RULE (the arbiter lane's semantic, 2026-10-29): the existence
// of a lease_state row does NOT mean the entry is busy — a busy proof names a
// LIVE holder only: TTL unexpired, OR renewed (fresh last_heartbeat), OR the
// owner process proven alive (owner_pid + owner_start_ticks, PID-reuse-safe).
// The existing exported surface (Arbiter.OpenLeases) proves the owner-alive
// branch (OwnerProven — the recorded PID + start-ticks verified live, INV-
// arbiter-1); the TTL/heartbeat branches need fields beyond that surface and
// are reported as NOT PROVEN here (fail closed: the cold gate denies by name
// for unproven busy — it never guesses a phantom holder). When the arbiter
// lane lands its exported liveness predicate, this classifier consumes it
// read-only through the same surface (see liveHolderProof below).
type profileDemandFeed struct {
	mu     sync.Mutex
	send   func([]wire.ProfileDemand) error
	cards  []string
	leases func() ([]arbiter.OpenLease, error)
	// liveHolder classifies one lease row's busy proof ("a live lease id", or
	// "" = not proven busy). The default is the owner-alive branch; the
	// arbiter lane's pending liveness predicate (TTL OR heartbeat OR owner
	// alive) swaps in here read-only when it lands.
	liveHolder func(arbiter.OpenLease) string
	// resident is the cold gate's RESIDENCY busy proof (G4, 2026-10-30: the
	// proof read a live lease id ONLY — "card not proven busy" while the
	// resident was idle): a card occupied by its loaded resident is busy
	// evidence (the original's resident queue-ownership lease WAS that
	// proof). "" = no residency evidence, never a guess.
	resident func(card string) string
}

// ownerAliveProof is the default busy-proof classifier: the owner-alive
// branch of the live-holder rule (OwnerProven — PID + start-ticks,
// PID-reuse-safe). Unproven reads "" (not proven busy), never a guess.
func ownerAliveProof(r arbiter.OpenLease) string {
	if !r.OwnerProven || r.LeaseID == "" {
		return ""
	}
	return r.LeaseID
}

// classify applies the live-holder classifier (the default owner-alive
// branch; the arbiter lane's pending liveness predicate swaps in read-only).
func (f *profileDemandFeed) classify(r arbiter.OpenLease) string {
	if f.liveHolder != nil {
		return f.liveHolder(r)
	}
	return ownerAliveProof(r)
}

// setSender binds the feed's transport seam (composition wiring; before the
// queue publishes demand).
func (f *profileDemandFeed) setSender(send func([]wire.ProfileDemand) error) {
	f.mu.Lock()
	f.send = send
	f.mu.Unlock()
}

// PublishProfileDemand delivers one batch (queue.ProfileDemandFeed): each row
// is enriched with the lease-id busy proofs and the batch rides the stream.
func (f *profileDemandFeed) PublishProfileDemand(batch []wire.ProfileDemand) error {
	proofs := map[string]string{}
	for _, c := range f.cards {
		proofs[c] = "" // every registered local card; "" = not proven busy
	}
	if f.leases != nil {
		if rows, err := f.leases(); err == nil {
			for _, r := range rows {
				if _, ok := proofs[r.Card]; !ok {
					continue // a proof outside the registered set is not authority
				}
				if proof := f.classify(r); proof != "" && proofs[r.Card] == "" {
					proofs[r.Card] = proof // the first proven live lease id
				}
			}
		}
		// A failed lease read leaves the cards unproven (fail closed: the
		// cold gate denies by name for unproven busy, never for guessed).
	}
	// G4's residency busy-proof (2026-10-30): a card occupied by its loaded
	// resident is busy evidence of its own (the original's resident
	// queue-ownership lease WAS that proof) — an idle-resident card must not
	// read "not proven busy" (the cold_start_denied hot loop). Positive
	// evidence only: "" stays "".
	for _, c := range f.cards {
		if proofs[c] == "" && f.resident != nil {
			proofs[c] = f.resident(c)
		}
	}
	for i := range batch {
		batch[i].LocalCardLeases = proofs
	}
	f.mu.Lock()
	send := f.send
	f.mu.Unlock()
	if send == nil {
		return errors.New("profile demand feed: the stream transport is not bound")
	}
	return send(batch)
}

// leaseDemandLedger is the control wiring's lease client for the queue's
// demand-ledger seam (INV-arbiter-12 / INV-execution-6; D15: the queue
// imports no arbiter or execution code). It carries the exclusion class's
// typed waiting-demand rows (resident unit + job id + live owner proof) to the
// arbiter's demand ledger through the agreed lease API, in-process (no wire
// type, no HTTP round trip):
//
//   - LiveOwnerProof resolves the live owner proof behind a waiting job's
//     demand from the live exclusion-class lease owner (the lease owner
//     behind the unit's demand). Empty means unproven demand: the row is
//     never published ("unknown or unproven demand is not authority") — and
//     the consumer re-proves against the SAME lease row, so the producer's
//     and consumer's proofs can never disagree about the holder.
//   - PublishDemand delivers each typed row to the arbiter's DEMAND-ONLY
//     entry point (RecordDemand lands the durable waiting claim with the live
//     owner proof — INV-arbiter-11 governs its keyed life). Recording demand
//     never grants: there is no admission decision on that path, so a waiting
//     demand NEVER takes the card (the undo-and-fail-batch guard below stays
//     as defense-in-depth, unreachable by construction).
//   - WithdrawDemand withdraws the row's (client, job) claim when its job
//     stops waiting, through the arbiter's DEMAND-ONLY withdrawal
//     (WithdrawDemand — the terminal per-(client, job) withdrawal,
//     INV-arbiter-11). It never ends a lease: the row's owner is the live
//     excluded holder, whose next lease can name the same job. A failed
//     withdrawal reports an error and the rows stay published; the ledger
//     never pretends demand vanished.
type leaseDemandLedger struct {
	arb *arbiter.Arbiter

	// decisionSink forwards this composition's arbiter-result decision
	// records (Result.Grant) into the transport outbox — the same seam the
	// lease API's handler uses (gateway's forwardDecision). Set at
	// composition (wireGateway binds sl.SendDecision) before the ledger is
	// used; nil-safe.
	decisionSink func(wire.RuntimeGrant) error

	mu sync.Mutex
	// holders records, per waiting job, the holder identity behind the proof
	// its row carries — so the withdrawal lands on the SAME (client, job)
	// claim the publication recorded.
	holders map[string]demandHolderID
}

// setDecisionSink binds the decision-transport seam (composition wiring; must
// run before the queue starts publishing demand).
func (l *leaseDemandLedger) setDecisionSink(sink func(wire.RuntimeGrant) error) {
	l.mu.Lock()
	l.decisionSink = sink
	l.mu.Unlock()
}

// forwardDecision forwards one arbiter result's runtime decision record into
// the transport outbox (INV-arbiter-4/5 -> INV-execution-5/6). The rule is the
// lease handler's (gateway/lease.go's forwardDecision): the record is Go-side
// decision data, a sink error is a delivery status (SendDecision retains the
// frame for the reconnect's retransmit before any write) and never a lost
// decision, and a result that granted nothing (a refusal, a recorded demand,
// a withdrawn claim) carries no record and forwards nothing.
func (l *leaseDemandLedger) forwardDecision(res arbiter.Result) {
	l.mu.Lock()
	sink := l.decisionSink
	l.mu.Unlock()
	if res.Grant == nil || sink == nil {
		return
	}
	_ = sink(*res.Grant)
}

// demandHolderID is one waiting job's demand holder identity.
type demandHolderID struct {
	owner    string
	pid      int
	priority int
}

// LiveOwnerProof resolves the live owner proof behind a waiting job's demand
// (queue.DemandLedger). See the leaseDemandLedger doc for the resolution rule.
func (l *leaseDemandLedger) LiveOwnerProof(j queue.Job) string {
	if l.arb == nil {
		return "" // un-wired: unknown demand is not authority
	}
	owner, pid, proof := l.arb.DemandHolder()
	if owner == "" || proof == "" {
		return "" // no live excluded lease owner: unproven demand
	}
	l.mu.Lock()
	if l.holders == nil {
		l.holders = map[string]demandHolderID{}
	}
	l.holders[j.JobID] = demandHolderID{owner: owner, pid: pid, priority: j.Priority}
	l.mu.Unlock()
	return proof
}

// PublishDemand delivers the proven typed rows as waiting demand
// (queue.DemandLedger). See the leaseDemandLedger doc for the delivery rule.
// Recording demand NEVER grants: the delivery goes through the arbiter's
// demand-only entry point (RecordDemand lands the durable waiting claim and
// has no admission decision at all — no grant path by construction), so a
// delivery on a free card records the claim and leaves the card free. The
// undo-and-fail-batch guard below stays as defense-in-depth; it is
// unreachable for demand rows (RecordDemand never answers "granted").
func (l *leaseDemandLedger) PublishDemand(entry string, rows []queue.DemandRow) error {
	if l.arb == nil {
		return errors.New("demand: lease client is not wired to an arbiter")
	}
	for _, row := range rows {
		if !row.Proven() {
			return fmt.Errorf("demand: unproven row for job %s (unknown or unproven demand is not authority)", row.JobID)
		}
		l.mu.Lock()
		h, ok := l.holders[row.JobID]
		l.mu.Unlock()
		if !ok || h.owner == "" {
			return fmt.Errorf("demand: no live owner proof behind job %s", row.JobID)
		}
		req := arbiter.Request{
			// Unit is the queue-published resident unit (demandUnit's rule) —
			// the migrated carrier (the legacy Role slot recorded it before;
			// Role is never a unit and records nothing).
			Card: entry, Owner: h.owner, Unit: row.Unit, JobID: row.JobID,
			Priority: h.priority, TTLSeconds: demandTTLSeconds, OwnerPID: h.pid,
			Reason: "waiting demand (INV-arbiter-12)",
		}
		res := l.arb.RecordDemand(req)
		if res.State == "granted" {
			// Defense-in-depth tripwire (unreachable by construction — the
			// demand-only entry point has no grant path): if demand delivery
			// ever regresses onto the admission path, undo the accidental
			// admission and fail the batch (nothing is recorded as published;
			// the next reconciliation retries). The undo's stop decision is
			// forwarded like every Release decision (the plane must see the
			// end the arbiter decided).
			l.forwardDecision(l.arb.Release(req))
			return fmt.Errorf("demand: delivery for job %s was admitted as a lease (a waiting demand never takes the card)", row.JobID)
		}
		if res.State != arbiter.DemandRecorded {
			// Fail closed (failures.md Root 4/11): the claim is not durable —
			// never report the batch as published on top of a lost demand.
			return fmt.Errorf("demand: delivery for job %s not recorded (%s)", row.JobID, res.State)
		}
	}
	return nil
}

// SignalWait carries the queue's OWN waiting demand to the arbiter's
// queue-owned claim entry (queue.DemandLedger; the original's signal_demand — publish_demand -> arbiter.signal_demand). In-process, no
// wire type and no HTTP round trip (this composition's queue and arbiter share
// the process). Entries that name no registry card (remote slots) carry no
// claim ledger and are skipped there.
func (l *leaseDemandLedger) SignalWait(entry, jobID string, priority int, unit string) error {
	if l.arb == nil {
		return errors.New("demand: lease client is not wired to an arbiter")
	}
	return l.arb.SignalQueueDemand(arbiter.QueueDemand{
		Card: entry, Owner: "queue:" + entry, JobID: jobID, Unit: unit, Priority: priority,
	})
}

// WithdrawWait removes the waiting claims of jobs that stopped waiting, the
// queue's own and its requesters' (queue.DemandLedger; the original's
// withdraw_demand -> waiters.without).
func (l *leaseDemandLedger) WithdrawWait(entry string, jobIDs []string) error {
	if l.arb == nil {
		return errors.New("demand: lease client is not wired to an arbiter")
	}
	return l.arb.WithdrawQueueDemand(entry, jobIDs...)
}

// WithdrawDemand withdraws the rows of jobs that stopped waiting (queue.
// DemandLedger) — the terminal per-(client, job) claim withdrawal, through the
// arbiter's demand-only entry point (it never ends a lease).
func (l *leaseDemandLedger) WithdrawDemand(entry string, jobIDs []string) error {
	if l.arb == nil {
		return errors.New("demand: lease client is not wired to an arbiter")
	}
	var failed []string
	for _, id := range jobIDs {
		l.mu.Lock()
		h, ok := l.holders[id]
		l.mu.Unlock()
		if !ok || h.owner == "" {
			failed = append(failed, id)
			continue
		}
		// The claim and nothing else: the row's owner is the live excluded
		// lease holder, whose next lease can name this very job, and a Release
		// would end that lease under the start it just admitted. A withdrawal
		// decides nothing, so nothing is forwarded.
		res := l.arb.WithdrawDemand(arbiter.Request{Card: entry, Owner: h.owner, JobID: id})
		if res.State != arbiter.DemandWithdrawn && res.State != "not_ready" {
			failed = append(failed, id)
			continue
		}
		l.mu.Lock()
		delete(l.holders, id)
		l.mu.Unlock()
	}
	if len(failed) != 0 {
		return fmt.Errorf("demand: withdrawal failed for %v (rows stay published; the claim expires under the refusal-freshness window)", failed)
	}
	return nil
}

// governedCards derives the arbiter's governed card ids from the VALIDATED
// registry (INV-config-6: config.Load's registry is the one named reader of
// card identity — this enumerates its card ids through the registry's own
// Cards() accessor and never re-parses cards.json).
//
// The card id is the REGISTRY KEY (deployed config: the `card-GPU-…` map keys;
// array form: the entry id or uuid fallback, exactly what decodeCard reports
// through Card.ID()). That is the id persona chains reference
// (INV-config-2/12: every chain entry resolves to a registered card or remote
// slot at load), so the arbiter's governed set and the dispatch chain always
// agree — feeding it any other namespace (e.g. the raw `GPU-…` uuid) fences
// every lease decision as no_card. Remote slots (`remote-<name>`,
// INV-config-8) are chain targets but not physical cards: they live in the
// registry's slot map and are excluded.
//
// Enumeration reads the registry's COMPLETE card set (the audit's durable
// fix): the previous subjects→personas→chains walk dropped any registered card
// no persona referenced, silently un-governing it. Chain resolution itself is
// INV-config-12's load-time rule (validatePersonas), not this composition's.
func governedCards(reg *config.Registry) []string {
	return reg.Cards()
}

// --- the production arbiter VRAM probe (INV-arbiter-6) ---------------------

// The production arbiter vramProbe: free VRAM read from nvidia-smi per card —
// the SAME exact-card measurement design as core/cmd/mg3-execution/vram.go's
// production lifecycle.VRAMProbe. nvidia-smi is already present on the
// deployment's GPU hosts, adds no dependency (ci/frozen_deps.txt is
// unchanged), and addresses the exact card by the operator-pinned GPU UUID
// from the config registry (config.Card.UUID) — never "the first GPU".
//
// A measurement that cannot be taken returns an error, never a fabricated
// zero: INV-arbiter-6 treats an unproven measurement as unproven and fences
// the grant (insufficient_vram), so the honest failure never admits load.

// smiRunFunc runs one measurement command; the seam exists so tests inject
// fake nvidia-smi output (no test ever runs real nvidia-smi).
type smiRunFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// runNvidiaSMI is the production measurement runner. A hung query cannot
// outlive the bounded context FreeMB gives it.
var runNvidiaSMI smiRunFunc = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// smiTimeout bounds one nvidia-smi query (the arbiter's decision cycle must
// never wedge on a hung measurement — the query then errors and the grant
// fences).
const smiTimeout = 5 * time.Second

// nvidiaSMIProbe is the arbiter's production vramProbe over one nvidia-smi
// query per measurement.
type nvidiaSMIProbe struct {
	reg *config.Registry
	run smiRunFunc
}

// newVRAMProbe builds the production exact-card free-VRAM probe over the
// config registry (the card-id -> GPU-UUID map). It is the provider
// wireGateway hands to arbiter.New.
func newVRAMProbe(reg *config.Registry) *nvidiaSMIProbe {
	return &nvidiaSMIProbe{reg: reg, run: runNvidiaSMI}
}

// BlockingProcs counts REAL GPU work processes on the card — the port of the
// original's gpu_blocking_procs:
// "processes still holding real VRAM that are neither exempt nor a llama
// backend". Exclusions, verbatim from the original's: allocations of
// DRAIN_SLACK_MB (512 MiB) or less; the exempt embed unit
// (mg3-embed.service); llama backend units (^mg3-llm-*.service$); and
// the mg3 managed runtime's own unit (its backend children are the llama
// backends of this deployment). The count is the activity truth for
// external/window holders: a dark card (no real work processes) advances the
// abandoned-idle countdown. An unobservable card is an error — the caller
// fails open ("never reap blind", the original).
func (p *nvidiaSMIProbe) BlockingProcs(card string) (int, error) {
	c, ok := p.reg.Card(card)
	if !ok {
		return 0, fmt.Errorf("arbiter: blocking procs: unknown card %q", card)
	}
	uuid := c.UUID()
	if uuid == "" {
		return 0, fmt.Errorf("arbiter: blocking procs: card %q carries no GPU uuid", card)
	}
	ctx, cancel := context.WithTimeout(context.Background(), smiTimeout)
	defer cancel()
	out, err := p.run(ctx, "nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits", "--id="+uuid)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 2 {
			continue
		}
		usedMB, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || usedMB <= blockingSlackMB {
			continue
		}
		unit := pidUnit(strings.TrimSpace(parts[0]))
		if unit == blockingExemptUnit || llamaUnitRe.MatchString(unit) || unit == managedRuntimeUnit {
			continue
		}
		count++
	}
	return count, nil
}

// pidUnit is the original's _pid_unit: the systemd unit
// owning a pid from /proc/<pid>/cgroup, or "" when unknown.
func pidUnit(pid string) string {
	b, err := os.ReadFile("/proc/" + pid + "/cgroup")
	if err != nil {
		return ""
	}
	m := unitFileRe.FindStringSubmatch(string(b))
	if m == nil {
		return ""
	}
	return m[1]
}

const (
	// blockingSlackMB is the original's DRAIN_SLACK_MB (the original source)
	// MG3_GPU_DRAIN_SLACK_MB): allocations at or below this are residue.
	blockingSlackMB = 512
	// blockingExemptUnit is the original's _EXEMPT_UNITS default
	// (the original source): the always-resident embed service.
	blockingExemptUnit = "mg3-embed.service"
	// managedRuntimeUnit is mg3's own execution unit: its backend children are
	// the llama backends of this deployment (the original exempted the
	// mg3-llm-* units; here they are process children of this unit).
	managedRuntimeUnit = "mg3-execution.service"
)

var (
	llamaUnitRe = regexp.MustCompile(`^mg3-llm-[A-Za-z0-9_.@-]+\.service$`)
	unitFileRe  = regexp.MustCompile(`([A-Za-z0-9_.@\-]+\.service)`)
)

// FreeMB reports the card's free VRAM in whole mebibytes from
// `nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits --id=<uuid>`
// (INV-arbiter-6's measurement seam). now is the decision cycle's anchor; the
// nvidia-smi reading is taken live at call time. An unknown card, a missing
// GPU uuid, an unmeasurable query or an unreadable answer is an error (never a
// fabricated zero): the caller treats it as unproven and fences.
func (p *nvidiaSMIProbe) FreeMB(card string, now time.Time) (int, error) {
	c, ok := p.reg.Card(card)
	if !ok {
		return 0, fmt.Errorf("mg3-control: vram probe: unknown card %q", card)
	}
	uuid := c.UUID()
	if uuid == "" {
		return 0, fmt.Errorf("mg3-control: vram probe: card %q carries no GPU uuid", card)
	}
	ctx, cancel := context.WithTimeout(context.Background(), smiTimeout)
	defer cancel()
	out, err := p.run(ctx, "nvidia-smi",
		"--query-gpu=memory.free", "--format=csv,noheader,nounits", "--id="+uuid)
	if err != nil {
		return 0, fmt.Errorf("mg3-control: vram probe on %s: %w", card, err)
	}
	mib, err := parseFreeMiB(out)
	if err != nil {
		return 0, fmt.Errorf("mg3-control: vram probe on %s: %w", card, err)
	}
	return int(mib), nil
}

// parseFreeMiB reads the free-memory answer: one csv field of whole mebibytes.
// A wrong shape or a negative value is an error (an unproven measurement is
// never coerced into a number).
func parseFreeMiB(out []byte) (int64, error) {
	first, _, _ := strings.Cut(string(out), "\n")
	first = strings.TrimSpace(first)
	if first == "" {
		return 0, fmt.Errorf("empty nvidia-smi answer")
	}
	v, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("unreadable nvidia-smi free-memory answer %q", first)
	}
	if v < 0 {
		return 0, fmt.Errorf("nvidia-smi reported negative free memory %d", v)
	}
	return v, nil
}

// unboundListen is the --dry-run socket seam: it satisfies the stream
// listener's constructor with a listener that owns NO OS socket. Everything
// else about the composition is the production one, so a successful dry-run is
// a real readiness verdict — and a dry-run against a host whose services
// already hold the ports cannot fail on an address-in-use bind (or bind
// anything at all).
func unboundListen(string) (net.Listener, error) { return unboundListener{}, nil }

type unboundListener struct{}

func (unboundListener) Accept() (net.Conn, error) {
	return nil, errors.New("dry-run: nothing serves on the unbound listener")
}

func (unboundListener) Close() error   { return nil }
func (unboundListener) Addr() net.Addr { return unboundAddr("dry-run") }

// unboundAddr is the unbound listener's address identity (never a host:port).
type unboundAddr string

func (a unboundAddr) Network() string { return "dry-run" }
func (a unboundAddr) String() string  { return string(a) }
