package plane

// P5's production wiring (D14) + the review rework's Finding-1/2 proofs: the
// composition constructs ONE INV-execution-19 Switcher per profiled remote
// entry, bound to that entry's serial actor identity, and the idle-wait tick
// consumes the decision (tickProfiles: Decide -> Switcher.Run). These tests
// drive the REAL production sequence — refresh -> tickProfiles -> report ->
// refresh through plane.Build wiring, with the endpoint's model-list probe
// served by a real httptest boundary (never a hand-fed `loaded`) — and prove
// the tracker's three-identity truth (entry key / profile name / model): the
// switch-verified profile NAME survives refresh, a loaded profile reads
// satisfied (no re-fire), ProfileState reports the true profile name stably,
// the activity re-anchor fires only on a real physical identity change, and
// the no-demand idle-return actually REACHES Switcher.Run with the anchor
// target. Only the device control channel and the Sender are faked — the
// fake channel speaks the REAL control wire (installer/device-b's Response/
// StrictBody codecs through the real device.Client).
//
// NOTE: the fixture endpoint is loopback/closed-test-port only — no test may
// touch a live endpoint (device-b :9096 is NEVER called).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
	"github.com/nextark/mg3-core/core/execution/device"
)

// wPChannel is the scripted device control channel (device.Channel — the real
// wire shape through the real device.Client).
type wPChannel struct {
	mu    sync.Mutex
	lines []string
	calls []wPCall
	next  int
}

type wPCall struct {
	response  []byte
	transport error
}

func (f *wPChannel) Do(_ context.Context, requestLine string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, requestLine)
	if f.next >= len(f.calls) {
		return nil, fmt.Errorf("wP channel: unexpected call %q (script exhausted)", requestLine)
	}
	c := f.calls[f.next]
	f.next++
	return c.response, c.transport
}

func (f *wPChannel) push(calls ...wPCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, calls...)
}

func (f *wPChannel) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...)
}

// wPWireOK / wPWireErr encode one control-wire response message.
func wPWireOK(t *testing.T, body any) []byte {
	t.Helper()
	raw, err := device.StrictBody(body)
	if err != nil {
		t.Fatalf("StrictBody(%T): %v", body, err)
	}
	return wPWireMessage(t, 200, raw)
}

func wPWireMessage(t *testing.T, status int, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := (device.Response{Status: status, Body: raw}).Encode(&buf); err != nil {
		t.Fatalf("encode response: %v", err)
	}
	return buf.Bytes()
}

// wPStatus renders a ready device status matching one fixture pin.
func wPStatus(profile string) device.Status {
	p := wPPins[profile]
	return device.Status{State: "ready", Profile: profile, Model: p.model,
		ContextTokens: p.ctx, Busy: false, PID: 7}
}

// wPSwitchScript is the device script of one warm switch from -> to.
func wPSwitchScript(t *testing.T, from, to string) []wPCall {
	t.Helper()
	return []wPCall{
		{response: wPWireOK(t, wPStatus(from))},
		{response: wPWireOK(t, device.TransitionResult{Status: wPStatus(to)})},
		{response: wPWireOK(t, wPStatus(to))},
	}
}

const (
	wPEntry   = "remote-device-b"
	wPModel   = "/var/lib/mg3/models/model-small.gguf"
	wPContext = 65536
	wPChat    = "/var/lib/mg3/models/model-chat.gguf"
	wPChatCtx = 43008
	wPAgent   = "/var/lib/mg3/models/agentcpm.gguf"
	wPAgentCx = 32768
)

// wPPins is the fixture's registered profile set: profile NAME -> the pinned
// MODEL (the /v1/models identity) + context. The three identities stay
// distinct: the entry key is wPEntry (routing), the profile names are these
// keys, the models are the artifact paths the endpoint advertises.
var wPPins = map[string]struct {
	model string
	ctx   int
}{
	"model-chat":      {wPChat, wPChatCtx},
	"model-small": {wPModel, wPContext},
	"agentcpm":  {wPAgent, wPAgentCx},
}

// wPEndpoint is the fake remote endpoint: the REAL probe boundary
// (/v1/models serves the controllable model list — the identities the
// tracker's refresh observes).
type wPEndpoint struct {
	mu     sync.Mutex
	models []string
	srv    *httptest.Server
}

func newWPEndpoint(t *testing.T, models ...string) *wPEndpoint {
	t.Helper()
	e := &wPEndpoint{models: models}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.models == nil {
			http.Error(w, `{"error":"no model loaded"}`, http.StatusInternalServerError)
			return
		}
		type modelID struct {
			ID string `json:"id"`
		}
		_ = json.NewEncoder(w).Encode(struct {
			Data []modelID `json:"data"`
		}{Data: func() []modelID {
			out := make([]modelID, 0, len(e.models))
			for _, m := range e.models {
				out = append(out, modelID{ID: m})
			}
			return out
		}()})
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// set replaces the served model identities (a real physical change behind
// the endpoint); down makes the endpoint unobservable (reachable but not a
// readable model list).
func (e *wPEndpoint) set(models ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.models = models
}

func (e *wPEndpoint) down() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.models = nil
}

func (e *wPEndpoint) url() string { return e.srv.URL }

// wPSender records the plane's outbound events.
type wPSender struct {
	mu  sync.Mutex
	evs []wire.Event
}

func (s *wPSender) Send(ev wire.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evs = append(s.evs, ev)
	return nil
}

// wPRegistry builds the fixture registry: one local card and the remote slot
// remote-device-b with the registered profiles above, the ANCHOR model binding
// naming the anchor profile (the config anchor rule: a profiled slot's
// `model` IS its anchor profile's name), and the INV-execution-18 knob at 1s
// so a standing demand fires without a long test. The endpoint is the given
// URL (full-URL endpoint form).
func wPRegistry(t *testing.T, endpoint string, graceSecs int, customize ...func(map[string]string)) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	profiles := ``
	names := make([]string, 0, len(wPPins))
	for name := range wPPins {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		p := wPPins[name]
		if i > 0 {
			profiles += ","
		}
		profiles += `"` + name + `": {"model": "` + p.model + `",
        "context_tokens": ` + strconv.Itoa(p.ctx) + `, "gpu_kv": true,
        "sha256": "` + strings.Repeat("a", 64) + `"}`
	}
	files := map[string]string{
		"models.json": `{
  "models": {
    "model-chat": {"id": "model-chat", "path": "/var/lib/mg3/models/model-chat.gguf",
      "quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-coding": {"id": "model-coding", "path": "/var/lib/mg3/models/model-coding.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000}
  }
}`,
		"cards.json": `{
  "cards": [
    {"uuid": "GPU-11111111-2222-3333-4444-555555555555", "bdf": "00000000:01:00.0",
     "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding"}
  ],
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
  "execution": {"demand_preemption_seconds": 1},
  "slots": {
    "remote-device-b": {"endpoint": "` + endpoint + `/v1/chat/completions", "enabled": true,
      "model": "model-chat",
      "idle_grace_seconds": ` + strconv.Itoa(graceSecs) + `, "switch_backoff_secs": 60,
      "profiles": {` + profiles + `}}
  }
}`,
		"personas.json": `{
  "personas": [
    {"persona": "rbq.device-b", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["remote-device-b"], "default_priority": 3}
  ]
}`,
	}
	for _, edit := range customize {
		edit(files)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("fixture registry must load cleanly: %v", err)
	}
	return reg
}

// wPVRAM is unused (no local backend is stopped in these tests).
type wPVRAM struct{}

func (wPVRAM) FreeBytes(context.Context, string) (int64, error) { return 0, nil }

// wPLease is the local card entry's lease API (unused: no job dispatches in
// these tests — Build requires the seam to exist).
type wPLease struct{}

func (wPLease) Acquire(string, int, json.RawMessage) (slot.LeaseOutcome, error) {
	return slot.LeaseOutcome{Outcome: wire.OfferOutcomeBusy}, nil
}

func (wPLease) Renew(string) slot.Renewal { return slot.Renewal{} }
func (wPLease) Release(string) error      { return nil }

// wPHarness is one composition test's plane + fakes.
type wPHarness struct {
	t        *testing.T
	p        *Plane
	channel  *wPChannel
	sender   *wPSender
	endpoint *wPEndpoint
}

func wPBuildAt(t *testing.T, endpoint string, graceSecs int, calls ...wPCall) *wPHarness {
	t.Helper()
	channel := &wPChannel{calls: calls}
	sender := &wPSender{}
	opts := Options{
		Registry:    wPRegistry(t, endpoint, graceSecs),
		ModelsJSON:  []byte(`{"models": {}}`),
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return nil },
		VRAM:        wPVRAM{},
		LeaseFor:    func(string) slot.LeaseAPI { return wPLease{} },
		Sender:      sender,
		UnitControl: newCCUnits(),
		WakeAuth:    "wake-token",
		SwitchControlFor: func(string) lifecycle.DeviceControl {
			return device.Client{Ch: channel}
		},
	}
	p, err := Build(opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return &wPHarness{t: t, p: p, channel: channel, sender: sender}
}

// wPRefresh is the production refresh step (profileLoop's first half).
func (h *wPHarness) wPRefresh() {
	h.t.Helper()
	h.p.profile.refresh(context.Background())
}

// wPProfileName asserts the tracker's loaded identity for the entry.
func (h *wPHarness) wPProfileName(want string, context string) {
	h.t.Helper()
	if got := h.p.profile.loadedFor(wPEntry); got != want {
		h.t.Fatalf("%s: tracker loaded %q, want %q", context, got, want)
	}
	st := h.p.ProfileState()
	if got := st.Profiles[wPEntry]; got != want {
		h.t.Fatalf("%s: ProfileState %v, want %s=%q (the true profile name, stably)", context, st.Profiles, wPEntry, want)
	}
}

// TestBuildConstructsOneSwitcherPerProfiledEntry: the production construction
// (P3's review residual). A profiled remote entry gets exactly one actor-bound
// switcher; a profiled entry without a device control channel FAILS the
// composition by name (never a silent no-switcher).
func TestBuildConstructsOneSwitcherPerProfiledEntry(t *testing.T) {
	h := wPBuildAt(t, "http://127.0.0.1:59991", 300)
	if _, ok := h.p.switches[wPEntry]; !ok {
		t.Fatalf("switches %v: entry %q has no switch wiring", h.p.switches, wPEntry)
	}
	// Construction gap: a profiled entry with no control channel fails loudly.
	_, err := Build(Options{
		Registry:    wPRegistry(t, "http://127.0.0.1:59991", 300),
		ModelsJSON:  []byte(`{"models": {}}`),
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return nil },
		VRAM:        wPVRAM{},
		LeaseFor:    func(string) slot.LeaseAPI { return wPLease{} },
		Sender:      &wPSender{},
		UnitControl: newCCUnits(),
	})
	if err == nil {
		t.Fatal("Build without SwitchControlFor for a profiled entry: accepted, want a named construction error")
	}
}

// TestTickProfilesRunsDemandSwitchEndToEnd: the demand -> Decide -> Run path
// through the PRODUCTION wiring, followed by the production refresh — the
// switch-verified profile name must SURVIVE the probe (the review's
// line-296 assertion, now driven through refresh instead of hand-fed).
//
// PRE-FIX FAILURE: refresh overwrites the verified name with the entry key
// and the tracker reads "model-chat" instead of "model-small".
func TestTickProfilesRunsDemandSwitchEndToEnd(t *testing.T) {
	ep := newWPEndpoint(t, wPChat)
	h := wPBuildAt(t, ep.url(), 300, wPSwitchScript(t, "model-chat", "model-small")...)
	h.wPRefresh()
	h.wPProfileName("model-chat", "boot observation")

	profile := "model-small"
	h.p.OnEvent(wire.ProfileDemand{
		DemandID: "pd-1", Entry: wPEntry, Profile: &profile,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_100,
	})
	// INV-execution-18: the continuous unmet window (1s knob) preempts the
	// 300s idle grace.
	time.Sleep(1100 * time.Millisecond)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()

	if n := len(h.channel.sent()); n != 3 {
		h.t.Fatalf("device calls %v, want the 3-call switch transaction", h.channel.sent())
	}
	// The physical change behind the switch, then the production refresh:
	// the verified NAME survives the probe (three distinct identities — the
	// entry key is never reported as the loaded identity).
	ep.set(wPModel)
	h.wPRefresh()
	h.wPProfileName("model-small", "after switch + refresh")
}

// TestProductionSequenceIdentitySatisfiedStable drives the real production
// sequence (refresh -> tickProfiles -> report -> refresh, plane.Build
// wiring) and proves the review's three clauses:
//
//  1. the activity identity re-anchor fires ONLY on a real physical identity
//     change — same-identity refreshes must not re-anchor (or the idle
//     return would be starved forever by probe cadence), while a positively
//     observed identity change does re-anchor (the grace restarts);
//  2. a loaded profile reads SATISFIED against its standing demand — no
//     re-fire (no already-loaded no-op churn);
//  3. ProfileState reports the true profile NAME stably (no flip to the
//     entry key, no absent flap — INV-queue-14's exact-name hold).
//
// PRE-FIX FAILURE: refresh clobbers the verified name with the entry key.
func TestProductionSequenceIdentitySatisfiedStable(t *testing.T) {
	ep := newWPEndpoint(t, wPChat)
	// grace 3s: long enough for the stay assertions, short enough for the
	// fire assertions within a few seconds of real time.
	h := wPBuildAt(t, ep.url(), 3, wPSwitchScript(t, "model-chat", "model-small")...)
	h.wPRefresh()
	h.wPProfileName("model-chat", "boot: the anchor profile is the true name")

	// The demand switch (the report seeds the verified name).
	profile := "model-small"
	h.p.OnEvent(wire.ProfileDemand{
		DemandID: "pd-1", Entry: wPEntry, Profile: &profile,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_100,
	})
	time.Sleep(1100 * time.Millisecond)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 3 {
		h.t.Fatalf("demand switch: device calls %v, want the 3-call transaction", h.channel.sent())
	}
	switchedAt := time.Now()

	// The physical change behind our own switch; the production refresh
	// confirms it (clause 3: the name survives; clause 1: same identity).
	ep.set(wPModel)
	h.wPRefresh()
	h.wPProfileName("model-small", "refresh after the switch")

	// Clause 2: the standing demand naming the loaded profile reads
	// satisfied — the tick must not re-fire (no already-loaded churn).
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 3 {
		h.t.Fatalf("satisfied demand re-fired: device calls %v, want none beyond the first transaction", h.channel.sent())
	}

	// Clause 1 (same identity -> NO re-anchor): release the demand and wait
	// the grace. A same-identity refresh in between must not postpone the
	// idle return.
	h.p.OnEvent(wire.ProfileDemand{
		DemandID: "pd-1", Entry: wPEntry, Profile: nil,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_200,
	})
	time.Sleep(time.Until(switchedAt.Add(1500 * time.Millisecond)))
	h.wPRefresh()
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 3 {
		h.t.Fatalf("idle-return fired early: device calls %v at grace-1.5s", h.channel.sent())
	}
	time.Sleep(time.Until(switchedAt.Add(3400 * time.Millisecond)))
	h.channel.push(wPSwitchScript(t, "model-small", "model-chat")...)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	lines := h.channel.sent()
	if n := len(lines); n != 6 || !strings.Contains(strings.Join(lines, "\n"), "select/model-chat") {
		h.t.Fatalf("idle-return after the grace: device calls %v, want the anchor switch (same-identity refresh must not re-anchor)", lines)
	}
	// The report of the anchor switch.
	h.wPProfileName("model-chat", "after the idle return")

	// Clause 1 (real change -> re-anchor): a positively observed identity
	// change restarts the grace.
	ep.set(wPAgent)
	h.wPRefresh()
	h.wPProfileName("agentcpm", "out-of-band physical change")
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 6 {
		h.t.Fatalf("idle-return fired despite the fresh identity change: device calls %v at change+0s", h.channel.sent())
	}
	changedAt := time.Now()
	time.Sleep(time.Until(changedAt.Add(1200 * time.Millisecond)))
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 6 {
		h.t.Fatalf("idle-return fired before the restarted grace: device calls %v at change+1.2s (the identity change must re-anchor)", h.channel.sent())
	}
	time.Sleep(time.Until(changedAt.Add(3400 * time.Millisecond)))
	h.channel.push(wPSwitchScript(t, "agentcpm", "model-chat")...)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	lines = h.channel.sent()
	if n := len(lines); n != 9 || !strings.Contains(strings.Join(lines[6:], "\n"), "select/model-chat") {
		h.t.Fatalf("idle-return after the restarted grace: device calls %v, want the anchor switch from the new identity", lines)
	}
}

// TestIdleReturnE2EReachesSwitcherRunWithAnchorTarget (Finding 2): the
// no-demand idle-return ACTUALLY reaches Switcher.Run with the anchor target
// through the wired composition — the anchor is a REGISTERED profile (the
// config anchor rule), so rule 4's target is never refused
// switch_unknown_profile.
//
// PRE-FIX FAILURE: the tracker's clobbered identity prevents the idle-return
// from ever firing at the composition (and a non-profile anchor would be
// refused switch_unknown_profile at Run).
func TestIdleReturnE2EReachesSwitcherRunWithAnchorTarget(t *testing.T) {
	ep := newWPEndpoint(t, wPChat)
	h := wPBuildAt(t, ep.url(), 1, wPSwitchScript(t, "model-chat", "model-small")...)
	h.wPRefresh()
	// Get onto a non-anchor profile with a demand switch, then release the
	// demand: rule 4 must fire the return to the anchor.
	profile := "model-small"
	h.p.OnEvent(wire.ProfileDemand{
		DemandID: "pd-1", Entry: wPEntry, Profile: &profile,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_100,
	})
	time.Sleep(1100 * time.Millisecond)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 3 {
		h.t.Fatalf("demand switch: device calls %v, want the 3-call transaction", h.channel.sent())
	}
	ep.set(wPModel)
	h.wPRefresh()
	h.p.OnEvent(wire.ProfileDemand{
		DemandID: "pd-1", Entry: wPEntry, Profile: nil,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_200,
	})
	time.Sleep(1200 * time.Millisecond) // past the 1s grace
	h.channel.push(wPSwitchScript(t, "model-small", "model-chat")...)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	lines := strings.Join(h.channel.sent(), "\n")
	if !strings.Contains(lines, "select/model-chat") {
		h.t.Fatalf("idle-return must REACH Switcher.Run with the anchor target: device calls %v, want a select of the anchor profile model-chat", h.channel.sent())
	}
	// The idle-return half (after the demand switch's 3-call transaction)
	// must select the ANCHOR, never another non-anchor profile.
	if tail := strings.Join(h.channel.sent()[3:], "\n"); strings.Contains(tail, "select/model-small") {
		h.t.Errorf("idle-return selected a non-anchor profile: %v", h.channel.sent())
	}
	h.wPProfileName("model-chat", "after the idle return")
}

// TestTickProfilesStaysWithoutDemand: the no-demand contrast — with no
// standing demand and a freshly observed entry the decision stays (the idle
// grace has not expired) and the device is never touched.
func TestTickProfilesStaysWithoutDemand(t *testing.T) {
	h := wPBuildAt(t, "http://127.0.0.1:59991", 300)
	h.p.tickProfiles(context.Background())
	h.p.DrainSwitchTicksForTest()
	if n := len(h.channel.sent()); n != 0 {
		h.t.Errorf("device calls %v, want none (no demand, no expired grace)", h.channel.sent())
	}
}

// TestTrackerIdentityTruth (Finding 1's truth table): the tracker's loaded
// identity is positive evidence only — setLoaded (the switch receipt) wins
// until a positively-observed identity says otherwise, an unobservable
// refresh PRESERVES it (never delete-and-reset-to-key), and a positive
// observation of no registered identity is the truthful absence.
func TestTrackerIdentityTruth(t *testing.T) {
	cur := identityObservation{}
	tk := newProfileTracker()
	tk.add(wPEntry, profileEntry{
		key:      "model-chat", // the entry key / anchor — NEVER a loaded identity of a profiled entry
		profiles: map[string]string{"model-chat": wPChat, "model-small": wPModel},
		probe:    func(context.Context) identityObservation { return cur },
	})
	ctx := context.Background()
	tk.setLoaded(wPEntry, "model-small") // the switch transaction's verified receipt

	// Unobservable/unknown: preserved (the review's core).
	cur = identityObservation{}
	tk.refresh(ctx)
	if got := tk.loadedFor(wPEntry); got != "model-small" {
		t.Fatalf("unobservable refresh changed the identity to %q, want the verified name preserved", got)
	}
	// Positive verification of the same identity: preserved.
	cur = identityObservation{Observable: true, Identity: "model-small"}
	tk.refresh(ctx)
	if got := tk.loadedFor(wPEntry); got != "model-small" {
		t.Fatalf("verifying refresh changed the identity to %q, want preserved", got)
	}
	// Positive observation of a DIFFERENT identity (out-of-band switch): wins.
	cur = identityObservation{Observable: true, Identity: "model-chat"}
	tk.refresh(ctx)
	if got := tk.loadedFor(wPEntry); got != "model-chat" {
		t.Fatalf("out-of-band observation read %q, want model-chat", got)
	}
	// Positive absence (serving no registered identity): the truthful
	// absence — absent from the report, never the entry key and never a
	// ""-loaded fiction.
	cur = identityObservation{Observable: true}
	tk.refresh(ctx)
	if got := tk.loadedFor(wPEntry); got != "" {
		t.Fatalf("positive absence read %q, want the truthful absence", got)
	}
	if _, ok := tk.snapshot().Profiles[wPEntry]; ok {
		t.Fatalf("snapshot %v: a positively unloaded entry must be ABSENT", tk.snapshot().Profiles)
	}
}

// wPFakeProbe is a scripted lifecycle.Probe for the identity-mapping test.
type wPFakeProbe struct {
	res lifecycle.ProbeResult
	err error
}

func (f *wPFakeProbe) Probe(context.Context) (lifecycle.ProbeResult, error) {
	return f.res, f.err
}

// TestEntryProbeIdentityMapping: the probe's MODEL list is matched back to
// the registered PROFILE NAME — the entry key, the profile name and the
// model stay three distinct identities (never aliased, the review's
// vocabulary rule).
func TestEntryProbeIdentityMapping(t *testing.T) {
	reg := wPRegistry(t, "http://127.0.0.1:59991", 300)
	s, ok := reg.Slot(wPEntry)
	if !ok {
		t.Fatal("fixture slot missing")
	}
	fp := &wPFakeProbe{res: lifecycle.ProbeResult{Reachable: true, Verified: true, Models: []string{wPModel}}}
	e := entryProfile("model-chat", s, fp, nil)
	obs := e.probe(context.Background())
	if !obs.Observable || obs.Identity != "model-small" {
		t.Errorf("profiled observation %+v, want the PROFILE NAME model-small (model %q and key %q are never reported as the identity)",
			obs, wPModel, "model-chat")
	}
	// A transport failure is unobservable (never an identity), and it is the
	// remote's `unreachable` evidence (CO-9); an answer that is not a
	// verified model list is unobservable but reachable.
	fp.err = errors.New("connection refused")
	fp.res = lifecycle.ProbeResult{}
	if obs := e.probe(context.Background()); obs.Observable || !obs.Unreachable {
		t.Errorf("transport-failure observation %+v, want unobservable and unreachable", obs)
	}
	fp.err, fp.res = nil, lifecycle.ProbeResult{Reachable: true}
	if obs := e.probe(context.Background()); obs.Observable || obs.Unreachable {
		t.Errorf("unverified answer observed as %+v, want unobservable, never unreachable", obs)
	}
	// A local card reports the runtime it RUNS: its resident while that is what is
	// materialized, a swappable peer while that is (never the resident by
	// assumption), and the truthful absence when nothing is.
	ce := entryProfile("model-coding", nil, nil, func(context.Context) (string, bool) { return "model-coding", true })
	if obs := ce.probe(context.Background()); obs.Identity != "model-coding" {
		t.Errorf("card observation %+v, want the resident key", obs)
	}
	peer := entryProfile("model-coding", nil, nil, func(context.Context) (string, bool) { return "coding.q7", true })
	if obs := peer.probe(context.Background()); !obs.Observable || obs.Identity != "coding.q7" {
		t.Errorf("card running a swappable peer observed as %+v, want the peer's key, not the resident", obs)
	}
	dark := entryProfile("model-coding", nil, nil, func(context.Context) (string, bool) { return "", false })
	if obs := dark.probe(context.Background()); !obs.Observable || obs.Identity != "" || obs.Unreachable {
		t.Errorf("card running nothing observed as %+v, want the positive absence (a local card is never unreachable)", obs)
	}
}

// TestRefreshReportsUnreachableWithoutChargingPeers (CO-9): an endpoint that
// never answers is reported unreachable, and its probe bound is not charged to
// another entry probed in the same round (a sequential round read every entry
// after the dark one unreachable). The report changes when the set changes and
// drops the entry once it answers.
func TestRefreshReportsUnreachableWithoutChargingPeers(t *testing.T) {
	t.Parallel()
	answering := false
	var mu sync.Mutex
	tk := newProfileTracker()
	tk.add("remote-dark", profileEntry{key: "dark", probe: func(ctx context.Context) identityObservation {
		mu.Lock()
		up := answering
		mu.Unlock()
		if up {
			return identityObservation{Observable: true, Identity: "dark"}
		}
		<-ctx.Done() // no answer inside the round's bound
		return identityObservation{Unreachable: true}
	}})
	tk.add("remote-lit", profileEntry{key: "lit", probe: func(ctx context.Context) identityObservation {
		// Answers late in the round, but well inside its own bound.
		select {
		case <-time.After(profileProbeTimeout / 2):
		case <-ctx.Done():
			return identityObservation{Unreachable: true}
		}
		return identityObservation{Observable: true, Identity: "lit"}
	}})
	if !tk.refresh(context.Background()) {
		t.Fatal("first round: a newly dark entry must change the report")
	}
	snap := tk.snapshot()
	if !slices.Equal(snap.Unreachable, []string{"remote-dark"}) || snap.Profiles["remote-lit"] != "lit" {
		t.Fatalf("snapshot %+v, want only remote-dark unreachable and remote-lit observed", snap)
	}
	mu.Lock()
	answering = true
	mu.Unlock()
	if !tk.refresh(context.Background()) {
		t.Fatal("the dark entry answering again must change the report")
	}
	if snap := tk.snapshot(); len(snap.Unreachable) != 0 {
		t.Fatalf("snapshot %+v, want no unreachable entry once it answers", snap)
	}
}

// TestRequireRegisteredAnchor (Finding 2's defense in depth): the
// composition refuses to wire a profiled entry whose anchor is not one of its
// registered profiles — BY NAME, before constructing anything (the config
// rule refuses such registries at load; this catches a future rule gap).
func TestRequireRegisteredAnchor(t *testing.T) {
	reg := wPRegistry(t, "http://127.0.0.1:59991", 300)
	s, ok := reg.Slot(wPEntry)
	if !ok {
		t.Fatal("fixture slot missing")
	}
	if err := requireRegisteredAnchor(wPEntry, "model-chat", s.Profiles()); err != nil {
		t.Fatalf("registered anchor refused: %v", err)
	}
	err := requireRegisteredAnchor(wPEntry, "model-coding", s.Profiles())
	if err == nil || !strings.Contains(err.Error(), "model-coding") ||
		!strings.Contains(err.Error(), "not a registered profile") {
		t.Fatalf("unregistered anchor: err %v, want the refusal naming the anchor", err)
	}
	err = requireRegisteredAnchor(wPEntry, "", s.Profiles())
	if err == nil || !strings.Contains(err.Error(), "is absent") {
		t.Fatalf("absent anchor: err %v, want the refusal naming the gap", err)
	}
}

// TestRouterEntryClaims: the switch preconditions' positive evidence — the
// running job and every open ownership claim on the entry (a dispatched job
// whose boundary is still open). A switch requires both empty; the claims are
// sorted for deterministic evidence.
func TestRouterEntryClaims(t *testing.T) {
	r := newRouter(&wPSender{}, nil, func(string) {}, func(wire.RuntimeGrant) {}, func(wire.ProfileDemand) {}, nil, nil, nil)
	r.jobs["j2"] = &jobRecord{entry: wPEntry, running: true}
	r.jobs["j1"] = &jobRecord{entry: wPEntry}
	r.jobs["other"] = &jobRecord{entry: "remote-other", running: true}
	running, open := r.entryClaims(wPEntry)
	if running != "j2" {
		t.Errorf("running %q, want j2", running)
	}
	if len(open) != 2 || open[0] != "j1" || open[1] != "j2" {
		t.Errorf("open claims %v, want [j1 j2] (sorted, this entry only)", open)
	}
	delete(r.jobs, "j1")
	delete(r.jobs, "j2")
	running, open = r.entryClaims(wPEntry)
	if running != "" || len(open) != 0 {
		t.Errorf("empty-entry evidence running=%q open=%v, want positively none", running, open)
	}
}
