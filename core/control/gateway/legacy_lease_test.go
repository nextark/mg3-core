package gateway

// The retired dialect's route (legacy_lease.go), as its one deployed client
// reads it. Until 2026-11-11 the route had no test at all and sent the
// arbiter's internal refusal buckets: on 2026-11-10 its client was answered
// `host_lock` (the retired arbiter's `host_ram_busy`), fell into its
// unknown-state fallback and parked 300 s, exactly the life of its claim.

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
)

const (
	legacyCardA = "GPU-aaaaaaaa-0000-0000-0000-000000000001" // serves the excluded peer
	legacyCardB = "GPU-bbbbbbbb-0000-0000-0000-000000000002"
	legacyPeer  = "peer.x"
)

type legacyFixture struct {
	t   *testing.T
	s   *Server
	arb *arbiter.Arbiter
	clk *legacyClock
}

// legacyClock is a test clock seam for the legacy lease tests: it lets a test
// advance time deterministically past the keep-warm carry window (the arbiter's
// clockOver seam, operator 2026-12-14). Production never advances it.
type legacyClock struct {
	now time.Time
}

func (c *legacyClock) Now() time.Time { return c.now }
func (c *legacyClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func newLegacyFixture(t *testing.T) *legacyFixture {
	t.Helper()
	dir := t.TempDir()
	card := func(uuid, bdf, swappable string) string {
		return `{"uuid": "card-` + uuid + `", "bdf": "` + bdf + `", "vram_floor_mb": 3000,
			"resident_lane": "res.a", "resident_model_key": "res.a"` + swappable + `,
			"flip_hold_secs": 60, "heartbeat_timeout_secs": 180, "refusal_fresh_secs": 120,
			"min_ttl_secs": 30, "max_ttl_secs": 7200}`
	}
	files := map[string]string{
		"models.json": `{"models": {
			"res.a": {"id": "res.a", "path": "/m/res.a.gguf", "quantization": "Q6_K_M",
				"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000},
			"` + legacyPeer + `": {"path": "/m/peer.gguf", "quantization": "Q", "context": 1, "kv_type": "K",
				"mtp": false, "vision": false, "size_bytes": 1, "host_ram_exclusion": true,
				"host_ram_bytes": 36507222016, "unit": {"name": "mg3-llm-peer-x.service", "host": "127.0.0.1",
				"port": 29501, "advertised": "peer.x"}}}}`,
		"cards.json": `{"host": {"ram_reserve_bytes": 4294967296}, "cards": [` +
			card(legacyCardA, "00000000:01:00.0", `, "swappable_model_keys": ["`+legacyPeer+`"]`) + `,` +
			card(legacyCardB, "00000000:02:00.0", "") + `]}`,
		"personas.json": `{"personas": [{"persona": "res.a", "capabilities": ["llm.chat"],
			"model": "res.a", "card_chain": ["card-` + legacyCardB + `"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	arb, err := arbiter.New(reg, reg.Cards(), filepath.Join(dir, "arbiter.sqlite3"), stubVRAM{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	clk := &legacyClock{now: time.Now()}
	arb.SetClockOver(clk.Now)
	return &legacyFixture{t: t, s: &Server{arb: arb}, arb: arb, clk: clk}
}

// call sends one legacy body through the lease handler and returns the answer.
func (f *legacyFixture) call(body map[string]any) map[string]any {
	f.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	f.s.handleLease(rec, httptest.NewRequest(http.MethodPost, "/api/gpu/lease", bytes.NewReader(raw)))
	if rec.Code != http.StatusOK {
		f.t.Fatalf("legacy lease answered HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		f.t.Fatalf("unreadable answer %q: %v", rec.Body.String(), err)
	}
	return out
}

func legacyBody(action, lease, card string, prio int, job any) map[string]any {
	body := map[string]any{
		"action": action, "client": "persona-a", "lease_id": lease, "priority": prio,
		"owner_pid": os.Getpid(), "ttl_secs": 900,
		"resource": map[string]any{"kind": "gpu", "resource_key": "persona-a-primary", "device_uuid": card},
	}
	if job != nil {
		body["job"] = map[string]any{"id": job}
	}
	return body
}

// acquire asks for a lease the way the client does, riding the one flip step
// an unnamed borrower can meet (busy while the resident is stopped for it).
func (f *legacyFixture) acquire(lease, card string, prio int, job any) map[string]any {
	f.t.Helper()
	out := f.call(legacyBody("acquire", lease, card, prio, job))
	if out["state"] == "busy" && strings.HasPrefix(str(out["reason"]), "flip") {
		out = f.call(legacyBody("acquire", lease, card, prio, job))
	}
	return out
}

func str(v any) string { s, _ := v.(string); return s }

// excludedLease puts a managed exclusion-class lease on card A, the way the
// card-2's slot holds one for a reviewer job.
func (f *legacyFixture) excludedLease(prio int) {
	f.t.Helper()
	res := f.arb.Acquire(arbiter.Request{
		Card: "card-" + legacyCardA, Owner: "2835c0dd-bcec-4d5c-9060-ded82282c1e0", Unit: legacyPeer,
		Priority: prio, TTLSeconds: 900, OwnerPID: os.Getpid(), JobID: "review-1",
	})
	if res.State != "granted" {
		f.t.Fatalf("the excluded lease = %q, want granted", res.State)
	}
}

const (
	leaseOne   = "gpu-persona-a-aaaaaaaaaaaa"
	leaseTwo   = "gpu-persona-a-bbbbbbbbbbbb"
	leaseThree = "gpu-persona-a-cccccccccccc"
)

// TestLegacyRefusalsSpeakTheRetiredArbitersWords: every refusal state on this
// route is a word the retired arbiter said. The internal buckets it used to
// leak are named here as the wire contract's negative.
func TestLegacyRefusalsSpeakTheRetiredArbitersWords(t *testing.T) {
	t.Parallel()
	f := newLegacyFixture(t)

	if out := f.acquire(leaseOne, legacyCardB, 2, 100); out["state"] != "granted" || out["ok"] != true {
		t.Fatalf("the first lease = %v", out)
	}
	// A live lease at equal priority: the retired arbiter's `busy` ("gpu
	// leased by higher-or-equal client"); this route sent `priority_low`.
	out := f.acquire(leaseTwo, legacyCardB, 2, 101)
	if out["state"] != "busy" || out["ok"] != false || out["held_by"] != "persona-a" || out["held_priority"] != float64(2) {
		t.Fatalf("an equal request behind a live lease = %v, want state busy naming the holder", out)
	}
	if hint, _ := out["retry_after_secs"].(float64); hint <= 0 || hint >= 120 {
		t.Fatalf("retry_after_secs = %v, want inside the claim's life (120 s here)", out["retry_after_secs"])
	}
	// A weaker request past a waiting claim: the card's keep-warm carry holds
	// it (operator 2026-12-14, the rank ruling — a lower band waits the hand-off
	// wait after a release). `busy`, reason the carry's keep-warm line.
	if rel := f.call(legacyBody("release", leaseOne, legacyCardB, 2, 100)); rel["state"] != "released" {
		t.Fatalf("release = %v", rel)
	}
	out = f.acquire(leaseThree, legacyCardB, 3, 102)
	if out["state"] != "busy" || !strings.HasPrefix(str(out["reason"]), "keep-warm grace holds") {
		t.Fatalf("a weaker request past a waiting claim = %v, want state busy, reason the keep-warm carry", out)
	}
	// The exclusion's lock: `host_ram_busy` ; this route
	// sent `host_lock`.
	f.excludedLease(2)
	if out = f.acquire(leaseTwo, legacyCardB, 2, 101); out["state"] != "host_ram_busy" {
		t.Fatalf("a request under the host-RAM exclusion = %v, want state host_ram_busy", out)
	}

	// The whole vocabulary: no internal bucket has a wire form of its own.
	for internal, word := range map[string]string{
		"priority_low": "busy", "still_expiring": "busy", "higher_priority_waiter": "busy",
		"yielded": "busy", "host_lock": "host_ram_busy", "not_ready": "owner_unproven",
		"no_card": "resource_mismatch", "queue_busy": "queue_busy", "deferred": "deferred",
		"insufficient_vram": "insufficient_vram", "fenced": "fenced", "stop_failed": "stop_failed",
		"holder_unproven": "holder_unproven", "owner_unproven": "owner_unproven", "other": "other",
	} {
		probe := f.s.legacyProject(arbiter.Result{State: internal}, legacyLeaseRequest{}, legacyResource{}, "card-"+legacyCardB, "", 0, 0)
		if probe["state"] != word {
			t.Errorf("internal state %q reaches the legacy wire as %q, want %q", internal, probe["state"], word)
		}
	}
}

// TestLegacyHostRAMRefusalNamesTheLockHolder: the refusal names the live
// exclusion lease, its runtime and priority, on whichever card that lease
// sits. The client re-offers only when held_by names a holder that is not
// itself, so a refusal on the OTHER card must still name it.
func TestLegacyHostRAMRefusalNamesTheLockHolder(t *testing.T) {
	t.Parallel()
	f := newLegacyFixture(t)
	f.excludedLease(2)

	for _, card := range []string{legacyCardB, legacyCardA} { // the other card first
		out := f.acquire(leaseOne, card, 1, 100)
		if out["state"] != "host_ram_busy" || out["held_by"] != legacyPeer || out["held_priority"] != float64(2) {
			t.Fatalf("a host-RAM refusal on %s = %v, want held_by %q at priority 2", card, out, legacyPeer)
		}
		if hint, _ := out["retry_after_secs"].(float64); hint <= 0 {
			t.Fatalf("a host-RAM refusal carries no retry hint: %v", out)
		}
	}

	// Unproven admission with no live excluded lease behind it: the unit kept
	// the RAM past its lease. Nothing is attributed; the card's own facts stand.
	g := newLegacyFixture(t)
	g.arb.SetExcludedResidencyProbe(func() (string, error) { return legacyPeer, nil })
	out := g.acquire(leaseOne, legacyCardB, 1, 100)
	if out["state"] != "host_ram_busy" || out["held_by"] != "" || out["held_priority"] != float64(0) {
		t.Fatalf("a host-RAM refusal with no live excluded lease = %v, want no holder named", out)
	}
}

// TestLegacyAcquireCarriesTheDeclaredHostRAM: the retired dialect's acquire
// takes `host_ram_bytes` (INV-arbiter-13; Persona-A sends it): declared, a render
// is weighed by the ledger beside an excluded lease and admitted when it fits;
// undeclared, the blanket exclusion stands; negative is a bad request.
func TestLegacyAcquireCarriesTheDeclaredHostRAM(t *testing.T) {
	t.Parallel()
	f := newLegacyFixture(t)
	f.excludedLease(2)
	f.arb.SetHostRAMProbe(arbiter.HostRAMProbe{
		Available:    func() (int64, error) { return 30 << 30, nil },
		Anon:         func(string) (int64, error) { return 31 << 30, nil },
		ExternalAnon: func() (int64, error) { return 0, nil },
	})
	if out := f.acquire(leaseOne, legacyCardB, 2, 100); out["state"] != "host_ram_busy" {
		t.Fatalf("an undeclared render beside the excluded lease = %v, want host_ram_busy", out)
	}
	body := legacyBody("acquire", leaseTwo, legacyCardB, 2, 101)
	body["host_ram_bytes"] = int64(18) << 30
	if out := f.call(body); out["state"] != "granted" {
		t.Fatalf("a declared 18 GiB render beside the excluded lease = %v, want granted", out)
	}
	body = legacyBody("acquire", leaseThree, legacyCardB, 2, 102)
	body["host_ram_bytes"] = -1
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	f.s.handleLease(rec, httptest.NewRequest(http.MethodPost, "/api/gpu/lease", bytes.NewReader(raw)))
	if !strings.Contains(rec.Body.String(), "bad_request") {
		t.Fatalf("a negative host_ram_bytes = %d %s, want bad_request", rec.Code, rec.Body.String())
	}
}

// TestLegacyReleaseNamesTheNextJob: "I am releasing, and my next job for this
// card is this". The claim stands from the release on, counts against weaker
// work, is consumed by its own grant, and its job id matches the acquire's
// whether it came as a string or a number.
func TestLegacyReleaseNamesTheNextJob(t *testing.T) {
	t.Parallel()

	release := func(lease string, next any) map[string]any {
		body := legacyBody("release", lease, legacyCardB, 2, 100)
		if next != nil {
			body["next"] = next
		}
		return body
	}

	t.Run("recorded, standing, consumed by its grant", func(t *testing.T) {
		t.Parallel()
		f := newLegacyFixture(t)
		if out := f.acquire(leaseOne, legacyCardB, 2, 100); out["state"] != "granted" {
			t.Fatalf("the first lease = %v", out)
		}
		out := f.call(release(leaseOne, map[string]any{
			"lease_id": leaseTwo, "priority": 2, "job": map[string]any{"id": "84098"}})) // a JSON string
		if out["state"] != "released" || out["ok"] != true || out["next_recorded"] != true {
			t.Fatalf("release with next = %v, want released and next_recorded true", out)
		}
		if _, has := out["next_error"]; has {
			t.Fatalf("a recorded next carries next_error: %v", out)
		}
		// It counts against everyone else from that instant. The card's
		// keep-warm carry holds a weaker request after the release (operator
		// 2026-12-14, the rank ruling); the carry's keep-warm line is the
		// reason, not the next-job claim's higher_priority_waiter.
		if weaker := f.acquire(leaseThree, legacyCardB, 3, 102); weaker["state"] != "busy" || !strings.HasPrefix(str(weaker["reason"]), "keep-warm grace holds") {
			t.Fatalf("a weaker request with the next job's claim standing = %v, want busy/keep-warm carry", weaker)
		}
		// Its own acquire names the job as a NUMBER and consumes the claim.
		if got := f.acquire(leaseTwo, legacyCardB, 2, 84098); got["state"] != "granted" {
			t.Fatalf("the next job's acquire = %v, want granted", got)
		}
		if rel := f.call(legacyBody("release", leaseTwo, legacyCardB, 2, 84098)); rel["state"] != "released" {
			t.Fatalf("the next job's release = %v", rel)
		}
		if _, has := rel0(f, leaseTwo)["next_recorded"]; has {
			t.Fatalf("a release without next answers next_recorded")
		}
		// The batch's next job ran and released: the card's keep-warm carry
		// re-armed at that release (operator 2026-12-14, the rank ruling — an
		// external release always carries the window). Advance past the carry
		// window so the consumed claim's grant is what the test verifies, not
		// the carry.
		f.clk.Advance(121 * time.Second)
		if got := f.acquire(leaseThree, legacyCardB, 3, 102); got["state"] != "granted" {
			t.Fatalf("the weaker request after the batch = %v, want granted (the consumed claim must be gone)", got)
		}
	})

	t.Run("a numeric next job id matches too", func(t *testing.T) {
		t.Parallel()
		f := newLegacyFixture(t)
		f.acquire(leaseOne, legacyCardB, 2, 100)
		out := f.call(release(leaseOne, map[string]any{
			"lease_id": leaseTwo, "priority": 2, "job": map[string]any{"id": 84098}}))
		if out["next_recorded"] != true {
			t.Fatalf("release with a numeric next job id = %v", out)
		}
		f.acquire(leaseTwo, legacyCardB, 2, 84098)
		f.call(legacyBody("release", leaseTwo, legacyCardB, 2, 84098))
		// Advance past the keep-warm carry window (the batch's next job's
		// release re-armed it; operator 2026-12-14, the rank ruling).
		f.clk.Advance(121 * time.Second)
		if got := f.acquire(leaseThree, legacyCardB, 3, 102); got["state"] != "granted" {
			t.Fatalf("the claim of a numeric next job id was not consumed by its grant: %v", got)
		}
	})

	t.Run("a next job id that is not a number matches too", func(t *testing.T) {
		t.Parallel()
		f := newLegacyFixture(t)
		f.acquire(leaseOne, legacyCardB, 2, 100)
		out := f.call(release(leaseOne, map[string]any{
			"lease_id": leaseTwo, "priority": 2, "job": map[string]any{"id": "render-x7"}}))
		if out["next_recorded"] != true {
			t.Fatalf("release with a non-numeric next job id = %v", out)
		}
		own := legacyBody("acquire", leaseTwo, legacyCardB, 2, nil)
		own["active_job_id"] = "render-x7"
		if got := f.call(own); got["state"] == "busy" {
			got = f.call(own) // the flip step
			if got["state"] != "granted" {
				t.Fatalf("the next job's acquire = %v, want granted", got)
			}
		}
		rel := legacyBody("release", leaseTwo, legacyCardB, 2, nil)
		rel["active_job_id"] = "render-x7"
		f.call(rel)
		// Advance past the keep-warm carry window (the batch's next job's
		// release re-armed it; operator 2026-12-14, the rank ruling).
		f.clk.Advance(121 * time.Second)
		if got := f.acquire(leaseThree, legacyCardB, 3, 102); got["state"] != "granted" {
			t.Fatalf("the claim of a non-numeric next job id was not consumed by its grant: %v", got)
		}
	})

	t.Run("a release never fails because of its next", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			next any
			code string
		}{
			"not an object":    {"soon", nextMalformed},
			"no lease id":      {map[string]any{"priority": 2}, nextMalformed},
			"not a lease mint": {map[string]any{"lease_id": "my-next-job", "priority": 2}, arbiter.NextLeaseIDInvalid},
			"priority outside": {map[string]any{"lease_id": leaseTwo, "priority": 9}, arbiter.NextPriorityInvalid},
			"priority missing": {map[string]any{"lease_id": leaseTwo}, arbiter.NextPriorityInvalid},
		} {
			f := newLegacyFixture(t)
			if out := f.acquire(leaseOne, legacyCardB, 2, 100); out["state"] != "granted" {
				t.Fatalf("%s: the lease = %v", name, out)
			}
			out := f.call(release(leaseOne, tc.next))
			if out["state"] != "released" || out["ok"] != true {
				t.Fatalf("%s: the release itself = %v, want released", name, out)
			}
			if out["next_recorded"] != false || out["next_error"] != tc.code {
				t.Fatalf("%s: next_recorded=%v next_error=%v, want false and %q", name, out["next_recorded"], out["next_error"], tc.code)
			}
			// Nothing was recorded: the card is free for anyone — but the
			// keep-warm carry holds a weaker request after the release
			// (operator 2026-12-14, the rank ruling). Advance past the carry
			// window so the test verifies the card is free, not the carry.
			f.clk.Advance(121 * time.Second)
			if got := f.acquire(leaseThree, legacyCardB, 5, 102); got["state"] != "granted" {
				t.Fatalf("%s: a P5 request after a release whose next was refused = %v, want granted", name, got)
			}
		}
	})

	t.Run("the next job's claim never yields its own client's holder", func(t *testing.T) {
		t.Parallel()
		f := newLegacyFixture(t)
		f.acquire(leaseOne, legacyCardB, 2, 100)
		if out := f.call(release(leaseOne, map[string]any{
			"lease_id": leaseTwo, "priority": 1, "job": map[string]any{"id": "84098"}})); out["next_recorded"] != true {
			t.Fatalf("release with next = %v", out)
		}
		// Another job of the same client takes the card first, at the same
		// priority: the claim that still stands is its own client's batch.
		if got := f.acquire(leaseThree, legacyCardB, 1, 200); got["state"] != "granted" {
			t.Fatalf("the same client's other job = %v, want granted", got)
		}
		renew := legacyBody("renew", leaseThree, legacyCardB, 1, nil)
		renew["active_job_id"] = "201" // a new job on the lease: its boundary
		out := f.call(renew)
		if out["state"] != "renewed" || out["yield"] == true {
			t.Fatalf("a holder with only its own client's next claim standing = %v, want a plain renewal", out)
		}
	})
}

// rel0 releases a lease that is already released: the answer shape without next.
func rel0(f *legacyFixture, lease string) map[string]any {
	return f.call(legacyBody("release", lease, legacyCardB, 2, nil))
}

// TestLegacyLeaseJournalLinesTheReadback: the legacy surface's lease-visibility
// audit owed one live comparison — the legacy status read's answer versus the
// card's live lease during a due assignment. The comparison's INPUTS now
// journal-line themselves: the status readback (leased, handle, the owner a
// render-lane claim resolves to) and every action's arbiter outcome. The
// render lane's own lines (naming entry and lease) are the other half, already
// journaled — so the next due assignment records the comparison in the control
// journal without live observation.
//
// Serial: it captures the process log (the standard logger is
// process-global). The probe client is distinct so the assertions hold
// regardless of what other tests' lines interleave.
func TestLegacyLeaseJournalLinesTheReadback(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() { log.SetOutput(oldOut) })

	f := newLegacyFixture(t)
	body := func(action, lease string) map[string]any {
		b := legacyBody(action, lease, legacyCardB, 2, 100)
		b["client"] = "readback-probe" // distinct: the lines are mine to assert
		return b
	}
	assertLine := func(needle string) {
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, needle) {
				return
			}
		}
		t.Fatalf("journal has no line %q; got:\n%s", needle, buf.String())
	}

	// The readback on a FREE card: leased=false, no handle, and the read is
	// the record (the "no lease visible" side).
	out := f.call(body("status", leaseOne))
	if out["leased"] != false || out["state"] != "free" {
		t.Fatalf("status on a free card = %v, want leased=false free", out)
	}
	assertLine(`legacy_lease action=status card=card-` + legacyCardB + ` client=readback-probe leased=false lease_id= owner= prio=2 remaining_s=0`)
	buf.Reset()

	// The readback with the lease STANDING: the handle and the owner the
	// read names are the comparison the audit owed.
	if out = f.acquire(leaseOne, legacyCardB, 2, 100); out["state"] != "granted" {
		t.Fatalf("acquire = %v, want granted", out)
	}
	out = f.call(body("status", leaseOne))
	if out["leased"] != true || str(out["lease_id"]) != leaseOne {
		t.Fatalf("status on the leased card = %v, want leased=true %s", out, leaseOne)
	}
	assertLine(`legacy_lease action=status card=card-` + legacyCardB + ` client=readback-probe leased=true lease_id=` + leaseOne + ` owner=persona-a `)
	buf.Reset()

	// The actions journal-line the arbiter's answer: a refused acquire names
	// its wire state, a release names released + whether its next was
	// recorded. (The granted acquire above already journaled outcome=granted
	// inside its retry loop; the refusal here is the distinct case.)
	out = f.call(body("acquire", leaseTwo))
	if out["state"] != "busy" {
		t.Fatalf("a second acquire behind the live lease = %v, want busy", out)
	}
	assertLine(`legacy_lease action=acquire card=card-` + legacyCardB + ` client=readback-probe outcome=busy `)
	buf.Reset()

	out = f.call(legacyBody("release", leaseOne, legacyCardB, 2, 100))
	if out["state"] != "released" {
		t.Fatalf("release = %v, want released", out)
	}
	assertLine(`legacy_lease action=release card=card-` + legacyCardB + ` client=persona-a outcome=released `)
}
