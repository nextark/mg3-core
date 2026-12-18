package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Control-side D15 stream listener (INV-gateway-8, D15, INV-queue-15).
//
// Control listens on a localhost TCP address; execution connects. Control owns
// the queue dispatch pump: it drives the queue against a stream-backed
// queue.EntryAdmit (OfferEntry sends a job.dispatched TARGETING the chain
// entry the queue's chain walk picked and blocks bounded for the
// job.offer_ack; the legacy Offer/Cancel stay the plain-admit path) and
// consumes the execution->control events:
//
//   - job.offer_ack drives the blocked Offer;
//   - job.result completes the queue job (INV-queue-2) and stores the result
//     for replay (INV-gateway-8);
//   - job.error fails the queue job;
//   - job.quiescent marks the generation's execution ownership released;
//   - profile.state feeds the readiness provider (ReportedProfiles.Apply
//     through the StreamOptions.Profiles sink — the routeFrame consumer that
//     retired the transparent ProfileTap observer), and a departed peer
//     clears the reported truth (PeerDown).
//
// INV-queue-15 chain dispatch (production seam): EntryFree is the listener's
// own accepted-offer bookkeeping — a chain entry is busy from the moment an
// entry-targeted offer is ACCEPTED until that job lands a terminal
// result/error or the peer reports the capability quiescent (the positive idle
// signal). A dead stream alone frees nothing (rule 5 discipline). The read is
// best-effort local truth: an entry that reads free but went busy since is
// corrected by the peer's busy answer at the offer (the queue falls through
// the chain), and an entry that reads busy is skipped without an offer. Entry
// ids are opaque config data (INV-config-5): local cards and remote slots are
// indistinguishable here.
//
// The seam is resumable: on a reconnect it retransmits the un-acked dispatched
// frames (hello exchange first, wire/stream.go rule 4) and both sides dedup by
// (job_id, seq). A dead stream alone does NOT release ownership (rule 5): the
// peer is marked dormant and the generation stays owned until a job.quiescent
// lands or the arbiter reaps the lease.

// dedupWindowMax bounds the listener's inbound (seq) dedup set (failures.md
// Root 11: a seen-set is a surface too) — the client side's bounded-window
// pattern (wire/streamclient.go's dedupWindowMax) applied to this direction.
// The peer's per-direction seq is strictly increasing (wire/stream.go rule 1),
// so when the set overflows the lowest seqs are the oldest: they are dropped
// and a floor is raised — a frame at or below the floor reads as SEEN.
//
// Exact saturation semantics (the floor is fail-safe): a first delivery always
// lands strictly above the floor (the floor trails the highest processed seq by
// the full window, and rule 3's ack-drained, bounded retransmit log keeps
// retransmits near the send head), so it always routes. The floor can only
// ever absorb a RE-DELIVERY of a frame already processed and acked here — on
// saturation a peer re-delivery is possible and is treated as seen (re-acked,
// an idempotent observation; never a second route) while loss is not: no
// undelivered frame can be read as seen. The aged-out entries are counted
// (DedupWindow — the UnroutedFrames counter-ledger style), never silent.
const dedupWindowMax = 8192

// decisionLogMax bounds the outbox's un-acked runtime-frame retention
// (frames: the arbiter's runtime.grant decisions and the wake route's
// runtime.wake demands — one control->execution runtime outbox). Retention is
// ack-exact (applyPeerAck prunes on the peer's rule-3 acks — the client
// piggybacks its processed high-water on every frame it sends); this bound is
// the SAFETY NET for a peer that never acks (failures.md Root 11: a bounded
// surface and a counted drop, never silent), the mirror of
// wire/streamclient.go's retransmitLogMax. A dropped frame is never authority:
// a grant expires and the next decision cycle mints a fresh record; a wake is
// an idempotent recovery nudge the route's caller retries on 503.
const decisionLogMax = 256

// StreamListener is the control end of the control<->execution stream.
type StreamListener struct {
	q    *queue.Queue
	gen  *store
	clk  Clock
	addr string
	ln   net.Listener
	poll time.Duration
	// ackTimeout is the bounded offer->ack wait (offerAckTimeout by default).
	ackTimeout time.Duration
	// live is wire rule 7's pair (stream_liveness.go).
	live wire.Liveness
	// lanes is the dispatch lane count: one per chain entry the registry
	// declares (Queue.EntryCount), fixed at construction, never zero.
	lanes int
	// profiles is the profile-state sink (the routeFrame consumer that
	// retired the transparent ProfileTap observer): wire.EventProfileState
	// routes to its Apply and a departed peer clears the truth through its
	// PeerDown. nil = the frames are counted unrouted, never silently
	// dropped.
	profiles ProfileFeed

	conn net.Conn
	seq  int64
	// stopConn is the per-connection pump-stop; Offer watches it so a dead
	// stream unblocks a blocked offer (a lost stream returns OfferRefused and
	// the pump exits, freeing the slot for the reconnect's retransmit). It is
	// written by serveConn before the pump starts and read by Offer on the same
	// goroutine, so it rides conn/seq under sendMu.
	stopConn  chan struct{}
	sendMu    sync.Mutex // conn, seq, stopConn
	pendingMu sync.Mutex // pending
	recvMu    sync.Mutex // seen, peerSeq
	ownedMu   sync.Mutex // owned
	entryMu   sync.Mutex // busy, entryOf

	// trans serializes offers and terminal bookkeeping for each registry
	// entry. Both paths take the entry lock before pendingMu or entryMu.
	// Keep one stable mutex per entry across idle periods. Transport I/O
	// and ACK waits happen after releasing the entry lock.
	transMu sync.Mutex
	trans   map[string]*sync.Mutex

	pending map[string]*pendingOffer
	// dropped is the frame the offer bound gave up on, by job (pendingMu):
	// kept so the accept that answers it late is placed on the entry it was
	// sent to. Consumed by that answer, replaced by the job's next dropped
	// frame, removed when the job ends.
	dropped map[string]droppedOffer
	// framedAcks: the current peer's hello announced frame_acks, so each of
	// its answers names the frame it is for (N-4b; deliverAck).
	framedAcks atomic.Bool
	// epochAcks: the current peer's hello announced epoch_acks, so each of
	// its answers also names the control epoch of its frame (N-4c).
	epochAcks atomic.Bool
	// epoch is this control process's identity (StreamOptions.Epoch): the
	// hello carries it, and with the seq it names a frame (N-4c).
	epoch string
	// execEpoch is StreamOptions.ExecEpoch (nil: the reconnect pass clears
	// nothing).
	execEpoch func() (time.Time, bool)
	// decisions is the runtime outbox's retention (the arbiter's decision
	// sink — SendDecision — and the wake route's sink — SendWake): sent
	// runtime.grant / runtime.wake frames held for retransmit until the peer
	// acks them (ack-exact, bounded by decisionLogMax; decisionDropped counts
	// the safety-net drops).
	decisions       []wire.Frame
	decisionDropped int
	seen            map[int64]bool
	// floor is the bounded dedup's fail-safe horizon (dedupWindowMax): every
	// seq at or below it reads as SEEN. dedupEvicted counts the dedup-evidence
	// entries a floor raise aged out (the saturation record — counted, never
	// silent).
	floor        int64
	dedupEvicted int
	peerSeq      int64 // highest peer-direction seq processed (rule 3's ack coordinate)
	owned        map[string]ownedJob

	// busy maps a chain entry to the jobs it currently occupies (accepted
	// entry-targeted offers, not yet terminal/quiescent); entryOf is the
	// job->entry reverse. An entry holds a SET of marks because a model whose
	// backend declares max_concurrent_jobs > 1 admits that many concurrent
	// generations on one card (INV-execution-1 as amended). They are the
	// EntryFree/EntryLoad local truth (INV-queue-15).
	busy    map[string]entryBusy
	entryOf map[string]string
	// lastSlot is the slot-idle sink's last slot.state report per entry
	// (slotidle.go — the snapshot-replaces-previous idiom of profile.state;
	// L311). The idle report triggers the reconcile; the map is the replay
	// record (a report is at-least-once).
	lastSlot   map[string]wire.SlotState
	slotIdleMu sync.Mutex
	// lastSlotRev is the slot-idle sink's freshness guard (review 2026-12-11 blocker 2): the highest slot.state
	// revision seen per entry. A report whose revision does not advance is stale
	// or a duplicate delivery and never re-reconciles (the actor's revision is
	// monotonic per process). Zero on an actor from before the addition (the
	// freshness guard is inert — the legacy behavior).
	lastSlotRev map[string]uint64
	// peerEpoch is the LIVE execution peer's process identity (its hello's
	// Epoch, review 2026-12-11 blocker 2): a slot.state report whose Epoch
	// is set and differs names another execution process and never reconciles the
	// live one's rows. "" (a peer from before the addition, or a plain fake
	// hello) disables the epoch guard (the legacy behavior). Guarded by
	// slotIdleMu (it rides the same reconnect path as the lastSlotRev reset).
	peerEpoch string
	// lifecycle is the Device-A lifecycle verbs' CORRELATED result per entry
	// (review 2026-12-11 blocker 1): the
	// execution plane's actor reports the device transition's drain proof or
	// named refusal as wire.LifecycleResult; the stop/start routes read it so
	// the caller reads stopped/started or switch_not_idle instead of only a
	// submission receipt. Snapshot-replaces-previous per entry (the same
	// idiom as lastSlot). lifecycleMu guards it; lifecycleWait carries a
	// waiter the routes block on for the correlated answer of the demand they
	// just sent (bounded — a silent plane reads pending, never a fake result).
	lifecycle     map[string]wire.LifecycleResult
	lifecycleMu   sync.Mutex
	lifecycleWait map[string]chan wire.LifecycleResult
	// restart is the restart route's read of the correlated restart results: the
	// execution plane's Manager.Restart reports the drain proof `restored` or the
	// refusal as wire.RestartResult; the route reads it so the caller reads restored
	// or the refusal instead of only a submission receipt. Snapshot-replaces-previous
	// per (entry, unit) (the same idiom as lifecycle). restartMu guards it;
	// restartWait carries a waiter the route blocks on for the correlated answer of
	// the demand it just sent (bounded — a silent plane reads pending, never a fake
	// result). restartSink clears the arbiter's bounded restart window at the
	// correlated result (the PRIMARY clear — the unit is back).
	restart       map[string]wire.RestartResult
	restartMu     sync.Mutex
	restartWait   map[string]chan wire.RestartResult
	restartSink   func(wire.RestartResult)
	restartSinkMu sync.Mutex
	// holds are the entries whose answer is already known (entryhold.go,
	// CO-9): queue.EntryHold's local truth.
	holds entryHolds
	// slotIdleTerminalSink is a TEST SEAM (review 2026-12-11 blocker 2): when set, the slot-idle reconcile's
	// attempt-scoped terminalize records the terminalized (jobID, entry) here so
	// an external contract test can assert the scoped terminalize deterministically
	// (the "confirmed zombie fails exactly once" acceptance) without polling the
	// durable row. Nil in production (the durable row + generation are the
	// evidence). Set through SetSlotIdleSinkForTest.
	slotIdleTerminalSink func(jobID, entry string)
	slotIdleSinkMu       sync.Mutex

	// offerSeam is a TEST SEAM (the slotIdleTerminalSink precedent): offer()
	// runs it under the entry's transition lock, AFTER the generation stamp
	// read (REWORK F1's stamp-under-lock rule) and BEFORE the pending
	// bookkeeping — the deterministic mid-offer window the stamp-window test
	// opens. Nil in production. Set through SetOfferSeamForTest.
	offerSeam   func()
	offerSeamMu sync.Mutex

	// frame accounting (failures.md Root 11: the stream boundary never drops a
	// frame silently). progress is the live per-job Progress accumulator (the
	// latest frame per tracked job; entries clear when the job goes terminal).
	// unrouted counts frames that decoded but have no consumer on this side,
	// keyed by frame kind. frameErr records the routing failure that ended the
	// last connection (a malformed frame is a protocol error: the connection
	// ends loudly and the resumable seam recovers on reconnect).
	accMu         sync.Mutex // progress, unrouted, dispositioned, frameErr
	progress      map[string]wire.Progress
	unrouted      map[string]int
	dispositioned map[string]int
	frameErr      error

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	// render is the render lane the pumps' seam delegates the render
	// channel to (queue.RenderAdmit). nil (unwired)
	// answers every render entry not free and every render offer refused:
	// render rows then wait, held executor_absent.
	renderMu sync.Mutex
	render   *RenderLane
}

// SetRenderLane wires the render lane (the gateway Server's, RenderLane()).
func (s *StreamListener) SetRenderLane(l *RenderLane) {
	s.renderMu.Lock()
	s.render = l
	s.renderMu.Unlock()
}

// RenderLane answers the wired render lane (nil before SetRenderLane): the
// serving boot rebuilds it and starts its sweeper after the boot recovery.
func (s *StreamListener) RenderLane() *RenderLane { return s.renderLane() }

func (s *StreamListener) renderLane() *RenderLane {
	s.renderMu.Lock()
	defer s.renderMu.Unlock()
	return s.render
}

// RenderEntryFree implements queue.RenderAdmit by delegating to the render
// lane; unwired, no entry is free for a render job.
func (s *StreamListener) RenderEntryFree(entry, executor string, priority int) bool {
	l := s.renderLane()
	return l != nil && l.RenderEntryFree(entry, executor, priority)
}

// OfferRender implements queue.RenderAdmit by delegating to the render lane;
// unwired, every render offer is refused.
func (s *StreamListener) OfferRender(entry string, d wire.Dispatched) queue.OfferOutcome {
	l := s.renderLane()
	if l == nil {
		return queue.OfferRefused
	}
	return l.OfferRender(entry, d)
}

// RenderHoldCause implements queue.RenderHoldCause (display): the lane's
// cause, executor_absent when unwired.
func (s *StreamListener) RenderHoldCause(entry, executor string, priority int) string {
	l := s.renderLane()
	if l == nil {
		return queue.ExecutorAbsent
	}
	return l.RenderHoldCause(entry, executor, priority)
}

// renderOn reports the render job running on entry (or an offer in flight
// there): the LLM channel reads the entry busy then.
func (s *StreamListener) renderOn(entry string) (string, bool) {
	l := s.renderLane()
	if l == nil {
		return "", false
	}
	return l.RenderBusy(entry)
}

// offerAckTimeout bounds one offer's wait for the peer's offer_ack. The doc's
// "blocks bounded" discipline is enforced here: a silent or lost ack must never
// wedge the single dispatch pump permanently. The bound generously covers the
// peer's own bounded decision path (its readiness probe plus its lease round
// trip, both capped at 5s on that side); past it the offer answers Busy — the
// queue re-offers the still-queued job under its INV-queue-8 discipline and a
// late accept is adopted at deliverAck (the row converges to running).
const offerAckTimeout = 90 * time.Second // must outlast the admission
// pipeline (arbiter acquire + ensure + readiness probe measured at 26-40s on
// 2026-10-31): an offer abandoned at 15s timed out before the actor could
// answer accepted, so NO request could enter a warm card and every turn was
// re-offered as busy until one admission happened to fit the window. Kept at
// 90s by AU-6: a peer that went silent now ends the offer through stopConn
// within the idle bound (wire rule 7); this bound covers a LIVE slow actor.

// pendingOffer is the job's ONE outstanding control->execution dispatch: a
// frame sent (or retained for the reconnect's retransmit) whose answer has not
// come. While it stands no other frame for the job goes out (N-4: the peer may
// hold it, and the execution side runs every dispatched frame it reads, so a
// second frame to another entry ran the job twice). Its answer resolves it
// exactly once, in deliverAck: handed to the offer() blocked on it (waiting),
// or, with no offer() waiting (the stream died under the wait and the
// reconnect retransmitted the frame), applied by deliverAck itself.
type pendingOffer struct {
	frame wire.Frame
	ch    chan wire.OfferAck // the answer, sent once and only to a waiting offer()
	entry string             // the chain entry the frame targets ("" = legacy un-targeted)
	// waiting: an offer() is blocked on ch. Guarded by pendingMu.
	waiting bool
	// adopting: the peer accepted the frame with no offer() waiting and
	// deliverAck is landing the accept; the offer stays outstanding until the
	// row reads running, so no lane offers the job in between. pendingMu.
	adopting bool
}

// droppedOffer is a dispatched frame the offer bound gave up on.
type droppedOffer struct {
	seq   int64  // the frame's envelope seq (what a framed answer names)
	entry string // the chain entry it was sent to
}

// busyMark is one entry-targeted dispatch the listener believes is still
// running on its chain entry. An entry holds a SET of marks: a model whose
// backend declares max_concurrent_jobs > 1 (models.json, INV-execution-1 as
// amended) admits that many independent generations on one card, so the entry
// tracks one mark per accepted job instead of a single occupant.
type busyMark struct {
	jobID string
	// since is when the mark was taken (the offer): a QUEUED row younger
	// than the ack bound is an accept whose row CAS has not landed yet, never
	// debris (EntryLoad's reconciliation).
	since time.Time
}

// entryBusy is the set of job marks an entry currently holds. A serial model
// (capacity 1) holds at most one; a concurrent model holds up to its capacity.
// The marks live in a slice OWNED by the map value, so every mutation writes
// the result back through the same owner — the busy map is
// map[string]entryBusy (a VALUE type), so a method on a copy would silently
// drop the write-back (the 2026-12-05 double-count: unmark A left [B,B]).
// Callers that mutate MUST write the entry back (s.busy[entry] = b) or delete
// it when it empties; the helpers below report whether the set became empty.
type entryBusy struct {
	marks []busyMark
}

// has reports whether jobID is marked on the entry.
func (e *entryBusy) has(jobID string) bool {
	for _, m := range e.marks {
		if m.jobID == jobID {
			return true
		}
	}
	return false
}

// remove drops jobID's mark, reporting whether the mark was found and whether
// the entry became empty. The caller OWNS the write-back: when the entry still
// holds marks it MUST store the result back (s.busy[entry] = e), and when it is
// empty it MUST delete the map key. entryBusy.remove never mutates the map
// itself — it only rebuilds e.marks.
func (e *entryBusy) remove(jobID string) bool {
	out := e.marks[:0]
	found := false
	for _, m := range e.marks {
		if m.jobID == jobID {
			found = true
			continue
		}
		out = append(out, m)
	}
	e.marks = out
	return found && len(e.marks) == 0
}

// ownedJob is a dispatched+accepted job whose generation ownership is not yet
// released.
type ownedJob struct {
	jobID string
	genID string
}

// StreamOptions configures a StreamListener.
type StreamOptions struct {
	// GenStorePath is the generation store file ("", default path).
	GenStorePath string
	// Addr is the listen address (default 127.0.0.1:9101).
	Addr string
	// Poll is the dispatch-loop poll interval when no job is dispatched.
	Poll time.Duration
	// AckTimeout bounds one offer's wait for its offer_ack (default
	// offerAckTimeout). It is injectable for tests (the Poll precedent).
	AckTimeout time.Duration
	// Profiles receives the routed profile.state traffic and the peer's
	// departure (nil = profile.state frames are counted unrouted).
	Profiles ProfileFeed
	// Clock injects time (tests).
	Clock Clock
	// Conn overrides the listener (tests): an already-bound net.Listener.
	Conn net.Listener
	// Liveness is wire rule 7's ping interval and idle bound (nil =
	// wire.DefaultLiveness; tests pass smaller values).
	Liveness *wire.Liveness
	// Epoch is this control process's identity (N-4c; core/cmd/mg3-control
	// measures it: pid and kernel start ticks). The hello carries it and an
	// answer naming another epoch answers a frame of another control
	// process. "" announces none, as a control from before N-4c.
	Epoch string
	// ExecEpoch measures the start of the oldest live execution-plane process
	// (core/cmd/mg3-control reads /proc). Every execution-stream handshake
	// re-applies boot recovery's restart rule with it (reconcileRunning): a
	// running row that started before that process was accepted by a dead
	// one and is terminalized `worker_restarted`. nil, or an unmeasured
	// epoch, clears nothing.
	ExecEpoch func() (time.Time, bool)
}

// ErrNoChainEntries refuses a listener over a registry with no chain entry
// (no card, no remote slot): it would run no dispatch lane at all.
var ErrNoChainEntries = errors.New("stream listener: the registry declares no chain entry (card or slot); no dispatch lane")

// NewStreamListener builds a control-side stream listener.
func NewStreamListener(q *queue.Queue, opts StreamOptions) (*StreamListener, error) {
	lanes := q.EntryCount()
	if lanes == 0 {
		return nil, ErrNoChainEntries
	}
	addr := opts.Addr
	if addr == "" {
		addr = "127.0.0.1:9101"
	}
	clk := opts.Clock
	if clk == nil {
		clk = realClock{}
	}
	poll := opts.Poll
	if poll == 0 {
		poll = 10 * time.Millisecond
	}
	ackTimeout := opts.AckTimeout
	if ackTimeout <= 0 {
		ackTimeout = offerAckTimeout
	}
	live, err := wire.ResolveLiveness(opts.Liveness)
	if err != nil {
		return nil, fmt.Errorf("stream listener: %w", err)
	}
	ln := opts.Conn
	if ln == nil {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("stream listener: listen %s: %w", addr, err)
		}
		ln = l
	}
	gs, err := openGenStore(opts.GenStorePath)
	if err != nil {
		return nil, err
	}
	return &StreamListener{
		q:             q,
		gen:           gs,
		clk:           clk,
		addr:          ln.Addr().String(),
		ln:            ln,
		poll:          poll,
		ackTimeout:    ackTimeout,
		live:          live,
		epoch:         opts.Epoch,
		execEpoch:     opts.ExecEpoch,
		lanes:         lanes,
		profiles:      opts.Profiles,
		pending:       map[string]*pendingOffer{},
		dropped:       map[string]droppedOffer{},
		seen:          map[int64]bool{},
		owned:         map[string]ownedJob{},
		busy:          map[string]entryBusy{},
		entryOf:       map[string]string{},
		trans:         map[string]*sync.Mutex{},
		lastSlot:      map[string]wire.SlotState{},
		lastSlotRev:   map[string]uint64{},
		lifecycle:     map[string]wire.LifecycleResult{},
		lifecycleWait: map[string]chan wire.LifecycleResult{},
		restart:       map[string]wire.RestartResult{},
		restartWait:   map[string]chan wire.RestartResult{},
		progress:      map[string]wire.Progress{},
		unrouted:      map[string]int{},
		dispositioned: map[string]int{},
		stop:          make(chan struct{}),
	}, nil
}

// Addr is the bound address.
func (s *StreamListener) Addr() string { return s.addr }

// Serve accepts one execution peer at a time and serves it until Stop. A second
// connect while one is serving is a protocol error (closed).
func (s *StreamListener) Serve() {
	var active atomic.Bool
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
			}
			continue
		}
		if active.Load() {
			// Second peer while one is serving: protocol error.
			_ = conn.Close()
			continue
		}
		active.Store(true)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(conn, &active)
		}()
	}
}

// serveConn serves one connection: hello exchange, then the reader goroutine and
// the dispatch pump. It returns when the peer's stream dies.
func (s *StreamListener) serveConn(conn net.Conn, active *atomic.Bool) {
	// SEQUENCE SPACE PER CONNECTION (2026-10-31, the dropped-accept/lost-result
	// root): the peer's seq counter restarts with each of ITS processes, so a
	// new connection carries a fresh sequence space. Keeping the old floor ate
	// the new peer's early frames as "duplicates" — silently ACKED and lost:
	// accept acks vanished (zombie queue rows) and results vanished (callers
	// spun forever). The retransmit rules cover loss across the wire; the
	// dedup window is strictly per-connection.
	s.recvMu.Lock()
	s.seen = map[int64]bool{}
	s.floor = 0
	s.recvMu.Unlock()
	// Reported profile state never outlives the peer that reported it: a new
	// peer starts from the truthful "nothing reported", and a dead peer
	// clears the truth (the provider's PeerDown — no stale "loaded" fiction).
	// The clearing defer is registered FIRST so it runs LAST: the accept
	// window closes before the truth clears, and a reconnect can never race
	// the teardown.
	defer s.profilePeerDown()
	defer active.Store(false)
	defer conn.Close()
	s.profilePeerDown()

	stop := make(chan struct{})

	// wire/stream.go rule 4: the first frame in each direction is a hello; the
	// receiver answers with its own hello; both sides then retransmit the
	// un-acked frames. handshake publishes conn with its hello (openConn).
	hello, err := s.handshake(conn, stop)
	if err != nil {
		return
	}
	// An execution peer has (re)connected: rows a dead execution process
	// accepted can never complete, whatever this control process remembers.
	s.reconcileRunning()
	// D5 reconcile gate (Packet 2): before the entries reopen to dispatch on
	// this stream, recreate the continuation claims of their durable terminal
	// rows whose grace is still open (the recorded deadline — the queue's
	// ReconcileClaims rule). A foreign job offered before the gate would read
	// a free slot with the claim missing; the gate closes it on the reconnect
	// path exactly as BootRecover does on the boot path.
	s.reconcileClaimsEntries(float64(s.clk.Now().Unix()))
	live := hello.Liveness
	s.framedAcks.Store(hello.FrameAcks)
	s.epochAcks.Store(hello.EpochAcks)
	// The LIVE execution peer's process identity (review 2026-12-11 blocker 2): a slot.state report whose Epoch
	// differs names another execution process and never reconciles the live
	// one's rows. A plain hello (no Epoch) reads "" — the epoch guard is inert
	// (the legacy behavior). An INCARNATION CHANGE (the peer's hello announces a
	// DIFFERENT non-empty epoch than the last live peer's) resets lastSlotRev:
	// a restarted execution process's revision sequence restarts at 1, so without
	// the reset the freshness guard (the entry's last-seen revision) filters the
	// restarted process's genuine reports FOREVER — a genuine missing-terminal
	// zombie on a restarted entry would never reconcile until a control restart
	// (review 2026-12-12 rework, blocker 2 follow-up).
	s.slotIdleMu.Lock()
	if s.peerEpoch != "" && hello.Epoch != "" && s.peerEpoch != hello.Epoch {
		s.lastSlotRev = map[string]uint64{}
		log.Printf("slot_idle_epoch_change: the execution peer restarted (%s -> %s); the slot-idle freshness guard's revisions reset",
			s.peerEpoch, hello.Epoch)
	}
	s.peerEpoch = hello.Epoch
	s.slotIdleMu.Unlock()
	if hello.FrameAcks && !hello.EpochAcks {
		log.Printf("stream_epoch_acks peer=legacy (the execution hello announced no epoch_acks: its offer answers are matched by seq alone)")
	}
	if !hello.FrameAcks {
		log.Printf("stream_frame_acks peer=legacy (the execution hello announced no frame_acks: its offer answers resolve by job)")
	}
	// Rule 7: the pinger is NOT in wg — its write is bounded (writeFrame),
	// so it never holds the teardown, and it exits on stop.
	if live {
		go s.pinger(conn, stop)
	} else {
		log.Printf("stream_liveness peer=legacy ping=off idle_bound=off (the execution hello announced no rule-7 liveness)")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.readLoop(conn, stop, live)
	}()

	s.pump(stop)
	wg.Wait()
}

// handshake exchanges hellos and retransmits un-acked dispatched frames. It
// returns the peer's hello (rule-7 liveness, N-4b frame acks).
func (s *StreamListener) handshake(conn net.Conn, stop chan struct{}) (wire.HelloPayload, error) {
	// A reconnect supersedes the local busy bookkeeping: the terminal/quiesce
	// events that clear a busy mark may have been lost in the break (a lost
	// stream is not a running job), and the peer re-reports its live state
	// after the handshake. Without this reset a lost terminal pins the entry
	// busy forever and the pump never offers again.
	s.entryMu.Lock()
	s.busy = map[string]entryBusy{}
	s.entryMu.Unlock()
	if err := s.openConn(conn, stop); err != nil {
		return wire.HelloPayload{}, err
	}
	// Bounded hello read (wire.handshakeTimeout): a half-open peer must fail
	// the handshake and free the accept slot, never park serveConn (2026-10-31
	// the no_conn wedge).
	_ = conn.SetReadDeadline(time.Now().Add(wire.HandshakeTimeout))
	pf, err := wire.ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return wire.HelloPayload{}, err
	}
	if pf.Kind != wire.EventHello {
		return wire.HelloPayload{}, fmt.Errorf("stream listener: expected hello, got %s", pf.Kind)
	}
	hello, err := wire.DecodeHello(pf)
	if err != nil {
		return wire.HelloPayload{}, err
	}
	// The peer's hello is processed traffic on its direction (rule 3's ack
	// coordinate includes it).
	s.notePeerSeq(pf.Seq)
	if err := s.writeFrame(conn, s.helloFrame()); err != nil {
		return wire.HelloPayload{}, err
	}
	s.retransmit(conn)
	return hello, nil
}

// readLoop reads execution->control frames until the stream dies, then closes
// stop. It dedups by recv seq within the bounded dedup window (dedupWindowMax;
// wire/stream.go rule 2), routes the rest, and
// ACKS every accepted frame (rule 3: a dedicated stream.ack carrying this
// side's processed high-water, so the peer's retransmit retention drains and
// retransmits stay rare — a retransmitted duplicate is re-acked, an
// idempotent observation). A frame the boundary cannot route (malformed
// payload) fails the connection loudly and is NOT acked: the error stays
// readable (FrameError) and the pump unblocks — the frame is never silently
// skipped (failures.md Root 11). On a liveness connection every read is
// bounded (armIdle, wire rule 7).
func (s *StreamListener) readLoop(conn net.Conn, stop chan struct{}, live bool) {
	// CUMULATIVE ACKS (2026-11-02, the live-delta flood): the rule-3 ack
	// carries the processed HIGH-WATER, so one ack after a burst of frames
	// says exactly what one ack per frame said. The reader acks when the
	// socket has nothing more buffered (a lone frame is acked at once, as
	// before) or after ackBatchMax consumed frames — never two writes per
	// token delta while a turn streams.
	br := bufio.NewReader(conn)
	unacked := 0
	for {
		if live && !s.armIdle(conn) {
			close(stop)
			return
		}
		f, err := wire.ReadFrame(br)
		if err != nil {
			s.noteReadEnd(err)
			close(stop)
			return
		}
		if f.Kind == wire.EventHello || f.Kind == wire.EventAck || f.Kind == wire.EventPing {
			// Transport traffic (rule 4 resync / the peer's rule-3 frame ack /
			// its rule-7 ping): its seq is processed traffic on the peer's
			// direction, its Ack prunes this side's retention, and there is no
			// job-level action and no stream.ack in answer.
			s.notePeerSeq(f.Seq)
			s.applyPeerAck(f.Ack)
			continue
		}
		s.recvMu.Lock()
		// Bounded dedup (dedupWindowMax): a seq at or below the floor reads
		// as SEEN, and only a first (non-dup) delivery enters the set — a
		// below-floor re-delivery must never re-enter it (that would re-grow
		// the bound surface).
		dup := s.seen[f.Seq] || f.Seq <= s.floor
		s.recvMu.Unlock()
		s.applyPeerAck(f.Ack)
		if !dup {
			if err := s.routeFrame(f); err != nil {
				// Loud failure (unidentifiable garbage — the fail-loudly
				// protocol error): the frame is NOT marked seen, NOT counted
				// consumed and NOT acked (rule 3: a rejected frame must end
				// the stream, never ack). The 2026-10-29 factory fix's
				// ordering half: the pre-change code marked seen and advanced
				// the ack high-water BEFORE routing, so this frame's
				// retransmitted duplicate later read as SEEN and was
				// re-acked — the terminal was silently lost and the job
				// zombified (the result-eating factory's loss mechanism).
				s.accMu.Lock()
				s.frameErr = err
				s.accMu.Unlock()
				close(stop)
				return
			}
			// Consumed (routed or dispositioned): only now does the frame
			// enter the dedup set and the rule-3 processed high-water.
			s.markConsumed(f.Seq)
		}
		unacked++
		if br.Buffered() > 0 && unacked < ackBatchMax {
			continue // more frames already here: ack the batch's high-water once
		}
		unacked = 0
		if err := s.ackAccepted(conn); err != nil {
			// The ack could not be written: the stream is dead (like a read
			// failure) and the peer recovers through reconnect + retransmit.
			close(stop)
			return
		}
	}
}

// ackBatchMax bounds how many consumed frames one cumulative ack may cover
// while the socket keeps delivering: well under the peer's retransmit
// retention (wire/streamclient.go retransmitLogMax) so a burst never trips
// its counted safety net.
const ackBatchMax = 256

// markConsumed records a frame as CONSUMED (routed or dispositioned) — the
// only place the dedup set and the rule-3 processed high-water advance. A
// frame that failed to route is never marked: its retransmitted duplicate must
// re-attempt the route (the wire contract's "fails the connection loudly and
// is NOT acked" — never a silent drop, failures.md Root 11).
func (s *StreamListener) markConsumed(seq int64) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	s.seen[seq] = true
	if seq > s.peerSeq {
		s.peerSeq = seq
	}
	if len(s.seen) > dedupWindowMax {
		// Rule 1: seq is strictly increasing per direction, so the lowest
		// seqs are the oldest — drop them and raise the floor (fail-safe:
		// at-or-below the floor reads as seen). Counted, never silent.
		s.floor = seq - dedupWindowMax
		for q := range s.seen {
			if q <= s.floor {
				delete(s.seen, q)
				s.dedupEvicted++
			}
		}
	}
}

// pump runs the queue dispatch loop against the stream-backed EntryAdmit seam.
// It fills a slot per accepted offer and SLEEPS BETWEEN PASSES: on the queue's
// event-driven wake (RegisterWake — new work admitted) or, as the bounded
// fallback for eventless state changes (a refused job's cooldown lapsing, a
// card freeing), the poll interval. The 2026-10-30 burn root was the old
// 10ms poll hammering full-table scans whether or not anything changed.
// A transient dispatch error NEVER ends the pump (only the stream's stop does):
// an exiting pump froze every lane until a process restart
// (TestListenerLostAckDoesNotWedgeThePump's invariant, 2026-10-29).
func (s *StreamListener) pump(stop chan struct{}) {
	wake := s.q.RegisterWake()
	wait := func() bool {
		select {
		case <-stop:
			return false
		case <-wake:
			return true
		case <-time.After(s.poll):
			return true
		}
	}

	// PER-CARD LANES (operator 2026-10-31: "one queue but each card has its
	// own lane"): one pump PER LANE over the single queue. A stuck or slow
	// offer on one lane never delays another lane's dispatch — the old single
	// pump froze up to 90s behind any unanswered offer while a free card with
	// queued work sat idle. INV-queue-15 chain preference is unchanged:
	// offerChain walks each job's chain in declared order. One lane per chain
	// entry the registry declares (s.lanes); the lanes are peers over ONE
	// queue and the queue's claim guard keeps a job's offer on exactly one.
	//
	// The lanes are serve goroutines (CO-17b): Stop waits for them (s.wg; the
	// calling serveConn holds a count, so the Add never races the Wait). Out
	// of the wait group they ran on past Stop into the closed stores. A lane
	// exits at its next wait after stop; until then an offer it makes goes
	// out after the next connection's hello (openConn) or not at all.
	for lane := 0; lane < s.lanes; lane++ {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for {
				_, out, err := s.q.Dispatch(s)
				if err != nil {
					if !wait() {
						return
					}
					continue
				}
				if out == queue.OfferAccepted {
					// The job is running (offer recorded its generation
					// ownership at the accept, INV-gateway-8).
					continue // accepted: loop immediately to fill the next slot
				}
				// No queued job, refused, or the offer could not be sent
				// (stream lost). Sleep until the next wake or the fallback poll.
				if !wait() {
					return
				}
			}
		}()
	}
}

// recordOwned tracks an accepted job's generation ownership so the peer's
// job.quiescent (the job's own, or the release-all) can release it
// (INV-gateway-8). The actor owns the generation from its accept, so the
// record is taken at the accept itself (offer, deliverAck's late accept),
// before the queue row can read running: recorded after that write, a
// release-all landing in between found nothing owned and the generation
// stayed owned forever (the 2026-11-12 quiescent flake). The ownedMu guards
// the map against the reader's release. A missing generation row is a no-op
// (the job has no generation to release).
func (s *StreamListener) recordOwned(jobID string) {
	genID, ok, err := s.gen.genForQueueJob(jobID)
	if err != nil || !ok {
		return
	}
	s.ownedMu.Lock()
	s.owned[jobID] = ownedJob{jobID: jobID, genID: genID}
	s.ownedMu.Unlock()
}

// routeFrame dispatches one execution->control event (routeFrame never blocks).
//
// The wire contract (wire/stream.go) rides the event kind in the frame
// ENVELOPE, not its payload, so the payload is decoded by the envelope kind
// (wire.DecodePayload) — never re-wrapped into a tagged object first.
//
// No frame is ever dropped silently (failures.md Root 11). Three outcomes:
//
//   - routed: the consuming kinds (offer_ack, result, error, quiescent) drive
//     the queue/generation state (job.quiescent names the job that went idle
//     and releases exactly its generation; an empty one releases every owned
//     generation, the release-all this listener owns and Quiescent.Validate
//     admits — see quiesce),
//     job.progress accumulates into the live
//     per-job accumulator (ProgressFor — the Phase-3 display seam reads it),
//     and profile.state feeds the readiness provider (noteProfile);
//   - counted: a frame that decoded but has no consumer on this side is
//     recorded in the UnroutedFrames ledger (bounded by the wire's closed kind
//     vocabulary), observable by tests and operators, never forgotten;
//   - loud failure: a frame that cannot be decoded (a payload that is not a
//     JSON object, malformed for its declared kind, or one its Validate
//     rejects) is a protocol error — routeFrame returns a named error and the
//     connection ends, so the peer reconnects and the resumable seam
//     retransmits (a silently skipped result would strand generation
//     ownership forever).
func (s *StreamListener) routeFrame(f wire.Frame) error {
	ev, err := wire.DecodePayload(f.Kind, f.Payload)
	if err != nil {
		// 2026-10-29 wiring-audit decision (factory fix, invariant 3): an
		// identifiably job-terminal frame (job.result / job.error naming a job
		// the queue holds) that still fails validation terminalizes that job
		// with the NAMED error `result_invalid:<detail>` and is then consumed
		// (acked) — no reconnect flap, no zombie, never a fake success.
		// Anything else stays the fail-loudly protocol error below.
		if s.dispositionRejectedTerminal(f, err) {
			return nil
		}
		return err
	}
	switch e := ev.(type) {
	case wire.OfferAck:
		s.deliverAck(e)
	case wire.Result:
		// D3: the terminal transition runs UNDER the entry's transition lock,
		// terminal-first — the queue's terminal write (CompleteResult →
		// completeWith: the done row, its turn-end anchor AND the protected
		// coder's continuation claim, all inside the queue's termMu section)
		// lands BEFORE the busy mark clears and BEFORE the wake. complete()
		// carries the entry-free wake (freeEntryJob), so the order inside the
		// lock is: terminal CAS (claim created) → mark clear → wake. The old
		// order (clearBusyFor first) exposed a free slot with no claim: a
		// dispatch pass reading the seam's load in that window saw a free
		// slot, picked a foreign job and handed it the continuation's slot
		// (the 04:40 2026-12-13 incident). The offer's re-validation at
		// markEntryBusy (the generation stamp, below) is the second guard;
		// this order is the first.
		s.withEntryTransition(e.JobID, func() {
			s.complete(e)
			s.clearBusyFor(e.JobID)
		})
	case wire.Err:
		// D3: the same serialized terminal-first transition as Result — the
		// queue's terminal (Fail, with its claim release) lands before the
		// mark clears and the wake. fail() carries the entry-free wake
		// (freeEntryJob), so the order inside the lock is: terminal CAS
		// (claim released) → mark clear → wake. The launch-budget special
		// case keeps its place: it is a re-queue, not a terminal (the typed
		// code re-queues the bounded attempt; the entry's bookkeeping still
		// runs through the same transition — the claim is not a terminal's,
		// so no claim write precedes the mark clear here).
		s.withEntryTransition(e.JobID, func() {
			if e.Code == wire.CodeLaunchBudgetExceeded {
				s.launchBudget(e.JobID)
			} else {
				s.fail(e.JobID, e.Code, e.Msg, e.IncidentID)
			}
			s.clearBusyFor(e.JobID)
		})
	case wire.Quiescent:
		s.quiesce(e)
	case wire.Chunk:
		// Live token deltas (the retired queue_stream's live chunks): straight
		// to the live-display bus for the job's blocked streaming caller.
		liveChunks.pub(e.JobID, e.Delta)
		// The live decode-rate feed: one
		// arrived token stamps the job's entry — the rows read's per-entry
		// aggregate tok/s. The entry is the dispatch bookkeeping's (entryOf:
		// the entry-targeted offer marked it); a job with no entry-targeted
		// mark feeds nothing (the execution side owns that choice — the
		// gateway never invents an entry). Fire-and-forget: a display read
		// never blocks a stream.
		if entry := s.liveRateEntry(e.JobID); entry != "" {
			s.q.LiveTokenTick(entry, float64(s.clk.Now().Unix()))
		}
	case wire.Progress:
		s.noteProgress(e)
	case wire.ProfileState:
		s.noteProfile(e)
	case wire.SlotState:
		// The L311 disclosed wire exposure (slot.state): the actor's phase
		// report feeds the slot-idle sink — an idle report with no running
		// job reconciles the entry's zombie running rows. The frame itself
		// carries no terminal authority beyond that reconcile.
		s.noteSlotState(e)
	case wire.LifecycleResult:
		// The Device-A lifecycle verbs' CORRELATED result (review 2026-12-11 blocker 1): the execution plane's
		// actor reports the device transition's drain proof or named refusal.
		// Record it per entry and wake the stop/start route's waiter so the
		// caller reads stopped/started or switch_not_idle instead of only a
		// submission receipt. The frame carries no terminal authority beyond
		// the lifecycle receipt (it never moves a queue row).
		s.noteLifecycleResult(e)
	case wire.RestartResult:
		// The config-driven resident restart's CORRELATED result: the execution
		// plane's Manager.Restart reports the drain proof (`restored`) or the named
		// refusal. Record it per (entry, unit) and wake the route's waiter so the
		// caller reads restored or the refusal instead of only a submission receipt.
		// The arbiter's bounded restart window is cleared here (the correlated result
		// is the PRIMARY clear — the unit is back).
		s.noteRestartResult(e)
	default:
		// Decoded but unconsumed (e.g. a control-bound kind echoed back by the
		// peer): counted and observable, never silently discarded.
		s.noteUnrouted(f.Kind)
	}
	return nil
}

// noteProgress routes one job.progress frame into the live accumulator: the
// latest frame per tracked job is kept (ProgressFor reads it), and the entry
// clears when the job goes terminal. A frame for a job this listener never
// dispatched is not state it owns — it is counted as unrouted instead of
// growing the accumulator without bound.
func (s *StreamListener) noteProgress(p wire.Progress) {
	if !s.trackedJob(p.JobID) {
		s.noteUnrouted(wire.EventProgress)
		return
	}
	s.accMu.Lock()
	s.progress[p.JobID] = p
	s.accMu.Unlock()
}

// noteProfile routes one profile.state frame to the readiness provider (the
// routeFrame sink that retired the transparent ProfileTap observer): a
// reported snapshot REPLACES the previous one (the provider's Apply — the
// stream's at-least-once delivery stays idempotent). With no provider wired
// the frame is decoded but unconsumed on this side — counted in the
// UnroutedFrames ledger, never silently dropped (failures.md Root 11).
func (s *StreamListener) noteProfile(p wire.ProfileState) {
	s.setUnreachable(p.Unreachable) // the listener's own entry holds (CO-9)
	if s.profiles == nil {
		s.noteUnrouted(wire.EventProfileState)
		return
	}
	s.profiles.Apply(p)
}

// profilePeerDown tells the readiness provider the reporting peer is gone (or
// that a new peer starts from the truthful "nothing reported"): reported
// profile state never outlives the peer that reported it.
func (s *StreamListener) profilePeerDown() {
	s.setUnreachable(nil) // a departed peer's report holds nothing
	if s.profiles != nil {
		s.profiles.PeerDown()
	}
}

// noteUnrouted counts one decoded-but-unconsumed frame by kind (Root 11: a
// dropped frame is recorded, never silent).
func (s *StreamListener) noteUnrouted(kind string) {
	s.accMu.Lock()
	s.unrouted[kind]++
	s.accMu.Unlock()
}

// dispositionRejectedTerminal is the rejected-terminal disposition (2026-10-29
// wiring-audit decision, invariant 3): a job.result / job.error frame whose
// payload names a job the queue HOLDS, but which the wire boundary rejects,
// terminalizes that job with the named error `result_invalid:<detail>`
// (the fail path frees the entry and marks the generation terminal with it)
// and reports the frame consumed so the reader acks it and the stream
// continues. The drop is loud: one evidence line per disposition plus the
// DispositionedFrames counter. Unidentifiable garbage (no job_id, or a job
// the queue does not hold) returns false and keeps the fail-loudly protocol
// error.
func (s *StreamListener) dispositionRejectedTerminal(f wire.Frame, decerr error) bool {
	if f.Kind != wire.EventResult && f.Kind != wire.EventError {
		return false
	}
	// The typed decode failed; the raw payload's own job_id is the identity
	// (the envelope's field — probed here, never re-guessed).
	var probe struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(f.Payload, &probe); err != nil || probe.JobID == "" {
		return false
	}
	if _, err := s.q.Get(probe.JobID); err != nil {
		return false // not a job we hold: not identifiably ours
	}
	detail := decerr.Error()
	if we, ok := decerr.(*wire.WireError); ok {
		detail = we.Message
	}
	s.fail(probe.JobID, wire.CodeResultInvalid, detail)
	log.Printf("gateway: rejected terminal frame dispositioned job=%s kind=%s code=%s detail=%s",
		probe.JobID, f.Kind, wire.CodeResultInvalid, detail)
	s.accMu.Lock()
	s.dispositioned[f.Kind]++
	s.accMu.Unlock()
	return true
}

// DispositionedFrames returns a copy of the per-kind count of rejected
// terminal frames dispositioned into the named error (the UnroutedFrames
// counter-ledger style: counted and observable, never silent).
func (s *StreamListener) DispositionedFrames() map[string]int {
	s.accMu.Lock()
	defer s.accMu.Unlock()
	out := make(map[string]int, len(s.dispositioned))
	for k, n := range s.dispositioned {
		out[k] = n
	}
	return out
}

// trackedJob reports whether the job is one this listener dispatched and has
// not yet seen go terminal (pending offer, owned generation, or occupying a
// chain entry).
func (s *StreamListener) trackedJob(jobID string) bool {
	s.pendingMu.Lock()
	_, pending := s.pending[jobID]
	s.pendingMu.Unlock()
	if pending {
		return true
	}
	s.ownedMu.Lock()
	_, owned := s.owned[jobID]
	s.ownedMu.Unlock()
	if owned {
		return true
	}
	s.entryMu.Lock()
	_, busy := s.entryOf[jobID]
	s.entryMu.Unlock()
	return busy
}

// ProgressFor returns the live accumulated job.progress frame for a tracked
// job (the Phase-3 display seam reads this alongside the completion record).
// ok is false when no progress was accumulated for the job.
func (s *StreamListener) ProgressFor(jobID string) (wire.Progress, bool) {
	s.accMu.Lock()
	defer s.accMu.Unlock()
	p, ok := s.progress[jobID]
	return p, ok
}

// UnroutedFrames returns a copy of the per-kind count of decoded-but-unconsumed
// frames (Root 11 accounting; the count is the observable loss record).
func (s *StreamListener) UnroutedFrames() map[string]int {
	s.accMu.Lock()
	defer s.accMu.Unlock()
	out := make(map[string]int, len(s.unrouted))
	for k, n := range s.unrouted {
		out[k] = n
	}
	return out
}

// DedupWindow returns the inbound dedup window's live accounting in the
// UnroutedFrames counter-ledger style: size is the current dedup-set size
// (bounded by dedupWindowMax) and evicted the cumulative count of dedup-
// evidence entries aged out by floor raises (the saturation record — counted,
// never silent; see dedupWindowMax for the exact fail-safe semantics).
func (s *StreamListener) DedupWindow() (size, evicted int) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	return len(s.seen), s.dedupEvicted
}

// FrameError returns the routing failure that ended the last connection (nil
// when none): a malformed frame fails the stream loudly and the error stays
// readable, never swallowed.
func (s *StreamListener) FrameError() error {
	s.accMu.Lock()
	defer s.accMu.Unlock()
	return s.frameErr
}

// clearProgress drops a job's accumulated progress when it goes terminal.
func (s *StreamListener) clearProgress(jobID string) {
	s.accMu.Lock()
	delete(s.progress, jobID)
	s.accMu.Unlock()
}

// EntryJob implements queue.EntryOccupant (INV-queue-19 amendment, band 5
// is elastic): the job the listener's local truth holds on an entry. The
// queue reads that job's admitted band from its own store. A concurrent model
// holds a SET of marks; the occupant reader names the first (the band gate
// asks "is an occupant band-5?", and any live occupant answers it — the
// capacity gate, not this reader, decides admission).
func (s *StreamListener) EntryJob(entry string) (string, bool) {
	if id, busy := s.renderOn(entry); busy && id != "" {
		return id, true // a render job occupies the card
	}
	s.entryMu.Lock()
	defer s.entryMu.Unlock()
	b, busy := s.busy[entry]
	if !busy || len(b.marks) == 0 {
		return "", false
	}
	return b.marks[0].jobID, true
}

// EntryLoad implements queue.EntryLoad (the capacity gate, INV-execution-1 as
// amended): the number of jobs the listener's local truth holds on an entry —
// the accepted entry-targeted offers not yet terminal/quiescent. The queue
// compares it against the resident model's max_concurrent_jobs to decide
// whether the entry can take ANOTHER job. It self-heals exactly like EntryFree:
// a mark whose job is TERMINAL or gone reads as not occupying the entry, so a
// writer leak never pins the load above the capacity. A render job holds the
// entry as an LLM job would (the render lane is not concurrent with it).
func (s *StreamListener) EntryLoad(entry string) int {
	if _, busy := s.renderOn(entry); busy {
		// A negative load names an EXCLUSIVE or unknown occupant (2026-12-05
		// review, finding 6): the render lane holds the card and is NOT
		// concurrent with an LLM, so no capacity-two model may
		// offer onto it. The queue's entryHasRoom reads a negative load as "no
		// room" (the old 1 read as one shareable mark and let a capacity-two
		// model onto a render-busy entry).
		return -1
	}
	live := s.reconciledMarks(entry)
	return len(live)
}

// EntryJobs implements queue.EntryOccupants (the context budget, operator
// 2026-12-05): the jobIDs of every job the listener's local truth holds on an
// entry, self-healed of stale marks exactly like EntryLoad. The queue's budget
// gate charges the entry's committed context across ALL live occupants, which a
// single-occupant read (EntryJob) cannot see. A render-busy entry reports NO
// occupant set: the render lane holds the card and is not concurrent with an
// LLM, so the budget gate reads an empty set as "no room".
func (s *StreamListener) EntryJobs(entry string) []string {
	if _, busy := s.renderOn(entry); busy {
		return nil
	}
	live := s.reconciledMarks(entry)
	ids := make([]string, 0, len(live))
	for _, m := range live {
		ids = append(ids, m.jobID)
	}
	return ids
}

// reconciledMarks is the self-healing read of an entry's live marks, shared by
// EntryLoad and EntryJobs so the two can never disagree about WHO occupies an
// entry. It returns the surviving marks (stale ones reaped).
//
// SELF-HEALING RECONCILIATION (the busy-mark leak class, 2026-10-30): the
// in-memory marks are bookkeeping, never authority. Drop every mark whose
// job is TERMINAL or gone (the writer-leak case) or a QUEUED row older than
// the ack bound (the ack-desync case), so a leak self-corrects on the next
// dispatch pass and the entry never reads full over a dead job.
//
// The reconciliation is ATOMIC with respect to each mark (2026-12-05) and
// takes the locks in the CANONICAL order — pendingMu BEFORE entryMu (2026-12-05
// review, finding 4: the old version held entryMu and then took pendingMu
// inside markOccupies, inverting offer()'s pendingMu->entryMu order and
// deadlocking two dispatch lanes). The outstanding-offer check is hoisted:
// pendingMu is taken once for the whole pass, the outstanding set is
// snapshotted, then entryMu is taken to read the marks and write the
// reconciled set back. markOccupies reads only the snapshot and the queue's
// row, never pendingMu, so no lock is held across a reverse-order acquire.
func (s *StreamListener) reconciledMarks(entry string) []busyMark {
	s.pendingMu.Lock()
	outstanding := make(map[string]bool, len(s.pending))
	for jobID := range s.pending {
		outstanding[jobID] = true
	}
	s.pendingMu.Unlock()
	s.entryMu.Lock()
	defer s.entryMu.Unlock()
	b, busy := s.busy[entry]
	if !busy || len(b.marks) == 0 {
		return nil
	}
	live := make([]busyMark, 0, len(b.marks))
	var stale []string
	for _, m := range b.marks {
		if s.markOccupies(entry, m, outstanding) {
			live = append(live, m)
		} else {
			stale = append(stale, m.jobID)
		}
	}
	// Reap every stale mark from the set and the reverse index, then write the
	// surviving set back (or delete the entry when it emptied) — all under the
	// one entryMu hold, so a concurrent mark/clear can never interleave.
	for _, jobID := range stale {
		delete(s.entryOf, jobID)
	}
	if len(stale) > 0 {
		if len(live) == 0 {
			delete(s.busy, entry)
		} else {
			b.marks = live
			s.busy[entry] = b
		}
	}
	return live
}

// markOccupies reports whether a mark still occupies its entry: the job is
// in-flight (running/prepared), or a QUEUED row whose offer is still outstanding
// or younger than the ack bound (an accept whose running CAS is landing). A
// TERMINAL or gone job, or a QUEUED row past the bound with no outstanding
// offer, does not occupy — the writer-leak / ack-desync self-heal. The caller
// snapshots the outstanding-offer set (under pendingMu) BEFORE taking entryMu
// and passes it in: markOccupies never acquires a lock itself, so it can run
// under entryMu without inverting the canonical pendingMu->entryMu order
// (2026-12-05 review, finding 4).
func (s *StreamListener) markOccupies(entry string, m busyMark, outstanding map[string]bool) bool {
	if s.q == nil {
		return true // no queue seam: the mark is all we have (never reap blindly)
	}
	j, err := s.q.Get(m.jobID)
	if errors.Is(err, queue.ErrNotFound) {
		return false
	}
	if err == nil && j != nil {
		if j.Status == queue.StatusRunning || j.Status == queue.StatusPrepared {
			return true
		}
		if j.Status == queue.StatusQueued {
			if outstanding[m.jobID] || s.clk.Since(m.since) < s.ackTimeout {
				return true
			}
		}
		return false
	}
	// An unreadable row is never a reason to reap: keep the mark (the peer's
	// answer at the offer is the authority; a stale free is safe by design).
	return true
}

// EntryFree implements queue.EntryAdmit (INV-queue-15). It is a cheap,
// non-blocking read of the listener's own local truth: a chain entry is busy
// while an accepted entry-targeted offer is still running on it. The read is
// best-effort by design — the peer's busy/refused answer at the offer is the
// authority, so a stale "free" self-corrects through OfferEntry's outcome and
// a stale "busy" only delays the job until the entry's job goes terminal or
// the peer reports that job quiescent.
func (s *StreamListener) EntryFree(entry string) bool {
	// A render job running on the card (the render lane's)
	// holds it as an LLM job would: no LLM offer goes there meanwhile.
	if _, busy := s.renderOn(entry); busy {
		return false
	}
	// The entry is free for a SERIAL model when no job occupies it. A
	// concurrent model (max_concurrent_jobs > 1) is admitted by the queue's
	// capacity gate (EntryLoad vs the model's capacity), not here: EntryFree
	// stays the cheap "any occupant?" read the demand/hold gate uses.
	return s.EntryLoad(entry) == 0
}

// liveRateEntry reads the entry a job's dispatch marked (the busy
// bookkeeping's job→entry map, entryOf); "" when the job carries no
// entry-targeted mark (a legacy untargered offer — the execution side owns
// that choice, the gateway never invents an entry).
func (s *StreamListener) liveRateEntry(jobID string) string {
	s.entryMu.Lock()
	defer s.entryMu.Unlock()
	return s.entryOf[jobID]
}

// transLock returns the stable transition mutex for an entry. The DECLARED
// lock order (REWORK F1, 2026-12-13 — keep it): the transition lock is taken
// FIRST — before pendingMu, before entryMu, and never while either is held.
// Under it: the claim stamp read, the pending pre-check, the pending
// bookkeeping, markEntryBusy and (the terminal path) the queue's terminal CAS
// (transition → termMu → p.mu, never the reverse). Transport I/O (the offer
// frame's write, the ack wait) stays OUTSIDE the lock. The map is pruned when
// the entry's mark set empties (clearBusyFor), so it stays bounded by the
// entries that currently carry marks.
func (s *StreamListener) transLock(entry string) *sync.Mutex {
	if entry == "" {
		return nil // an untargered offer has no entry to serialize on
	}
	s.transMu.Lock()
	m := s.trans[entry]
	if m == nil {
		m = &sync.Mutex{}
		s.trans[entry] = m
	}
	s.transMu.Unlock()
	return m
}

// withEntryTransition runs fn for a terminal job under its entry's
// transition lock (D3). The entry is read from the dispatch bookkeeping
// (entryOf — the job→entry reverse); a job with no entry-targeted mark (a
// legacy untargered offer) has no entry to serialize on and runs unwrapped
// exactly as before. The lock order inside fn (REWORK F1, the declared
// order): the entry lock FIRST (before pendingMu and entryMu — nothing under
// it may hold either), then the queue's terminal write (its termMu → p.mu),
// then the mark clear and the wake — see routeFrame.
func (s *StreamListener) withEntryTransition(jobID string, fn func()) {
	if s.q == nil {
		fn()
		return
	}
	entry := s.entryForJob(jobID)
	l := s.transLock(entry)
	if l == nil {
		fn()
		return
	}
	l.Lock()
	defer l.Unlock()
	fn()
}

// entryForJob reads the entry a job's dispatch marked (the busy
// bookkeeping's job→entry map, entryOf).
func (s *StreamListener) entryForJob(jobID string) string {
	s.entryMu.Lock()
	defer s.entryMu.Unlock()
	return s.entryOf[jobID]
}

// claimsNow is the entry's live continuation-claim count for the offer's
// generation stamp (D3 — the same reader the capacity decision uses,
// queue.LiveClaims). Nil queue (a listener without one) reads zero.
func (s *StreamListener) claimsNow(entry string) int {
	if s.q == nil || entry == "" {
		return 0
	}
	n, _ := s.q.LiveClaims(entry)
	return n
}

// revalidateClaimsStamp is the offer's generation-stamp re-validation rule
// (D3): the stamp's claim count (the count read UNDER the entry's transition
// lock when the offer was decided — REWORK F1) against the entry's claim
// count re-read NOW — a changed count means a terminal landed between the
// stamp and this check (the claim was created inside the terminal CAS, under
// the transition lock): THIS offer is refused (the job stays queued, its row
// is not consumed) and the pump wakes so the pass re-runs immediately. The
// production offer path runs this rule inline under the entry's transition
// lock, before markEntryBusy; the method is the same rule, exposed for the
// test that drives the stamp→recheck window directly. It takes the entry's
// transition lock itself (the SAME rule as the production path — the test
// seam and production can never diverge on it: transition FIRST, nothing
// under it holds pendingMu or entryMu). Returns true when the offer is
// REFUSED (the generation changed).
func (s *StreamListener) revalidateClaimsStamp(entry string, stampClaims int) bool {
	if entry == "" {
		return false
	}
	l := s.transLock(entry)
	l.Lock()
	defer l.Unlock()
	nowClaims := s.claimsNow(entry)
	return nowClaims != stampClaims
}

// clearBusyFor releases the entry bookkeeping for a terminal job. Operator
// 2026-10-30: the busy mark was set on accept and NEVER cleared — one accepted
// job left its entry "busy" forever, so EntryFree refused every later dispatch
// and the whole queue starved (the stuck-jobs symptom). Every terminal path
// must release the mark; the mark must never outlive its job.
func (s *StreamListener) clearBusyFor(jobID string) {
	s.entryMu.Lock()
	for k := range s.busy {
		b := s.busy[k]
		if !b.has(jobID) {
			continue
		}
		empty := b.remove(jobID)
		if empty {
			delete(s.busy, k)
		} else {
			// A peer remains: WRITE THE SHORTENED SET BACK. The busy map holds
			// entryBusy VALUES, so without this the entry keeps the stale mark
			// (the 2026-12-05 double-count: unmark A left [B,B], load 2).
			s.busy[k] = b
		}
	}
	s.entryMu.Unlock()
}

// OfferEntry implements queue.EntryAdmit (INV-queue-15): it offers one
// dispatched job to ONE chain entry — the dispatched frame carries the entry
// it targets (wire.Dispatched.Entry), so "accepted" means the job runs there.
// Entry ids are opaque config data (INV-config-5): a local card and a remote
// slot take the identical path.
func (s *StreamListener) OfferEntry(entry string, d wire.Dispatched) queue.OfferOutcome {
	return s.offer(entry, d)
}

// Offer implements queue.CardAdmit (the legacy plain-admit path, kept for a
// persona with no declared chain). It sends job.dispatched with no entry
// target: the entry choice then belongs to the execution side.
func (s *StreamListener) Offer(d wire.Dispatched) queue.OfferOutcome {
	return s.offer("", d)
}

// offer sends one job.dispatched, records it for retransmit, and blocks
// bounded for the matching offer_ack. The job's outstanding offer is never
// superseded (N-4): an offer for a job whose frame to the SAME entry is
// outstanding with no waiter re-attaches to it without re-sending (the
// reconnect retransmitted it); any other offer for a job with an outstanding
// frame answers Busy and sends nothing. A lost stream returns OfferRefused
// (the queue will not retry it, and the pending frame survives for the
// retransmit on reconnect, its answer resolved by deliverAck); an ack that
// outlives offerAckTimeout abandons the offer as Busy and drops its pending
// frame (the re-offer sends fresh). On accept, the targeted entry is marked
// busy (EntryFree bookkeeping).
func (s *StreamListener) offer(entry string, d wire.Dispatched) queue.OfferOutcome {
	d.Entry = entry
	epoch := s.holdEpoch(entry) // read before the frame goes out (CO-9)
	// REWORK F1 (2026-12-13): the generation stamp is read UNDER the entry's
	// transition lock — the count the offer is decided against. The stamp read
	// before the lock (the old shape) defeats the guard: a terminal landing
	// between the stamp read and the lock makes the re-read below compare
	// against the POST-terminal count — no change detected, the offer proceeds
	// and the foreign frame goes out for a slot whose coder just terminalized.
	// The declared order (REWORK F1): transition lock FIRST — before pendingMu,
	// before entryMu, and never while either is held; under it the stamp, the
	// pending pre-check, the pending bookkeeping and markEntryBusy. Transport
	// I/O (the frame write, the ack wait) stays OUTSIDE the lock (below).
	stampClaims := 0
	entryLock := s.transLock(entry)
	if entryLock != nil {
		entryLock.Lock()
		stampClaims = s.claimsNow(entry)
		// The test seam's mid-offer window (REWORK F1's regression hook): a
		// terminal landing HERE — under the SAME transition lock, after the
		// stamp read (the count the offer is decided against) — is the window
		// the stamp-under-lock rule exists to catch: the re-read below sees
		// the changed count and refuses. Nil in production (runOfferSeam is
		// inert).
		s.runOfferSeam()
		if nowClaims := s.claimsNow(entry); nowClaims != stampClaims {
			entryLock.Unlock()
			log.Printf("offer_refused job=%s entry=%s branch=claim_generation claims_stamp=%d claims_now=%d",
				d.JobID, entry, stampClaims, nowClaims)
			s.q.Wake()
			return queue.OfferBusy
		}
	}
	s.pendingMu.Lock()
	po, exists := s.pending[d.JobID]
	if exists && (po.entry != entry || po.waiting || po.adopting) {
		s.pendingMu.Unlock()
		if entryLock != nil {
			entryLock.Unlock()
		}
		log.Printf("offer_busy job=%s entry=%s branch=outstanding_offer outstanding_entry=%s", d.JobID, entry, po.entry)
		return queue.OfferBusy
	}
	if !exists {
		s.sendMu.Lock()
		s.seq++
		seq := s.seq
		s.sendMu.Unlock()
		po = &pendingOffer{
			frame: wire.Frame{Seq: seq, Kind: wire.EventDispatched, Payload: s.marshal(d)},
			ch:    make(chan wire.OfferAck, 1),
			entry: entry,
		}
		s.pending[d.JobID] = po
	}
	po.waiting = true
	// An entry with an OUTSTANDING offer is not free (2026-11-02): the
	// mark used to land only on the accept, so between the actor's
	// accept and markEntryBusy another lane read the entry free and
	// offered it a second job — a wasted round trip live (the actor
	// answers busy) and the flaky chain-dispatch contract test. Any
	// non-accept outcome below unmarks it.
	s.markEntryBusy(entry, d.JobID)
	ch := po.ch
	s.pendingMu.Unlock()
	if entryLock != nil {
		entryLock.Unlock()
	}

	// Capture the live conn and its stop in ONE sendMu hold (served by the
	// current serveConn) so the dispatched frame is written to the connection
	// whose stop the wait below watches (CO-17b); a nil conn (shutdown)
	// refuses the offer.
	s.sendMu.Lock()
	c, stopConn := s.conn, s.stopConn
	s.sendMu.Unlock()
	if !exists {
		if c == nil {
			if ack, answered := s.leave(d.JobID, po, false); answered {
				return s.settle(d, entry, epoch, ack)
			}
			log.Printf("offer_refused job=%s entry=%s branch=no_conn", d.JobID, entry)
			s.unmarkEntry(d.JobID)
			return queue.OfferRefused
		}
		if err := s.writeFrame(c, po.frame); err != nil {
			// AUTO-RECOVERY (2026-10-30, the retired system's behavior): a job
			// whose envelope can NEVER ride the wire terminalizes with the
			// typed code and the queue moves on — never a head-of-line squatter.
			tooLarge := wire.IsFrameTooLarge(err)
			if ack, answered := s.leave(d.JobID, po, tooLarge); answered {
				return s.settle(d, entry, epoch, ack)
			}
			log.Printf("offer_refused job=%s entry=%s branch=write_failed err=%v", d.JobID, entry, err)
			s.unmarkEntry(d.JobID)
			if tooLarge {
				_, _ = s.q.Fail(d.JobID, wire.CodeDispatchPayloadTooLarge,
					"dispatch payload exceeds the wire frame bound; the job can never be offered")
			}
			return queue.OfferRefused
		}
	}

	// Watch the per-connection pump stop first (a dead stream must unblock the
	// offer so the pump exits and the slot clears for the reconnect's
	// retransmit), then the global stop (graceful shutdown), then the bounded
	// ack wait: a silent or lost ack must never wedge the single dispatch pump
	// permanently (offerAckTimeout). Every exit without the answer leaves
	// through leave(), which hands over an answer that raced the exit.
	select {
	case ack := <-ch:
		return s.settle(d, entry, epoch, ack)
	case <-time.After(s.ackTimeout):
		// The peer never answered inside the bound. The offer answers busy —
		// the job is still queued and re-offers under the queue's INV-queue-8
		// discipline. The pending frame is DROPPED: a later offer must send
		// fresh (a join here would wait out the bound again for an ack that
		// may never come), and a late ack for the dropped frame is
		// deliverAck's late answer.
		if ack, answered := s.leave(d.JobID, po, true); answered {
			return s.settle(d, entry, epoch, ack)
		}
		s.unmarkEntry(d.JobID)
		return queue.OfferBusy
	case <-stopConn:
		if ack, answered := s.leave(d.JobID, po, false); answered {
			return s.settle(d, entry, epoch, ack)
		}
		log.Printf("offer_refused job=%s entry=%s branch=conn_stopped", d.JobID, entry)
		s.unmarkEntry(d.JobID)
		return queue.OfferRefused
	case <-s.stop:
		if ack, answered := s.leave(d.JobID, po, false); answered {
			return s.settle(d, entry, epoch, ack)
		}
		log.Printf("offer_refused job=%s entry=%s branch=listener_stopped", d.JobID, entry)
		s.unmarkEntry(d.JobID)
		return queue.OfferRefused
	}
}

// settle is a waiting offer()'s side of its answer: an accept records the
// generation ownership (the queue marks the row running), anything else
// unmarks the entry; a busy answer naming its cause holds the entry
// (entryhold.go, CO-9) unless a hold on the card ended since epoch.
func (s *StreamListener) settle(d wire.Dispatched, entry string, epoch uint64, ack wire.OfferAck) queue.OfferOutcome {
	out := mapOutcome(ack.Outcome)
	if out != queue.OfferAccepted {
		if ack.Reason != "" {
			log.Printf("offer_nacked job=%s entry=%s outcome=%d ack=%s cause=%s reason=%q", d.JobID, entry, int(out), ack.Outcome, ack.Cause, ack.Reason)
		} else {
			log.Printf("offer_nacked job=%s entry=%s outcome=%d ack=%s cause=%s", d.JobID, entry, int(out), ack.Outcome, ack.Cause)
		}
		s.unmarkEntry(d.JobID)
		if out == queue.OfferBusy {
			// A busy answer is TRANSIENT: the entry is held or paced, the job
			// re-offers — a bound continuation's claim STAYS (D47's release
			// rule: only a definitive refusal releases it).
			s.noteBusyCause(entry, d.JobID, d.Priority, epoch, ack)
		} else {
			// D3/§4A.2: the definitive decline — the actor refused the job
			// outright (outcome refused, no hold ladder). The offered attempt
			// is unwound: when it was the bound continuation of a protected
			// coder's claim, its claim is released so the slot returns to
			// ordinary scheduling (the queue's own terminal writers release
			// with their terminal reasons; this is the listener-side decline
			// site). A release of a job that is not any claim's boundTo is a
			// no-op (the queue's rule).
			s.q.ReleaseContinuation(d.JobID, "declined")
		}
		return out
	}
	s.recordOwned(d.JobID)
	return out
}

// leave detaches a waiting offer() from po without its answer. When
// deliverAck resolved po first (it removes po and sends the answer on po.ch
// under pendingMu, only while po.waiting), the answer is returned for the
// waiter to settle, never left unread. Otherwise po stays the job's
// outstanding offer with no waiter — its answer is then deliverAck's to apply
// — or, with drop, it is removed (the bounded wait gave up: a later offer
// sends fresh).
func (s *StreamListener) leave(jobID string, po *pendingOffer, drop bool) (wire.OfferAck, bool) {
	s.pendingMu.Lock()
	if s.pending[jobID] != po {
		s.pendingMu.Unlock()
		return <-po.ch, true
	}
	po.waiting = false
	if drop {
		delete(s.pending, jobID)
		s.dropped[jobID] = droppedOffer{seq: po.frame.Seq, entry: po.entry}
	}
	s.pendingMu.Unlock()
	return wire.OfferAck{}, false
}

// takeDropped returns the entry of the dropped frame an answer is for and
// forgets the frame: "" when the job has none, or when the answer names
// another frame. Callers hold pendingMu.
func (s *StreamListener) takeDropped(jobID string, seq int64, framed bool) string {
	d, ok := s.dropped[jobID]
	if !ok || (framed && d.seq != seq) {
		return ""
	}
	delete(s.dropped, jobID)
	return d.entry
}

// unmarkEntry drops the entry mark an offer took when the offer did not end
// in an accept. It never wakes the pump: nothing became dispatchable — the
// entry answered busy or the offer never reached it.
func (s *StreamListener) unmarkEntry(jobID string) {
	s.entryMu.Lock()
	s.dropMarkLocked(jobID)
	s.entryMu.Unlock()
}

// dropMarkLocked forgets jobID's entry and frees the entry when jobID's mark
// was its only one, reporting whether it had a mark. A concurrent model holds
// a SET of marks per entry: dropping one job's mark frees the entry only when
// the set empties (EntryFree/EntryLoad read the set against the model's
// capacity). An entry another job has taken since (a late accept placed there)
// keeps that job's mark. Callers hold entryMu.
func (s *StreamListener) dropMarkLocked(jobID string) bool {
	entry, ok := s.entryOf[jobID]
	if !ok {
		return false
	}
	delete(s.entryOf, jobID)
	if b, busy := s.busy[entry]; busy && b.has(jobID) {
		if b.remove(jobID) {
			delete(s.busy, entry)
		} else {
			// A peer remains: WRITE THE SHORTENED SET BACK (the busy map holds
			// entryBusy VALUES — without this the entry keeps the stale mark).
			s.busy[entry] = b
		}
	}
	return true
}

// markEntryBusy records an accepted entry-targeted offer: the entry is
// occupied by jobID until the job goes terminal or the peer reports it (or
// the whole plane) quiescent. A concurrent model admits a SET of such marks on
// one entry (its max_concurrent_jobs); the queue's capacity gate decides when
// the set is full, so this records without bound. A legacy un-targeted accept
// records no entry (the execution side owns that choice).
func (s *StreamListener) markEntryBusy(entry, jobID string) {
	if entry == "" {
		return
	}
	s.entryMu.Lock()
	b := s.busy[entry]
	if !b.has(jobID) {
		b.marks = append(b.marks, busyMark{jobID: jobID, since: s.clk.Now()})
	}
	s.busy[entry] = b
	s.entryOf[jobID] = entry
	s.entryMu.Unlock()
}

// freeEntryJob frees the chain entry a job occupies when it goes terminal
// (job.result or job.error).
func (s *StreamListener) freeEntryJob(jobID string) {
	s.pendingMu.Lock()
	delete(s.dropped, jobID) // the job ended: no answer of it is placed any more
	s.pendingMu.Unlock()
	s.entryMu.Lock()
	ok := s.dropMarkLocked(jobID)
	s.entryMu.Unlock()
	if ok {
		s.q.Wake() // an entry freed: queued work for it dispatches now, not at the next poll
	}
}

// freeAllEntries frees every busy entry — the drained peer's release-all
// job.quiescent is the positive idle signal for all of them (INV-queue-15's
// "an entry frees").
func (s *StreamListener) freeAllEntries() {
	s.entryMu.Lock()
	freed := len(s.busy)
	clear(s.busy)
	clear(s.entryOf)
	s.entryMu.Unlock()
	if freed > 0 {
		s.q.Wake()
	}
}

// SendCancel routes one cancellation request (wire.Cancel — the original's
// request_job_cancel with its reason) to the execution peer for the exact job
// (INV-execution-3: only the current job's id cancels; the actor aborts the
// in-flight generation at the backend transport boundary and lands the typed
// cancelled result — the positive release). The reason rides the wire type's
// own field as evidence; the terminal lands through the job.result path
// (INV-queue-20), never here. With no live peer the request is REFUSED (an
// error — never a fake delivery): the durable row then stands until a later
// terminal or the boot recovery's disposition (recovery.go).
func (s *StreamListener) SendCancel(jobID, reason string) error {
	payload, err := json.Marshal(wire.Cancel{JobID: jobID, Reason: reason})
	if err != nil {
		return err
	}
	frame := wire.Frame{Seq: s.nextSeq(), Kind: wire.EventCancel, Payload: payload}
	s.sendMu.Lock()
	conn := s.conn
	s.sendMu.Unlock()
	if conn == nil {
		return errors.New("stream listener: no execution peer connected")
	}
	return s.writeFrame(conn, frame)
}

// Cancel implements queue.CardAdmit.
func (s *StreamListener) Cancel(jobID string) error { return s.SendCancel(jobID, "") }

// PublishProfileDemand satisfies queue.ProfileDemandFeed (INV-queue-17): the
// queue's named-profile demand rows ride the D15 stream to the named entry's
// actor on the runtime outbox discipline (retained for the reconnect's
// retransmit — demand is data, never authority). A failed delivery reports
// the error and publishes NOTHING of the batch (the queue's retry discipline
// re-publishes the un-delivered delta; rows are idempotent by demand_id).
// 2026-10-29 final-wire decision: the rows also carry the cold gate's
// evidence (the proven demand row's unit/job/proof and the arbiter's lease-id
// busy proofs — added by the control wiring at send).
func (s *StreamListener) PublishProfileDemand(batch []wire.ProfileDemand) error {
	for i := range batch {
		if err := s.sendRuntime(wire.EventProfileDemand, batch[i]); err != nil {
			return err
		}
	}
	return nil
}

// SendDecision routes one arbiter runtime decision (wire.RuntimeGrant — the
// arbiter's decision record) to the execution peer: THE ARBITER'S DECISION
// SINK into the stream outbox (INV-arbiter-4/5 -> INV-execution-5/6). The
// frame rides the existing stream exactly like every frame (rule 1's seq,
// rule 3's acks — the peer acks it and this side prunes on that ack) and is
// retained for the reconnect's retransmit until acked (ack-exact, bounded by
// decisionLogMax). With no live peer the frame is retained and reported not-
// delivered-now (the error is a status, never a lost decision: the reconnect's
// retransmit carries it, and the grant's own expiry is its bound).
func (s *StreamListener) SendDecision(g wire.RuntimeGrant) error {
	return s.sendRuntime(wire.EventRuntimeGrant, g)
}

// SendWake routes one remote-slot wake demand (wire.RuntimeWake — the wake
// route's demand) to the execution peer, on the SAME outbox discipline as
// SendDecision: rule 1/3 seq+acks, ack-exact bounded retention, the
// reconnect's retransmit with the original seq. With no live peer the frame is
// retained and reported not-delivered-now — the wake route then answers 503
// (never a fake success) while the retained demand still rides the reconnect
// (a wake is an idempotent recovery nudge — the actor re-probes its backend —
// never authority, so a late or duplicate delivery is harmless).
func (s *StreamListener) SendWake(w wire.RuntimeWake) error {
	return s.sendRuntime(wire.EventRuntimeWake, w)
}

// SendRuntimeStop routes one Device-A lifecycle stop demand (wire.RuntimeStop — the stop route's demand) to the execution
// peer, on the SAME outbox discipline as SendWake: rule 1/3 seq+acks,
// ack-exact bounded retention, the reconnect's retransmit with the original
// seq. With no live peer the frame is retained and reported not-delivered-now
// — the stop route then answers 503 (never a fake stopped) while the retained
// demand still rides the reconnect (a stop is a device-side graceful demand,
// its proof is the execution plane's transition result, never the gateway's).
func (s *StreamListener) SendRuntimeStop(stop wire.RuntimeStop) error {
	return s.sendRuntime(wire.EventRuntimeStop, stop)
}

// SendRuntimeStart routes one Device-A lifecycle start demand (wire.RuntimeStart — the start route's demand) to the execution
// peer, on the SAME outbox discipline as SendWake: the start is the wake
// seam's own relaunch (the registered frozen startup — no model or profile
// selection), delivered as its own disclosed event so the grant gate never
// sees a start demand.
func (s *StreamListener) SendRuntimeStart(start wire.RuntimeStart) error {
	return s.sendRuntime(wire.EventRuntimeStart, start)
}

// SendRuntimeRestart routes one config-driven resident restart demand
// (wire.RuntimeRestart) to the execution peer's Manager.Restart verb, on the SAME
// outbox discipline as SendWake: the demand drains at the job boundary and restores
// the card's CONFIGURED resident (the registry's identity — INV-config-5), never a
// release of the interactive hold. The arbiter is TOLD through its bounded restart
// record (the mint happens at the route, before this send); the verb is NOT gated by
// the arbiter. A demand mints no start authority and the grant gate never sees one.
// With no live peer the frame is retained and reported not-delivered-now (the error
// is a status, never a lost demand: the reconnect's retransmit carries it).
func (s *StreamListener) SendRuntimeRestart(r wire.RuntimeRestart) error {
	return s.sendRuntime(wire.EventRuntimeRestart, r)
}

// sendRuntime sends one control->execution runtime frame (the decision/wake
// outbox): it is retained BEFORE any write, so a failed or impossible write is
// a delivery status (the error), never a lost record.
func (s *StreamListener) sendRuntime(kind string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	frame, err := wire.NewFrame(kind, body)
	if err != nil {
		return err
	}
	s.sendMu.Lock()
	s.seq++
	frame.Seq = s.seq
	conn := s.conn
	s.sendMu.Unlock()

	s.pendingMu.Lock()
	s.decisions = append(s.decisions, frame)
	for len(s.decisions) > decisionLogMax {
		s.decisions = s.decisions[1:]
		s.decisionDropped++
	}
	s.pendingMu.Unlock()

	if conn == nil {
		return fmt.Errorf("stream listener: no execution peer connected (frame retained for the reconnect's retransmit)")
	}
	if err := s.writeFrame(conn, frame); err != nil {
		return err
	}
	return nil
}

// DecisionRetention returns the runtime outbox's retention in the
// UnroutedFrames counter-ledger style: unacked is the retained frame count
// (bounded by decisionLogMax) and dropped the cumulative count of retention
// frames the bound had to age out (counted, never silent).
func (s *StreamListener) DecisionRetention() (unacked, dropped int) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return len(s.decisions), s.decisionDropped
}

// applyPeerAck applies the peer's rule-3 frame ack to the outbox's
// runtime-decision retention (ack-exact: a retained decision drops the moment
// the peer has it). It runs on the reader goroutine, which also owns the
// retention prune; pendingMu keeps the map consistent with retransmit.
func (s *StreamListener) applyPeerAck(ack int64) {
	if ack <= 0 {
		return
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	kept := s.decisions[:0]
	for _, f := range s.decisions {
		if f.Seq <= ack {
			continue
		}
		kept = append(kept, f)
	}
	s.decisions = kept
}

// deliverAck resolves the job's outstanding offer with the peer's answer,
// exactly once (N-4): it removes the pending offer and hands the answer to the
// offer() waiting on it, or, with none waiting (the stream died under the wait
// and the reconnect retransmitted the frame), applies it here. An answer that
// finds no outstanding offer (the bounded wait dropped the frame), or one whose
// accept is already landing, is a late one: only an accept acts.
//
// From a peer that announced frame_acks an answer resolves only the frame it
// names (N-4b): one naming another frame of the job (a frame the bound
// dropped) is stale and leaves the outstanding offer alone; its accept is
// still the truth that the actor runs the job and is adopted like any late
// accept. Such a peer's answer naming no frame is refused by name. A legacy
// peer's answers resolve by job.
//
// A frame is named by this control's epoch and its seq (N-4c: the seq
// restarts with the control process). From a peer that announced epoch_acks,
// an answer naming another epoch answers a previous control's frame and is
// stale by the same rule, whatever its seq; a frame_acks-only peer is matched
// by seq.
func (s *StreamListener) deliverAck(ack wire.OfferAck) {
	jobID, outcome := ack.JobID, ack.Outcome
	framed := s.framedAcks.Load()
	if framed && ack.OfferSeq == 0 {
		log.Printf("offer_ack_refused job=%s ack=%s branch=unframed (the peer announced frame_acks)", jobID, outcome)
		s.noteUnrouted(wire.EventOfferAck)
		return
	}
	s.pendingMu.Lock()
	po := s.pending[jobID]
	otherEpoch := s.epochAcks.Load() && ack.OfferEpoch != s.epoch
	if po != nil && framed && (ack.OfferSeq != po.frame.Seq || otherEpoch) {
		s.pendingMu.Unlock()
		log.Printf("offer_ack_stale job=%s offer_seq=%d offer_epoch=%s outstanding_seq=%d epoch=%s outstanding_entry=%s ack=%s",
			jobID, ack.OfferSeq, ack.OfferEpoch, po.frame.Seq, s.epoch, po.entry, outcome)
		if outcome == wire.OfferOutcomeAccepted {
			s.adoptAccept(jobID, "", "stale_accept")
		}
		return
	}
	if po == nil || po.adopting {
		// The answer to a frame the offer bound dropped names the entry
		// that frame went to (none while a newer frame of the job is being
		// adopted: that frame's entry is the job's).
		entry := ""
		if po == nil {
			entry = s.takeDropped(jobID, ack.OfferSeq, framed)
		}
		s.pendingMu.Unlock()
		if outcome == wire.OfferOutcomeAccepted {
			// The offer's bounded wait gave up before this accept arrived
			// (a slow admission: a model swap can outlast the bound, or the
			// reader ran behind): the actor IS running the job. The row
			// converges to running so the queue never re-offers it (a
			// re-offer ran the same job twice, live 2026-11-02), on the
			// entry the frame was sent to. Until 2026-12-02 the entry was
			// unknown here: the card read free for the whole run and every
			// queued job was offered to it and answered busy.
			s.adoptAccept(jobID, entry, "late_accept")
		}
		return
	}
	if po.waiting {
		delete(s.pending, jobID)
		po.ch <- wire.OfferAck{JobID: jobID, Outcome: outcome, Cause: ack.Cause, RetryAfterSecs: ack.RetryAfterSecs, Reason: ack.Reason} // cap 1, this po's only send
		s.pendingMu.Unlock()
		return
	}
	if outcome != wire.OfferOutcomeAccepted {
		delete(s.pending, jobID)
		s.pendingMu.Unlock()
		// The job is still queued and its refusal cooldown stands: the next
		// offer after it sends a fresh frame.
		log.Printf("offer_nacked job=%s entry=%s ack=%s waiter=none", jobID, po.entry, outcome)
		s.unmarkEntry(jobID)
		return
	}
	// Accepted with no waiter: the offer stays outstanding (adopting) until
	// the row reads running, so no lane offers the job in between.
	po.adopting = true
	s.pendingMu.Unlock()
	s.adoptAccept(jobID, po.entry, "detached_accept")
	s.pendingMu.Lock()
	delete(s.pending, jobID)
	s.pendingMu.Unlock()
}

// adoptAccept lands an accept no offer() is waiting for: the job's entry is
// marked busy ("" = unknown) and its generation ownership recorded before
// the queued->running write, the order every accept keeps (recordOwned).
func (s *StreamListener) adoptAccept(jobID, entry, branch string) {
	s.markEntryBusy(entry, jobID)
	s.recordOwned(jobID)
	adopted, err := s.q.AdoptLateAccept(jobID, entry)
	if err != nil {
		log.Printf("%s job=%s entry=%s adopted=failed err=%v", branch, jobID, entry, err)
		return
	}
	log.Printf("%s job=%s entry=%s adopted=%t", branch, jobID, entry, adopted)
}

// complete completes the queue job and stores the result for replay. The job's
// chain entry frees (INV-queue-15): its run reached a terminal result.
//
// The FULL result envelope — timings included (INV-execution-13) — is routed
// to the queue's job.result handler (CompleteResult), the single telemetry
// writer. Rerouting only the payload through CompleteWith would drop the
// generation record and leave job_telemetry empty in production (the E1
// writer is reachable only through this path).
//
// WRITE-BEFORE-SIGNAL (ruling 2026-11-24, the terminal-race direction): the
// terminal row and its TURN-END ANCHOR (recordTurnEnd, written inside termMu
// by CompleteWith) must be durable BEFORE the entry-free wake (freeEntryJob's
// q.Wake). The pump's deciding pass is woken by that free signal and runs its
// canary-window snapshot; for a turn LONGER than the accept-anchored keep-ahead
// (sameModelCanaryGrace) that snapshot sees the accept window already lapsed and
// — with the turn-end anchor not yet written — NO live window, so the foreign
// P1 dispatched at the turn end's +0s instead of holding for the follow-up
// grace (the measured symptom: >12s turns handed the card at +0s, short turns
// held the window). Firing the wake first let the anchor land after the pass
// had already decided. Firing it after means the woken pass observes the
// just-ended turn's anchor. The entry still frees on the result_invalid path
// (s.fail releases it) and on a terminal-write that loses its race.
func (s *StreamListener) complete(ev wire.Result) {
	s.clearProgress(ev.JobID)
	if ev.Status != wire.ResultStatusCancelled {
		// 2026-10-29 wiring-audit decision (factory fix, invariant 2's
		// consumer half): a done receipt must carry a usable completion body —
		// garbage is never laundered into a fake success. The check is the
		// blocking surface's own projection rule (completedTurn): "not a
		// chat.completion body" / "carries no completion choice" terminalize
		// as the named `result_invalid:<detail>` error. A cancelled result may
		// carry no payload (D1) and skips the shape check.
		if _, err := completedTurn(ev.JobID, string(ev.Payload), 0); err != nil {
			log.Printf("gateway: unusable result body job=%s code=%s detail=%s",
				ev.JobID, wire.CodeResultInvalid, err.Error())
			s.fail(ev.JobID, wire.CodeResultInvalid, err.Error())
			return
		}
	}
	// The terminal write (CompleteResult -> CompleteWith/cancelWithResult, the
	// done/cancelled row + its turn-end anchor under termMu) precedes the
	// entry-free wake: a terminal write that loses its race (a late-accepted
	// row already terminal, or a job the queue no longer holds) still frees
	// the entry — the old code freed it unconditionally up front.
	if _, err := s.q.CompleteResult(ev); err != nil {
		s.freeEntryJob(ev.JobID)
		return
	}
	s.freeEntryJob(ev.JobID)
	if genID, ok, _ := s.gen.genForQueueJob(ev.JobID); ok {
		_ = s.gen.setResult(genID, string(ev.Payload), float64(s.clk.Now().Unix()))
	}
}

// fail fails the queue job and marks its generation terminal. The job's chain
// entry frees (INV-queue-15): its run reached a terminal error. The variadic
// incidentID is the additive interruption identity (the queue-fixes design note):
// the execution side's wire.Err carries the arbiter stop-grant ID when
// the failure WAS an in-flight arbiter stop; every other failure calls fail
// without it (empty — the queue's unknown-cause shape). It is opaque data
// (INV-config-5): passed through to the queue's Fail untouched, never
// interpreted or logged here.
func (s *StreamListener) fail(jobID, code, msg string, incidentID ...string) {
	s.freeEntryJob(jobID)
	s.clearProgress(jobID)
	if _, err := s.q.Fail(jobID, code, msg, incidentID...); err != nil {
		return
	}
	if genID, ok, _ := s.gen.genForQueueJob(jobID); ok {
		_ = s.gen.markTerminal(genID, float64(s.clk.Now().Unix()))
	}
}

// launchBudget routes a launch budget expiry (the typed launch_budget_exceeded): the admitted job's
// backend was launched by its own grant and is not ready by the ceiling. It
// is RE-QUEUED (bounded per-job retry — queue.launch_retry_limit) until the
// retry expires, then terminalized. A mid-run death (run_failed) is NOT
// routed here (it is fail's path: terminal, no re-queue — the contrast).
//
// The attempts count is the generation's own: the gateway owns the
// generation store (genForQueueJob/markTerminal) and increments it once per
// re-queue (recordOwned's accept already took ownership; a re-queue re-owns
// for the next launch). A restarted control loses the count (the gen store is
// in-memory per process) and the job re-queues from zero — bounded, never
// a livelock (the entry breaker still counts every expiry and demotes a
// broken entry, and the bounded retry always expires).
func (s *StreamListener) launchBudget(jobID string) {
	// Capture the entry the dispatch bookkeeping marked BEFORE freeing it
	// (freeEntryJob's dropMarkLocked clears entryOf). The queue's
	// RequeueLaunch/FailRunning both require executed_entry == entry.
	entry := s.liveRateEntry(jobID)
	s.freeEntryJob(jobID)
	s.clearProgress(jobID)
	if genID, ok, _ := s.gen.genForQueueJob(jobID); ok {
		attempts := s.gen.attemptsFor(genID)
		if attempts+1 > s.q.LaunchRetryLimit() {
			// The bounded retry has expired: terminal (the one terminal the
			// row names). FailRunning scopes to the still-running row on the
			// job's executing entry.
			if _, err := s.q.FailRunning(jobID, entry, wire.CodeLaunchBudgetExceeded,
				"launch budget expired after the bounded retry"); err == nil {
				_ = s.gen.markTerminal(genID, float64(s.clk.Now().Unix()))
			}
			return
		}
		// Re-queue (stays a queue row, keeps its place, re-offered). The
		// entry was freed above; the queue re-establishes the P1 bookkeeping
		// at the next accept. Re-own the generation for the next launch and
		// count the attempt.
		s.gen.noteAttempt(genID)
		if _, err := s.q.RequeueLaunch(jobID, entry); err != nil {
			// A row that is no longer running on that entry (a later accept /
			// terminal) is not re-queued: terminalize it here so it is never
			// silently lost (ErrStateMismatch → FailRunning terminalizes the
			// still-running row; a row already gone is a no-op).
			_, _ = s.q.FailRunning(jobID, entry, wire.CodeLaunchBudgetExceeded, "launch budget expired")
		}
		return
	}
	// No generation (the job has no owned generation — a plain admit or a
	// generation already terminalized): fall back to the terminal, never a
	// silent drop.
	s.fail(jobID, wire.CodeLaunchBudgetExceeded, "launch budget expired (no generation)")
}

// quiesce routes one job.quiescent (INV-gateway-8: the release proof the
// durable generation row records, and boot recovery reads as "this run is
// over"). The row must be true, so only what the frame NAMES releases:
//
//   - job_id: exactly that job's generation and its chain entry (CO-65: a
//     capability-wide release marked every running job of the capability
//     released, and the next boot terminalized them as execution_lost_result);
//   - no job and no capability: the drained plane's release-all;
//   - a capability without a job (an execution peer from before CO-65) names
//     no job that is over — nothing is provably idle, so nothing releases; the
//     frame is counted in UnroutedFrames. That job's own terminal already
//     landed and closed its row; only the generation's release flag stays
//     unset until both ends run the job-scoped frame.
func (s *StreamListener) quiesce(q wire.Quiescent) {
	switch {
	case q.JobID != "":
		s.releaseJob(q.JobID)
	case q.Capability == "":
		s.releaseAll()
	default:
		s.noteUnrouted(wire.EventQuiescent)
	}
}

// releaseJob marks execution ownership released for the one job the peer
// reported quiescent and frees its chain entry. The generation is found
// through the durable binding when this process holds no ownership record
// (a job re-adopted at boot was dispatched by a previous control process).
func (s *StreamListener) releaseJob(jobID string) {
	s.freeEntryJob(jobID)
	s.ownedMu.Lock()
	aj, owned := s.owned[jobID]
	delete(s.owned, jobID)
	s.ownedMu.Unlock()
	if !owned {
		genID, ok, err := s.gen.genForQueueJob(jobID)
		if err != nil || !ok {
			return
		}
		aj = ownedJob{jobID: jobID, genID: genID}
	}
	s.releaseOwned([]ownedJob{aj})
}

// releaseAll marks execution ownership released for every generation this
// listener owns and frees every chain entry (the drained plane's release-all).
func (s *StreamListener) releaseAll() {
	s.freeAllEntries()
	s.ownedMu.Lock()
	releasing := make([]ownedJob, 0, len(s.owned))
	for _, aj := range s.owned {
		releasing = append(releasing, aj)
	}
	clear(s.owned)
	s.ownedMu.Unlock()
	s.releaseOwned(releasing)
}

// releaseOwned writes the durable release proof for each generation (the
// fact GenerationState reads back).
func (s *StreamListener) releaseOwned(releasing []ownedJob) {
	now := float64(s.clk.Now().Unix())
	for _, aj := range releasing {
		if aj.genID != "" {
			_ = s.gen.markReleased(aj.genID, now)
		}
	}
}

// GenerationState returns the durable generation row for genID and whether it
// exists. It is exported so the stream-listener contract tests can assert the
// INV-gateway-8 ownership/release and replay-result state.
func (s *StreamListener) GenerationState(genID string) (Generation, bool) {
	g, ok, _ := s.gen.get(genID)
	return g, ok
}

// retransmit re-sends every un-acked dispatched frame and every retained
// runtime frame (wire/stream.go rule 4): the peer dedups by seq, so a
// retransmit is never a second job, never a second grant and never a second
// wake.
func (s *StreamListener) retransmit(conn net.Conn) {
	s.pendingMu.Lock()
	frames := make([]wire.Frame, 0, len(s.pending)+len(s.decisions))
	for _, po := range s.pending {
		frames = append(frames, po.frame)
	}
	frames = append(frames, s.decisions...)
	s.pendingMu.Unlock()
	for _, f := range frames {
		if err := s.writeFrame(conn, f); err != nil {
			return
		}
	}
}

// helloFrame is the resync announcement carrying this side's last used seq.
func (s *StreamListener) helloFrame() wire.Frame {
	seq := s.nextSeq()
	return wire.Frame{Seq: seq, Kind: wire.EventHello, Payload: s.helloPayload(seq)}
}

// helloPayload is the hello announcing seq as this side's last used seq.
func (s *StreamListener) helloPayload(seq int64) json.RawMessage {
	b, _ := json.Marshal(wire.HelloPayload{LastSeq: seq, Liveness: true, Epoch: s.epoch})
	return b
}

func (s *StreamListener) nextSeq() int64 {
	s.sendMu.Lock()
	s.seq++
	seq := s.seq
	s.sendMu.Unlock()
	return seq
}

// notePeerSeq records a processed peer-direction seq (rule 3's ack
// coordinate): the high-water is what outbound frames piggyback as Frame.Ack.
func (s *StreamListener) notePeerSeq(seq int64) {
	s.recvMu.Lock()
	if seq > s.peerSeq {
		s.peerSeq = seq
	}
	s.recvMu.Unlock()
}

// peerAck is the highest peer-direction seq processed so far (rule 3).
func (s *StreamListener) peerAck() int64 {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	return s.peerSeq
}

// ackAccepted emits the rule-3 frame ack for one accepted peer frame: a
// transport-scoped stream.ack whose Ack field carries this side's processed
// high-water (the payload is "{}" — the ack coordinate lives in the envelope).
// The peer applies it to its retransmit retention the moment it lands.
func (s *StreamListener) ackAccepted(conn net.Conn) error {
	return s.writeFrame(conn, wire.Frame{
		Seq:     s.nextSeq(),
		Kind:    wire.EventAck,
		Payload: json.RawMessage(`{}`),
	})
}

func (s *StreamListener) marshal(d wire.Dispatched) json.RawMessage {
	b, _ := json.Marshal(d)
	return b
}

// writeFrame writes one framed envelope, piggybacking this side's rule-3 ack
// (stamped at write time so every outbound frame — including a retransmitted
// one — carries the CURRENT processed high-water for the peer's direction).
func (s *StreamListener) writeFrame(conn net.Conn, f wire.Frame) error {
	f.Ack = s.peerAck()
	b, err := wire.EncodeFrame(f)
	if err != nil {
		return err
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.writeLocked(conn, b)
}

// openConn makes conn the live connection (with its stop) and writes its
// hello in ONE sendMu hold (wire rule 4: no job frame precedes the hello).
// Every writer captures the connection under sendMu, so none reaches conn
// before its hello: a lane of the previous connection, still mid-offer,
// wrote its job.dispatched first when the publish and the hello were two
// steps (CO-17b).
func (s *StreamListener) openConn(conn net.Conn, stop chan struct{}) error {
	ack := s.peerAck()
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.conn, s.stopConn = conn, stop
	s.seq++
	b, err := wire.EncodeFrame(wire.Frame{Seq: s.seq, Ack: ack, Kind: wire.EventHello, Payload: s.helloPayload(s.seq)})
	if err != nil {
		return err
	}
	return s.writeLocked(conn, b)
}

// writeLocked writes one encoded frame; the caller holds sendMu.
func (s *StreamListener) writeLocked(conn net.Conn, b []byte) error {
	// Every write is bounded (wire rule 7): a peer that cannot drain one frame
	// within the idle bound is not live, and a write to it must never hold
	// sendMu forever. A failed write ends the stream: a timed-out write may
	// have left part of a frame on the socket, so the framing is gone.
	err := conn.SetWriteDeadline(time.Now().Add(s.live.Idle))
	if err == nil {
		_, err = conn.Write(b)
	}
	if err != nil {
		_ = conn.Close()
	}
	return err
}

func mapOutcome(outcome string) queue.OfferOutcome {
	switch outcome {
	case wire.OfferOutcomeAccepted:
		return queue.OfferAccepted
	case wire.OfferOutcomeBusy:
		return queue.OfferBusy
	default:
		return queue.OfferRefused
	}
}

// Stop gracefully stops the listener and waits for the serve goroutines.
func (s *StreamListener) Stop() {
	s.stopOnce.Do(func() {
		close(s.stop)
		_ = s.ln.Close()
		s.sendMu.Lock()
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.conn = nil
		s.sendMu.Unlock()
	})
	s.wg.Wait()
	_ = s.gen.Close()
}
