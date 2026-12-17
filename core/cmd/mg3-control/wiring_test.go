package main

// RF2 (phase-1 gate audit): ONE validated config parser. The gateway
// composition derives the arbiter's governed card ids from the VALIDATED
// registry (config.Load → typed accessors); the second cards.json parser with
// the dead `{cards:[...]}` branch and the raw-`GPU-…` uuid fallback is gone.
//
// The startup-breakage proof is the composition against the ACTUAL deployed
// config/*.json shape (the object-keyed `card-GPU-…` form the old parser could
// not read at all: it only ever parsed a bare JSON array, so wireGateway failed
// at startup against the shipped config). The identity proof is the audit's
// acceptance chain:
//
//	governed ids == registry card ids == every persona chain entry resolves
//
// The deployed file's entry keys are read here as test EXPECTATIONS (not as a
// production parser): the composition must hand the arbiter exactly those
// registry keys — never the `id`-else-`uuid` fallback's raw `GPU-…` namespace,
// which matches no chain entry and fences every lease decision as no_card.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/gateway"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// deployedConfigDir is the checkout's real config/ directory (paths derived
// from the checkout; nothing here writes to it).
func deployedConfigDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// core/cmd/mg3-control/wiring_test.go -> two levels up is the module root.
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "example-registry")
}

// entryKeys returns the identity keys of one deployed config file: the keys of
// the models/cards/personas wrapper when the file nests one, else the top-level
// keys minus the registry's reserved keys (config.ReservedFileKey, the set
// parseFile itself reads — never a mirror). These are EXPECTED values for the
// assertions below.
func entryKeys(t *testing.T, path string, wrapper string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	src := top
	if w, ok := top[wrapper]; ok {
		src = nil
		if err := json.Unmarshal(w, &src); err != nil {
			t.Fatalf("parse %s wrapper %q: %v", path, wrapper, err)
		}
	}
	var keys []string
	for k := range src {
		if !config.ReservedFileKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// TestWireGatewayComposesOnDeployedConfigShape is the startup-breakage proof
// (RF2): the ACTUAL deployed object-form config must compose the gateway.
// The old second parser returned no ids (its wrapper branch was dead) or the
// raw uuid namespace against this shape — and its bare-array unmarshal failed
// outright, so wireGateway errored at startup on the shipped config.
func TestWireGatewayComposesOnDeployedConfigShape(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	state := t.TempDir()
	handler, stream, err := wireGateway(reg, state, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("wireGateway must compose against the deployed config shape (the startup-breakage this fixes): %v", err)
	}
	defer stream.Stop()
	if handler == nil {
		t.Fatal("wireGateway returned a nil handler")
	}
	if stream == nil {
		t.Fatal("wireGateway returned a nil stream listener")
	}
	// main's stall watch starts only on a handler that exposes the arbiter's
	// liveness probe; without it the watch silently never runs.
	r, ok := handler.(interface{ Responsive() })
	if !ok {
		t.Fatal("the composed handler exposes no Responsive probe: main's stall watch would never start")
	}
	done := make(chan struct{})
	go func() { r.Responsive(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Responsive did not return on an idle arbiter")
	}
}

// TestWireGatewayAttachesReportedProfileSource pins the SetProfiles wiring
// (8e8e458's disclosure): wireGateway hands the stream-fed ReportedProfiles
// to the gateway server, so GET /api/gpu/status's `profiles` block projects
// the execution peer's report. An unwired source (the disclosed production
// state) can never report: `profiles.reported` stays false no matter what the
// stream delivers.
func TestWireGatewayAttachesReportedProfileSource(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	state := t.TempDir()
	handler, stream, err := wireGateway(reg, state, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("wireGateway must compose on the deployed config shape: %v", err)
	}
	defer stream.Stop()
	go stream.Serve() // main drives the accept loop; the test does the same
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// The report names a registry persona's chain's first entry loaded with its
	// model key (test EXPECTATIONS derived from the registry, never a parser).
	// persona-a is the example registry's chat persona (model-x on card-a).
	per, ok := reg.Persona("persona-a")
	if !ok {
		t.Fatal("the registry must register the persona-a persona")
	}
	chain := per.CardChain()
	if len(chain) == 0 {
		t.Fatal("the persona-a persona must declare a card chain")
	}
	entry, model := chain[0], per.Model()

	// NEG: at boot there is no report at all (fail-closed truth: "no report
	// exists" — never invented warmth).
	st := getGPUStatus(t, srv.URL+"/api/gpu/status")
	if st.Profiles.Reported {
		t.Fatal("status reports a profile report before any peer reported (invented warmth)")
	}

	// The execution side reports over the REAL D15 stream: the listener's
	// routed profile.state frames feed the provider this composition attached.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	var client *wire.StreamClient
	client, err = wire.NewStreamClient(wire.StreamClientOptions{
		Addr: stream.Addr(), ReconnectInterval: 20 * time.Millisecond,
		OnEvent: func(wire.Event) {},
		OnConnect: func() {
			_ = client.Send(wire.ProfileState{Ready: true,
				Profiles: map[string]string{entry: model}})
		},
	})
	if err != nil {
		cancel()
		t.Fatalf("NewStreamClient: %v", err)
	}
	runDone := make(chan struct{})
	go func() { defer close(runDone); _ = client.Run(ctx) }()
	defer func() { cancel(); <-runDone }()

	// POS: the stream-reported truth reaches the status surface — possible
	// only when wireGateway attached the profiles source (SetProfiles).
	deadline := time.Now().Add(10 * time.Second)
	for {
		st = getGPUStatus(t, srv.URL+"/api/gpu/status")
		if st.Profiles.Reported {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("GET /api/gpu/status never saw the stream-reported profile truth (the SetProfiles wiring is missing)")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !st.Profiles.Ready {
		t.Error("profiles.ready = false, want the reported readiness")
	}
	if len(st.Profiles.Entries) != 1 ||
		st.Profiles.Entries[0] != (gateway.GpuStatusEntry{Entry: entry, Profile: model}) {
		t.Errorf("profiles.entries = %+v, want exactly [{%s %s}] (the reported snapshot)",
			st.Profiles.Entries, entry, model)
	}
	resident := 0
	for _, m := range st.Profiles.Models {
		if m.Resident {
			resident++
			if m.ModelKey != model {
				t.Errorf("resident model %q, want only %q reported loaded", m.ModelKey, model)
			}
		}
	}
	if resident != 1 {
		t.Errorf("resident model count = %d, want 1 (%q reported loaded)", resident, model)
	}
}

// getGPUStatus fetches GET /api/gpu/status as a registered subject (the route
// is subject-checked) and returns the pinned body, failing on any other shape.
func getGPUStatus(t *testing.T, url string) gateway.GpuStatusResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new status request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer service:mg3-probe")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/gpu/status = %d, want 200 (body %s)", resp.StatusCode, raw)
	}
	var st gateway.GpuStatusResponse
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("gpu status body is not the pinned shape: %q (%v)", raw, err)
	}
	return st
}

// TestDemandLedgerWiresOnDeployedConfigShape is grant 4's proof: the
// queue.DemandLedger seam is hooked to the arbiter lease client in the
// production composition — wireGateway composes on the ACTUAL deployed config
// shape with the seam attached (the TestWireGatewayComposesOnDeployedConfigShape
// pattern) — and the composed carrier is non-vacuous: it resolves the live
// owner proof behind a waiting job's demand from the live exclusion-class
// lease owner, delivers the typed row to the arbiter's demand ledger through
// the agreed lease API (RecordDemand lands the durable waiting claim —
// recording demand never grants), withdraws the terminal (client, job) claim
// on cancel, and publishes NOTHING when the demand is unproven (no live
// excluded lease owner — "unknown or unproven demand is not authority").
func TestDemandLedgerWiresOnDeployedConfigShape(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}

	// (a) The composition: wireGateway attaches the demand seam and still
	// composes against the deployed config shape (the startup-breakage
	// pattern — a broken seam wiring fails here).
	state := t.TempDir()
	handler, stream, err := wireGateway(reg, state, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("wireGateway must compose with the demand seam attached (deployed config shape): %v", err)
	}
	defer stream.Stop()
	if handler == nil {
		t.Fatal("wireGateway returned a nil handler")
	}

	// (b) The carrier (non-vacuous): a real arbiter over the deployed
	// registry, driven through the same leaseDemandLedger the composition
	// attaches. The exclusion class is read from the deployed models.json
	// (test EXPECTATIONS, never a production parser): its host_ram_exclusion
	// entries.
	excluded := deployedHostRAMExclusionKeys(t, filepath.Join(dir, "models.json"))
	if len(excluded) == 0 {
		t.Skip("the deployed config has no host-RAM-excluded model; this proof needs one as its non-vacuity carrier (the an excluded runtime retirement of 2026-12-07 emptied the class)")
	}
	unit := excluded[0]
	cards := governedCards(reg)
	arb, err := arbiter.NewWithDeps(reg, cards, nil,
		factLiveness{}, factVram{}, regExcl{reg: reg}, filepath.Join(t.TempDir(), "arbiter.sqlite3"))
	if err != nil {
		t.Fatalf("arbiter.NewWithDeps: %v", err)
	}
	ledger := &leaseDemandLedger{arb: arb}

	// NEG (unproven): with no live exclusion-class lease owner the demand
	// holder resolves empty — the row is never published.
	if proof := ledger.LiveOwnerProof(queue.Job{JobID: "job-waiting", Priority: 2}); proof != "" {
		t.Fatalf("with no live excluded lease owner the demand is unproven (never published), got proof %q", proof)
	}

	// The demand holder's identity is real lease activity: its own excluded
	// grant on a governed card (the typed row's facts are the ledger's own
	// records, never seeded).
	if res := arb.Acquire(arbiter.Request{Card: cards[0], Owner: "owner-excluded_runtime", Unit: unit,
		JobID: "job-resident", Priority: 2, TTLSeconds: 300, OwnerPID: 1000}); res.State != "granted" {
		t.Fatalf("excluded holder identity grant = %q, want granted", res.State)
	}

	// POS (proven -> delivered): the proof resolves and the typed row is
	// carried to the arbiter's demand ledger — the durable waiting claim is
	// the cooloff evidence.
	proof := ledger.LiveOwnerProof(queue.Job{JobID: "job-waiting", Priority: 2})
	if proof == "" {
		t.Fatal("a live excluded lease owner must resolve a live owner proof")
	}
	rows := []queue.DemandRow{{Unit: unit, JobID: "job-waiting", LiveOwnerProof: proof}}
	if err := ledger.PublishDemand(cards[0], rows); err != nil {
		t.Fatalf("PublishDemand: %v", err)
	}
	if rep := arb.Claimable(cards[0]); rep.Cooloff.State != arbiter.StateActive {
		t.Fatalf("the delivered demand claim must be the cooloff evidence, got %+v", rep.Cooloff)
	}

	// POS (withdrawn): the cancel withdraws the terminal (client, job) claim.
	if err := ledger.WithdrawDemand(cards[0], []string{"job-waiting"}); err != nil {
		t.Fatalf("WithdrawDemand: %v", err)
	}
	if rep := arb.Claimable(cards[0]); rep.Cooloff.State != arbiter.StateNone {
		t.Fatalf("after withdrawal the claim must be gone from every demand view, got %+v", rep.Cooloff)
	}

	// NEG (unproven rows never publish): a row without a live owner proof is
	// rejected, never delivered.
	if err := ledger.PublishDemand(cards[0], []queue.DemandRow{{Unit: unit, JobID: "job-unproven"}}); err == nil {
		t.Fatal("an unproven demand row must be rejected (unknown or unproven demand is not authority)")
	}
}

// TestDemandDeliveryOnFreeCardRecordsClaimAndLeavesCardFree is the
// deliverable-1 proof that recording demand NEVER grants, driven through the
// PRODUCTION demand carrier (leaseDemandLedger — the exact struct wireGateway
// attaches). The entry card is FREE and the VRAM probe proves its floor, so
// this is precisely the case the Acquire path would have GRANTED (a waiting
// demand taking the card it is only waiting for). POS: the delivery lands the
// durable waiting claim (the cooloff and host-RAM demand accounting count
// it). NEG: no lease is held on the entry card (nothing to release there),
// the delivery never reports a grant, and — after the demand holder's own
// identity lease ends and the derived host-RAM lock clears with it — a
// subsequent normal admission on the entry card is granted outright.
//
// Mutation guard: routing the delivery back through Acquire admits it on this
// free card, the undo-and-fail-batch tripwire fires, and this test fails on
// the delivery — the demand-only entry point is what keeps it green.
func TestDemandDeliveryOnFreeCardRecordsClaimAndLeavesCardFree(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	excluded := deployedHostRAMExclusionKeys(t, filepath.Join(dir, "models.json"))
	if len(excluded) == 0 {
		t.Skip("the deployed config has no host-RAM-excluded model; this proof needs one as its non-vacuity carrier (the an excluded runtime retirement of 2026-12-07 emptied the class)")
	}
	unit := excluded[0]
	cards := governedCards(reg)
	if len(cards) < 2 {
		t.Fatalf("this proof needs two governed cards (a free demand card and the holder's identity card), got %v", cards)
	}
	entry, idCard := cards[0], cards[1]

	arb, err := arbiter.NewWithDeps(reg, cards, nil,
		factLiveness{}, factVram{}, regExcl{reg: reg}, filepath.Join(t.TempDir(), "arbiter.sqlite3"))
	if err != nil {
		t.Fatalf("arbiter.NewWithDeps: %v", err)
	}
	ledger := &leaseDemandLedger{arb: arb}

	// The demand holder's identity is real lease activity: its own excluded
	// grant on the second card, live through the whole transition. The ENTRY
	// card stays free.
	if res := arb.Acquire(arbiter.Request{Card: idCard, Owner: "owner-excluded_runtime", Unit: unit,
		JobID: "job-resident", Priority: 2, TTLSeconds: 300, OwnerPID: 1000}); res.State != "granted" {
		t.Fatalf("excluded holder identity grant = %q, want granted", res.State)
	}

	// POS: the proven demand row is delivered to the FREE entry card and the
	// durable waiting claim lands (the demand accounting's live-owner-proofed
	// evidence).
	proof := ledger.LiveOwnerProof(queue.Job{JobID: "job-waiting", Priority: 2})
	if proof == "" {
		t.Fatal("a live excluded lease owner must resolve a live owner proof")
	}
	rows := []queue.DemandRow{{Unit: unit, JobID: "job-waiting", LiveOwnerProof: proof}}
	if err := ledger.PublishDemand(entry, rows); err != nil {
		t.Fatalf("PublishDemand on a free card must record the demand and leave the card free: %v", err)
	}
	rep := arb.Claimable(entry)
	if !rep.Reported || rep.Cooloff.State != arbiter.StateActive {
		t.Fatalf("the recorded demand claim must be the cooloff evidence, got %+v", rep)
	}
	if rep.HostRAM.Queued != 1 {
		t.Fatalf("host-RAM queued demand = %d, want 1 (live-owner-proofed)", rep.HostRAM.Queued)
	}

	// NEG (no lease row on the entry card): the delivery took no lease — the
	// holder has nothing to release there (the probe names a different
	// (client, job) key, so it must not touch the waiting claim either).
	if res := arb.Release(arbiter.Request{Card: entry, Owner: "owner-excluded_runtime", JobID: "job-resident",
		Priority: 2, TTLSeconds: 300, OwnerPID: 1000}); res.State != "not_ready" {
		t.Fatalf("the demand delivery must leave no lease on the entry card: release probe = %q, want not_ready", res.State)
	}
	if rep := arb.Claimable(entry); rep.HostRAM.Queued != 1 {
		t.Fatalf("the release probe must not withdraw the waiting claim, queued = %d", rep.HostRAM.Queued)
	}

	// End the demand holder's own identity lease: the derived host-RAM lock
	// clears with it (hostlock.go), so the admission below tests the ENTRY
	// CARD's freeness, not the lock.
	if res := arb.Release(arbiter.Request{Card: idCard, Owner: "owner-excluded_runtime", JobID: "job-resident",
		Priority: 2, TTLSeconds: 300, OwnerPID: 1000}); res.State != "released" {
		t.Fatalf("identity lease release = %q, want released", res.State)
	}

	// NEG (no grant) + POS (subsequent normal admission still works): a
	// normal (non-excluded) admission on the entry card is granted outright —
	// the delivery left nothing holding the card.
	if res := arb.Acquire(arbiter.Request{Card: entry, Owner: "coder", Unit: "model-coding-4",
		JobID: "job-coder", Priority: 1, TTLSeconds: 300, OwnerPID: 1001}); res.State != "granted" {
		t.Fatalf("subsequent normal admission on the entry card = %q, want granted (a demand delivery never takes the card)", res.State)
	}
}

// TestDemandWithdrawalNeverEndsTheHoldersOwnLease replays 2026-11-10 05:03:47-53
// through the production demand carrier. A typed row's owner is the live
// excluded holder, and the slot actor's lease id is stable, so the holder's
// next lease names the job its row was recorded for. When that job leaves the
// wait, the withdrawal must take the claim only: through Release it ended the
// fresh lease and shipped a stop the plane carried out against the start the
// lease had just admitted (`arbiter_stop grant=<own lease>`, run_failed).
func TestDemandWithdrawalNeverEndsTheHoldersOwnLease(t *testing.T) {
	t.Parallel()
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	unit, card := "", ""
	for _, key := range deployedHostRAMExclusionKeys(t, filepath.Join(dir, "models.json")) {
		for _, id := range governedCards(reg) {
			if c, ok := reg.Card(id); ok && c.Serves(key) {
				unit, card = key, id
			}
		}
	}
	if card == "" {
		t.Skip("the deployed config has no host-RAM-excluded model on a governed card; this proof needs one as its non-vacuity carrier (the an excluded runtime retirement of 2026-12-07 emptied the class)")
	}
	arb, err := arbiter.NewWithDeps(reg, governedCards(reg), nil,
		factLiveness{}, factVram{}, regExcl{reg: reg}, filepath.Join(t.TempDir(), "arbiter.sqlite3"))
	if err != nil {
		t.Fatalf("arbiter.NewWithDeps: %v", err)
	}
	var mu sync.Mutex
	var forwarded []wire.RuntimeGrant
	ledger := &leaseDemandLedger{arb: arb}
	ledger.setDecisionSink(func(g wire.RuntimeGrant) error {
		mu.Lock()
		defer mu.Unlock()
		forwarded = append(forwarded, g)
		return nil
	})
	const owner = "owner-slot"
	acquire := func(job string) {
		t.Helper()
		if res := arb.Acquire(arbiter.Request{Card: card, Owner: owner, Unit: unit, JobID: job,
			Priority: 2, TTLSeconds: 300, OwnerPID: 1000}); res.State != "granted" {
			t.Fatalf("holder acquire for %s = %q, want granted", job, res.State)
		}
	}

	// job-1 runs on the holder's lease; job-2 queues behind it as a typed row.
	acquire("job-1")
	proof := ledger.LiveOwnerProof(queue.Job{JobID: "job-2", Priority: 2})
	if proof == "" {
		t.Fatal("the live excluded holder must back the waiting row")
	}
	if err := ledger.PublishDemand(card, []queue.DemandRow{{Unit: unit, JobID: "job-2", LiveOwnerProof: proof}}); err != nil {
		t.Fatalf("PublishDemand: %v", err)
	}
	// job-1's lease ends; the same holder acquires for job-2 under the same id.
	if res := arb.Release(arbiter.Request{Owner: owner}); res.State != "released" {
		t.Fatalf("job-1 release = %q, want released", res.State)
	}
	acquire("job-2")

	// job-2 starts running, so the queue withdraws its row.
	if err := ledger.WithdrawDemand(card, []string{"job-2"}); err != nil {
		t.Fatalf("WithdrawDemand: %v", err)
	}
	if res := arb.Renew(arbiter.Request{Owner: owner, JobID: "job-2", TTLSeconds: 300}); res.State != "renewed" {
		t.Fatalf("the holder's renew after the withdrawal = %q, want renewed: a job's demand ending ended its owner's lease", res.State)
	}
	if got, _, _ := arb.DemandHolder(); got != owner {
		t.Fatalf("live excluded holder = %q after the withdrawal, want %q (the host lock outlives the lease's own job's demand)", got, owner)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(forwarded) != 0 {
		t.Fatalf("the withdrawal forwarded %+v: a stop for the holder's own lease would kill the start it admitted", forwarded)
	}
}

// regExcl is the host-RAM exclusion view derived from the deployed registry
// (models.json's host_ram_exclusion config fact — the arbiter reads the same
// fact through its registry view).
type regExcl struct{ reg *config.Registry }

func (h regExcl) Excluded(key string) bool {
	m, ok := h.reg.Model(key)
	return ok && m.HostRAMExclusion()
}

// deployedHostRAMExclusionKeys reads the deployed models.json for the model
// keys flagged host_ram_exclusion (test EXPECTATIONS, not a production
// parser — the registry's Model.HostRAMExclusion is the one named reader).
func deployedHostRAMExclusionKeys(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	src := top
	if w, ok := top["models"]; ok {
		src = nil
		if err := json.Unmarshal(w, &src); err != nil {
			t.Fatalf("parse %s models wrapper: %v", path, err)
		}
	}
	var keys []string
	for k, raw := range src {
		var m struct {
			HostRAMExclusion bool `json:"host_ram_exclusion"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			// Reserved metadata keys (e.g. "_comment") are not model entries.
			continue
		}
		if m.HostRAMExclusion {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// TestGovernedCardsAreRegistryCardIDs pins the identity half (RF2): the ids
// fed the arbiter are the validated registry card keys — governed ids ==
// registry card ids == every persona chain entry resolves, and the raw
// `GPU-…` uuid namespace is gone.
func TestGovernedCardsAreRegistryCardIDs(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	governed := governedCards(reg)

	// Expected: the deployed cards.json entry keys (the registry's card keys in
	// object form).
	want := entryKeys(t, filepath.Join(dir, "cards.json"), "cards")
	if len(governed) != len(want) {
		t.Fatalf("governed ids %v = %d, want the registry card keys %v = %d",
			governed, len(governed), want, len(want))
	}
	got := map[string]bool{}
	for _, id := range governed {
		got[id] = true
		// Every governed id is a VALIDATED registry card id (namespace proof:
		// the registry resolves it under its own key).
		c, ok := reg.Card(id)
		if !ok {
			t.Errorf("governed id %q does not resolve through the registry (a second parser's namespace?)", id)
			continue
		}
		// The raw GPU uuid fallback namespace must not leak through: when the
		// registry key differs from the uuid, the uuid is not a governed id.
		if c.UUID() != "" && c.UUID() != id && got[c.UUID()] {
			t.Errorf("governed set carries the raw uuid %q; the registry key is %q", c.UUID(), id)
		}
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("registry card key %q missing from the governed set %v", id, governed)
		}
	}

	// Registry card ids: the governed set covers the registry's card count
	// exactly (each governed id resolves above, so equal counts = equal sets).
	if len(governed) != reg.CardCount() {
		t.Errorf("governed %d ids, registry carries %d cards — a registered card is unreachable from every subject's chain",
			len(governed), reg.CardCount())
	}

	// Every persona chain entry resolves (INV-config-12's rule, asserted at
	// the composition boundary) and every card-type entry is governed.
	for _, name := range entryKeys(t, filepath.Join(dir, "personas.json"), "personas") {
		p, ok := reg.Persona(name)
		if !ok {
			t.Errorf("deployed persona %q does not resolve through the registry", name)
			continue
		}
		for _, entry := range p.CardChain() {
			if _, ok := reg.Card(entry); ok {
				if !got[entry] {
					t.Errorf("persona %s chain card %q resolves in the registry but is not governed", name, entry)
				}
				continue
			}
			if _, ok := reg.Slot(entry); !ok {
				t.Errorf("persona %s chain entry %q resolves to neither a card nor a remote slot", name, entry)
			}
		}
	}
}

// --- the wake wiring (the production composition's wake glue) ----------------

// wireWakeRegistry renders the wake-wiring fixture registry: the remote-device-a
// slot the wake route resolves and the mg3 service subject its declared set
// admits (the deployed-shape pieces this glue needs).
func wireWakeRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	models := `{"models": {"model-chat": {"id": "model-chat", "path": "/models/model-chat.gguf",
  "quantization": "Q4_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000}}}`
	cards := `{"cards": [{"id": "GPU-WIRE", "uuid": "GPU-WIRE-0000", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 30000, "resident_lane": "model-chat", "resident_model_key": "model-chat",
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200}],
 "slots": {"remote-device-a": {"host": "127.0.0.1", "port": 9, "enabled": true}}}`
	personas := `{"personas": [{"persona": "chat", "capabilities": ["llm.chat"],
   "model": "model-chat", "card_chain": ["GPU-WIRE"], "default_priority": 3}]}`
	for name, body := range map[string]string{
		"models.json": models, "cards.json": cards, "personas.json": personas,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load fixture: %v", err)
	}
	return reg
}

// wakeRecorder records the runtime.wake demands the execution-side client
// receives over the real stream.
type wakeRecorder struct {
	mu  sync.Mutex
	got []wire.RuntimeWake
}

func (r *wakeRecorder) deliver(ev wire.Event) {
	if w, ok := ev.(wire.RuntimeWake); ok {
		r.mu.Lock()
		r.got = append(r.got, w)
		r.mu.Unlock()
	}
}

func (r *wakeRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func (r *wakeRecorder) first() (wire.RuntimeWake, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.got) == 0 {
		return wire.RuntimeWake{}, false
	}
	return r.got[0], true
}

// waitWake polls cond until true or the wait bound expires.
func waitWake(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// postWake posts one wake demand through the composed handler with the
// fixture's subject credential.
func postWake(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer service:mg3-execution")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestWireGatewayWakeWiringIsTheStreamOutboxSender: the production
// composition's wake glue, end to end over the REAL stream. The wake token is
// RUNTIME STATE resolved by the MG3_GATEWAY_CREDENTIAL precedent (the
// MG3_WAKE_TOKEN env first, then the state-dir `wake-token` file); the
// WakeSink is the stream-outbox sender (SendWake); the composed handler
// answers the closed receipt {"state":"pending"} while the execution-side
// client receives runtime.wake carrying the provisioned token. NEG: with no
// provisioned token the seam fails CLOSED (503 wake_unavailable) — never a
// fake success, never a compiled-in token — and a present-but-empty token
// file fails the composition loudly.
func TestWireGatewayWakeWiringIsTheStreamOutboxSender(t *testing.T) {
	reg := wireWakeRegistry(t)

	// compose builds the real composition and the execution-side stream
	// client, waiting for the peer to attach (the live-write path).
	compose := func(t *testing.T, state string) (http.Handler, *wakeRecorder) {
		t.Helper()
		handler, sl, err := wireGateway(reg, state, "127.0.0.1:0")
		if err != nil {
			t.Fatalf("wireGateway: %v", err)
		}
		t.Cleanup(sl.Stop)
		// main() drives the listener's Serve; the test drives it too.
		go sl.Serve()
		rec := &wakeRecorder{}
		connected := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		client, err := wire.NewStreamClient(wire.StreamClientOptions{
			Addr: sl.Addr(), OnEvent: rec.deliver, ReconnectInterval: 10 * time.Millisecond,
			OnConnect: func() {
				select {
				case connected <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("NewStreamClient: %v", err)
		}
		go func() { _ = client.Run(ctx) }()
		waitWake(t, "the execution-side peer to attach", func() bool {
			select {
			case <-connected:
				return true
			default:
				return false
			}
		})
		return handler, rec
	}

	t.Run("state-dir file source", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, wakeTokenFile), []byte("wire-wake-token\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", wakeTokenFile, err)
		}
		t.Setenv(wakeTokenEnv, "") // the file source is the one under test
		handler, rec := compose(t, state)

		resp := postWake(t, handler, "/v1/runtime/device-a/wake")
		if resp.Code != http.StatusOK {
			t.Fatalf("wake = %d, want 200 (body %s)", resp.Code, resp.Body.String())
		}
		var receipt map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &receipt); err != nil {
			t.Fatalf("decode receipt: %v", err)
		}
		if receipt["state"] != "pending" || receipt["slot"] != "remote-device-a" {
			t.Fatalf("receipt = %v, want {pending remote-device-a}", receipt)
		}
		waitWake(t, "the wake demand over the real stream", func() bool { return rec.count() >= 1 })
		got, _ := rec.first()
		if got.Entry != "remote-device-a" {
			t.Errorf("wake entry = %q, want remote-device-a", got.Entry)
		}
		if got.Token != "wire-wake-token" {
			t.Errorf("wake carried the wrong token (want the file's value, whitespace-trimmed)")
		}
	})

	t.Run("environment source wins", func(t *testing.T) {
		t.Setenv(wakeTokenEnv, "env-wake-token")
		handler, rec := compose(t, t.TempDir())

		resp := postWake(t, handler, "/v1/runtime/device-a/wake")
		if resp.Code != http.StatusOK {
			t.Fatalf("wake = %d, want 200 (body %s)", resp.Code, resp.Body.String())
		}
		waitWake(t, "the wake demand over the real stream", func() bool { return rec.count() >= 1 })
		got, _ := rec.first()
		if got.Token != "env-wake-token" {
			t.Errorf("wake carried the wrong token (want the env value)")
		}
	})

	t.Run("no token fails closed", func(t *testing.T) {
		t.Setenv(wakeTokenEnv, "")
		handler, _ := compose(t, t.TempDir())

		resp := postWake(t, handler, "/v1/runtime/device-a/wake")
		if resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("wake with no provisioned token = %d, want 503 (body %s)", resp.Code, resp.Body.String())
		}
		var errObj map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &errObj); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		// 2026-10-29 wake-receipt parity (decided semantics): the fail-closed
		// no-token answer is the original's 503 {"state":"pending","code":...}
		// vocabulary (device_watchdog/http.py gateway_wakeup) — pending keeps the
		// caller's bounded wait; never a fake ready. The pre-change pin asserted
		// the generic error envelope (wake_unavailable) whose shape the caller
		// reads as an invalid_receipt throw.
		if errObj["state"] != "pending" || errObj["code"] != "wake_refused" {
			t.Errorf("receipt = %v, want 503 pending/wake_refused (fail closed, never a fake success)", errObj)
		}
	})

	t.Run("empty token file fails loudly", func(t *testing.T) {
		t.Setenv(wakeTokenEnv, "")
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, wakeTokenFile), []byte("\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", wakeTokenFile, err)
		}
		if _, _, err := wireGateway(reg, state, "127.0.0.1:0"); err == nil {
			t.Fatal("a present-but-empty wake token file must fail the composition loudly (a mis-provisioned credential never silently downgrades)")
		}
	})
}

// --- the production VRAM probe (INV-arbiter-6) ------------------------------

// withSMIRun runs fn with the nvidia-smi measurement seam replaced (the same
// seam core/cmd/mg3-execution/vram.go's production probe carries). NO test here
// ever runs real nvidia-smi.
func withSMIRun(t *testing.T, run smiRunFunc) {
	t.Helper()
	prev := runNvidiaSMI
	runNvidiaSMI = run
	t.Cleanup(func() { runNvidiaSMI = prev })
}

// TestVRAMProbeExactCardMeasurement is the provider POS (core/cmd/mg3-execution/
// vram_test.go's discipline): the measurement is the exact card's free VRAM in
// whole MiB, queried by the card's pinned GPU UUID — the query itself proves
// the exact-card addressing (never "the first GPU").
func TestVRAMProbeExactCardMeasurement(t *testing.T) {
	reg, err := config.Load(deployedConfigDir(t))
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	cards := governedCards(reg)
	if len(cards) == 0 {
		t.Fatal("the deployed config must register at least one card")
	}
	c, ok := reg.Card(cards[0])
	if !ok {
		t.Fatalf("registry must resolve its own card id %q", cards[0])
	}
	var gotName string
	var gotArgs []string
	p := &nvidiaSMIProbe{reg: reg, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte("23456\n"), nil
	}}

	free, err := p.FreeMB(cards[0], time.Now())
	if err != nil {
		t.Fatalf("FreeMB: %v", err)
	}
	if free != 23456 {
		t.Errorf("free MiB = %d, want 23456", free)
	}
	if gotName != "nvidia-smi" {
		t.Errorf("probe ran %q, want nvidia-smi", gotName)
	}
	wantArg := "--id=" + c.UUID()
	if !containsArg(gotArgs, wantArg) {
		t.Errorf("probe args %q missing %s (the measurement must address the exact card)", gotArgs, wantArg)
	}
}

// TestVRAMProbeUnprovableMeasurementsError is the provider NEG: every
// unprovable measurement is an error, never a fabricated zero (INV-arbiter-6:
// an unproven measurement is unproven — the caller fences).
func TestVRAMProbeUnprovableMeasurementsError(t *testing.T) {
	reg, err := config.Load(deployedConfigDir(t))
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	cards := governedCards(reg)
	cases := []struct {
		name string
		card string
		out  []byte
		err  error
	}{
		{"unknown card", "GPU-NOPE", []byte("100\n"), nil},
		{"command failure", cards[0], nil, errors.New("nvidia-smi: no devices found")},
		{"garbage answer", cards[0], []byte("N/A\n"), nil},
		{"empty answer", cards[0], []byte("\n"), nil},
		{"negative answer", cards[0], []byte("-5\n"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &nvidiaSMIProbe{reg: reg, run: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return tc.out, tc.err
			}}
			free, err := p.FreeMB(tc.card, time.Now())
			if err == nil {
				t.Fatalf("FreeMB = %d, want an error (an unprovable measurement must never read as a number)", free)
			}
			if free != 0 {
				t.Errorf("FreeMB returned %d alongside the error, want 0", free)
			}
		})
	}
}

// containsArg reports whether the probe's command args carry want.
func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// grantRecorder records the runtime.grant decision records the execution-side
// client receives over the real stream (the decision sink's consumer).
type grantRecorder struct {
	mu  sync.Mutex
	got []wire.RuntimeGrant
}

func (r *grantRecorder) deliver(ev wire.Event) {
	if g, ok := ev.(wire.RuntimeGrant); ok {
		r.mu.Lock()
		r.got = append(r.got, g)
		r.mu.Unlock()
	}
}

func (r *grantRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func (r *grantRecorder) first() (wire.RuntimeGrant, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.got) == 0 {
		return wire.RuntimeGrant{}, false
	}
	return r.got[0], true
}

// postLeaseAcquire posts one lease acquire body to the composed handler as the
// deployed probe subject and returns the decoded closed response body.
func postLeaseAcquire(t *testing.T, handler http.Handler, body wire.LeaseAcquire) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal acquire body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/gpu/lease", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer service:mg3-probe")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lease acquire = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("lease response is not the pinned shape: %s (%v)", rec.Body.String(), err)
	}
	return out
}

// TestWireGatewayWiresTheVRAMProbeIntoTheComposedArbiter is the composed
// acquire POS/NEG on the deployed config shape (the
// TestWireGatewayComposesOnDeployedConfigShape family): the arbiter wireGateway
// composes CARRIES the production probe — an acquire through the COMPOSED
// handler is granted when the probe proves room (POS) and the granted
// decision record rides the decision sink to the execution-side peer (the
// wireGateway decision-sink POS, closed with the probe), while a probe that
// proves none — or cannot measure at all — fences insufficient_vram and
// forwards nothing (NEG; unproven is never a fabricated zero).
//
// Mutation guard: dropping the probe from wireGateway's arbiter.New (nil =
// unproven, INV-arbiter-6) fences the POS case and this test fails there.
func TestWireGatewayWiresTheVRAMProbeIntoTheComposedArbiter(t *testing.T) {
	reg, err := config.Load(deployedConfigDir(t))
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	cards := governedCards(reg)
	if len(cards) == 0 {
		t.Fatal("the deployed config must register at least one card")
	}
	card := cards[0]
	c, ok := reg.Card(card)
	if !ok {
		t.Fatalf("registry must resolve its own card id %q", card)
	}

	// compose builds the real composition and the execution-side stream peer,
	// waiting for the peer to attach (the live-write path).
	compose := func(t *testing.T) (http.Handler, *grantRecorder) {
		t.Helper()
		units := func(names ...string) ([]string, error) {
			out := make([]string, len(names))
			for i := range out {
				out[i] = "LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=\n"
			}
			return out, nil
		}
		ram := arbiter.HostRAMProbe{Available: func() (int64, error) { return 128 << 30, nil }, Anon: func(string) (int64, error) { return 0, nil }, ExternalAnon: func() (int64, error) { return 0, nil }}
		handler, sl, err := wireGatewayWithHost(reg, t.TempDir(), "127.0.0.1:0", func(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }, units, ram)
		if err != nil {
			t.Fatalf("wireGateway: %v", err)
		}
		t.Cleanup(sl.Stop)
		go sl.Serve() // main drives the accept loop; the test drives it too
		rec := &grantRecorder{}
		connected := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		client, err := wire.NewStreamClient(wire.StreamClientOptions{
			Addr: sl.Addr(), OnEvent: rec.deliver, ReconnectInterval: 10 * time.Millisecond,
			OnConnect: func() {
				select {
				case connected <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("NewStreamClient: %v", err)
		}
		go func() { _ = client.Run(ctx) }()
		waitWake(t, "the execution-side peer to attach", func() bool {
			select {
			case <-connected:
				return true
			default:
				return false
			}
		})
		return handler, rec
	}

	// acquire is one lease acquire naming the test's own live process as the
	// owner identity (the composed arbiter's /proc liveness proves it real).
	acquire := wire.LeaseAcquire{
		Action: "acquire", Card: card, Client: "service:mg3-probe",
		Priority: 2, TTLSeconds: 300, OwnerPID: os.Getpid(), JobID: "job-vram-probe",
	}

	t.Run("probe proves room: granted and the decision rides the sink", func(t *testing.T) {
		// The fake answer proves the card's effective floor (the deployed
		// vram_floor_mb is far below 90000 MiB).
		withSMIRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("90000\n"), nil
		})
		handler, rec := compose(t)

		resp := postLeaseAcquire(t, handler, acquire)
		if resp["ok"] != true || resp["state"] != "granted" {
			t.Fatalf("acquire with the probe proving room = %v, want {ok:true state:granted}", resp)
		}

		// POS (the decision sink): the granted decision record reaches the
		// execution-side peer over the real stream — possible only when the
		// composed arbiter granted (a fenced decision mints no record).
		waitWake(t, "the runtime.grant decision record over the real stream", func() bool {
			return rec.count() >= 1
		})
		g, _ := rec.first()
		if g.Entry != card || g.Decision != wire.RuntimeDecisionStart {
			t.Errorf("decision record = %+v, want entry %q decision %q", g, card, wire.RuntimeDecisionStart)
		}
		if g.Runtime != c.ResidentModelKey() {
			t.Errorf("decision runtime = %q, want the entry's resident runtime %q", g.Runtime, c.ResidentModelKey())
		}
	})

	t.Run("probe proves none: fenced and nothing forwarded", func(t *testing.T) {
		withSMIRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("1\n"), nil // far below the card floor
		})
		handler, rec := compose(t)

		resp := postLeaseAcquire(t, handler, acquire)
		if resp["ok"] != false || resp["state"] != "insufficient_vram" {
			t.Fatalf("acquire with no proven room = %v, want {ok:false state:insufficient_vram}", resp)
		}
		assertNoGrant(t, rec)
	})

	t.Run("probe cannot measure: fenced, never a fabricated zero", func(t *testing.T) {
		withSMIRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("nvidia-smi: no devices found")
		})
		handler, rec := compose(t)

		resp := postLeaseAcquire(t, handler, acquire)
		if resp["ok"] != false || resp["state"] != "insufficient_vram" {
			t.Fatalf("acquire with an unprovable measurement = %v, want {ok:false state:insufficient_vram}", resp)
		}
		assertNoGrant(t, rec)
	})
}

// assertNoGrant asserts, on a bounded settle, that no decision record reached
// the execution-side peer (a refusal or fence mints none and forwards none).
func assertNoGrant(t *testing.T, rec *grantRecorder) {
	t.Helper()
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if rec.count() != 0 {
			g, _ := rec.first()
			t.Fatalf("a fenced acquire must forward no decision record, got %+v", g)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type leaseProbe struct{}

func (leaseProbe) FreeMB(string, time.Time) (int, error) { return 32000, nil }

// The composition --dry-run shares writes no lease: a render lease standing
// in the store its state directory holds is still there afterwards. Until
// 2026-12-01 the composition rebuilt the render lane, which releases every
// render lease no running row explains — in the live store when --dry-run
// was given no --state-dir.
func TestTheDryCompositionReleasesNoRenderLease(t *testing.T) {
	reg, err := config.Load(deployedConfigDir(t))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	state := t.TempDir()
	cards := governedCards(reg)
	arb, err := arbiter.New(reg, cards, filepath.Join(state, "arbiter.sqlite3"), leaseProbe{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	const owner = "render:render-v1-a-park-of-the-process-before"
	res := arb.Acquire(arbiter.Request{Card: cards[0], Owner: owner, Priority: 3, TTLSeconds: 600,
		JobID: "render-v1-a-park-of-the-process-before", OwnerPID: os.Getpid(), Reason: "render persona-a"})
	if res.State != "granted" {
		t.Fatalf("fixture: the render lease was not granted: %+v", res)
	}
	standing := func() bool {
		leases, err := arb.OpenLeases()
		if err != nil {
			t.Fatalf("OpenLeases: %v", err)
		}
		for _, ls := range leases {
			if ls.LeaseID == owner {
				return true
			}
		}
		return false
	}
	if !standing() {
		t.Fatal("fixture: the lease does not stand")
	}
	_, stream, err := wireGatewayListen(reg, state, "127.0.0.1:0", unboundListen)
	if err != nil {
		t.Fatalf("the dry composition: %v", err)
	}
	stream.Stop()
	if !standing() {
		t.Fatal("the dry composition released a render lease in the store it was pointed at")
	}
}
