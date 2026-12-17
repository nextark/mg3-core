package queue

// INV-queue-17 internal: named-profile demand publication (profile.demand).
//
// The queue publishes each entry's standing named-model hold demand — one row
// per (entry, profile) pair a WAITING `named_model_not_loaded` job demands on a
// REGISTERED REMOTE slot — and its release when the demand stops standing.
// The publisher is demand data and nothing else: it changes no hold, no
// dispatch and no authority (the held job stays held and undispated after
// publication). The operator's explicit selection (SelectProfile) rides the
// same feed.
//
// Fakes only (the ProfileReadiness seam and the ProfileDemandFeed seam are
// injected); no live services. Every negative is paired with a positive per
// D14.

import (
	"errors"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// remoteRb is the fixture's registered remote slot (INV-config-8) with its
// registered profile set (`profiles`, INV-config-13 pinned digests).
const remoteRb = "remote-device-b"

// profileDemandRegistry builds the fixture registry: the shared models, the
// local card + starvation bound, the registered remote slot remote-device-b with
// the registered profiles model-small / other-profile / alpha-profile /
// beta-profile, and two personas — rbq.device-b chained to the remote slot and
// model-local chained to the local card.
func profileDemandRegistry(t *testing.T) *config.Registry {
	t.Helper()
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	profiles := func(names ...string) string {
		out := ""
		for i, n := range names {
			if i > 0 {
				out += ",\n      "
			}
			out += `"` + n + `": {"model": "/var/lib/mg3/models/` + n + `.gguf",
        "context_tokens": 65536, "gpu_kv": true, "sha256": "` + digest + `"}`
		}
		return out
	}
	cards := `{
  "card-GPU-11111111-2222-3333-4444-555555555555": {
    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
    "bdf": "00000000:01:00.0", "vram_floor_mb": 30000,
    "resident_lane": "model-coding", "resident_model_key": "model-coding"
  },
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
  "slots": {
    "` + remoteRb + `": {"host": "192.0.2.N", "port": 9096, "enabled": true,
      "model": "other-profile",
      "profiles": {
      ` + profiles("model-small", "other-profile", "alpha-profile", "beta-profile") + `
      }}
  }
}`
	personas := `{
  "personas": [
    {"persona": "rbq.device-b", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["` + remoteRb + `"], "default_priority": 3},
    {"persona": "model-local", "capabilities": ["llm.coding"],
     "model": "model-coding", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3}
  ]
}`
	return loadFixture(t, map[string]string{
		"models.json": modelsJSON, "cards.json": cards, "personas.json": personas,
	})
}

// pinDemandModels adds the pin targets as registered models: the loader
// requires a `card@model` pin to name a REGISTERED model (INV-config-12,
// validation.go). model-small is both a registered model AND a profile of
// remote-device-b (the positive pin); model-chat is a registered model that is NOT a
// profile of remote-device-b (the membership negative — my feed's
// slot.Profiles()[pin] check skips it).
const pinDemandModels = `{
  "models": {
    "model-coding": {"id": "model-coding", "path": "/var/lib/mg3/models/model-coding.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-chat": {"id": "model-chat", "path": "/var/lib/mg3/models/model-chat.gguf",
      "quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-small": {"id": "model-small", "path": "/var/lib/mg3/models/model-small.gguf",
      "quantization": "Q4_K_M", "context": 65536, "kv_type": "q8_0", "size_bytes": 1000000}
  }
}`

// pinDemandPersonas is the pin-demand fixture's persona table: the work/
// review-lane shape. rbpin.device-b is a `current` persona pinned to remote-device-b's
// model-small profile (`remote-device-b@model-small`); rbbare.device-b is `current` on the
// BARE entry (no pin); rbnotprofile.device-b is `current` pinned to a registered
// model that is NOT a profile of remote-device-b (model-chat — the membership
// negative). The slot and its profiles match profileDemandRegistry.
const pinDemandPersonas = `{
  "personas": [
    {"persona": "rbq.device-b", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["` + remoteRb + `"], "default_priority": 3},
    {"persona": "rbpin.device-b", "capabilities": ["llm.chat"],
     "model": "current", "card_chain": ["` + remoteRb + `@model-small"], "default_priority": 3},
    {"persona": "rbbare.device-b", "capabilities": ["llm.chat"],
     "model": "current", "card_chain": ["` + remoteRb + `"], "default_priority": 3},
    {"persona": "rbnotprofile.device-b", "capabilities": ["llm.chat"],
     "model": "current", "card_chain": ["` + remoteRb + `@model-chat"], "default_priority": 3},
    {"persona": "model-local", "capabilities": ["llm.coding"],
     "model": "model-coding", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3}
  ]
}`

// pinDemandRegistry builds the same slot as profileDemandRegistry with the
// pin-demand models + persona tables.
func pinDemandRegistry(t *testing.T) *config.Registry {
	t.Helper()
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	profiles := func(names ...string) string {
		out := ""
		for i, n := range names {
			if i > 0 {
				out += ",\n      "
			}
			out += `"` + n + `": {"model": "/var/lib/mg3/models/` + n + `.gguf",
        "context_tokens": 65536, "gpu_kv": true, "sha256": "` + digest + `"}`
		}
		return out
	}
	cards := `{
   "card-GPU-11111111-2222-3333-4444-555555555555": {
     "uuid": "GPU-11111111-2222-3333-4444-555555555555",
     "bdf": "00000000:01:00.0", "vram_floor_mb": 30000,
     "resident_lane": "model-coding", "resident_model_key": "model-coding"
   },
   "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
   "slots": {
     "` + remoteRb + `": {"host": "192.0.2.N", "port": 9096, "enabled": true,
       "model": "other-profile",
       "profiles": {
       ` + profiles("model-small", "other-profile", "alpha-profile", "beta-profile") + `
       }}
   }
}`
	return loadFixture(t, map[string]string{
		"models.json": pinDemandModels, "cards.json": cards, "personas.json": pinDemandPersonas,
	})
}

// pinDemandHarness composes a queue over the pin-demand registry with the
// injected readiness + demand seams (the work/review-lane shape: `current`
// personas pinning a remote slot's profile).
func pinDemandHarness(t *testing.T, profiles ProfileReadiness, feed ProfileDemandFeed) *Queue {
	t.Helper()
	reg := pinDemandRegistry(t)
	store := newTempStore(t, "harnesspdpin")
	q := newFromStore(reg, store, Options{
		Clock:    NewFakeClock(time.Unix(1_730_000_000, 0)),
		Profiles: profiles, ProfileDemand: feed,
	})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// admitCurrentOn admits a uid-less (starts queued) `current` job (names no
// model) on a persona — the pin-demand feed's subject.
func admitCurrentOn(t *testing.T, q *Queue, subject, persona string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: persona, Priority: &v,
		Purpose: "chat.interactive",
		NativeSession: fixtureIdentity(q, persona)})
	if r.Error != nil {
		t.Fatalf("admit current %s: %v", subject, r.Error)
	}
	return r.Job.JobID
}

// fakeProfileFeed is the fake ProfileDemandFeed seam: it records every
// published batch and can be told to fail (the retry discipline's probe).
type fakeProfileFeed struct {
	rows   []wire.ProfileDemand
	fail   error
	batchN int
}

func (f *fakeProfileFeed) PublishProfileDemand(rows []wire.ProfileDemand) error {
	if f.fail != nil {
		return f.fail
	}
	f.batchN++
	f.rows = append(f.rows, rows...)
	return nil
}

// demandTestHarness composes a queue with the injected readiness + demand
// seams over the remote-slot registry.
func demandTestHarness(t *testing.T, profiles ProfileReadiness, feed ProfileDemandFeed) *Queue {
	t.Helper()
	reg := profileDemandRegistry(t)
	store := newTempStore(t, "harnesspd")
	q := newFromStore(reg, store, Options{
		Clock:    NewFakeClock(time.Unix(1_730_000_000, 0)),
		Profiles: profiles, ProfileDemand: feed,
	})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// fakeDemandProfiles is the fake ProfileReadiness seam (self-contained): the
// test controls exactly which registered profile is "loaded" ("" =
// none/unknown).
type fakeDemandProfiles struct{ loaded string }

func (f *fakeDemandProfiles) LoadedProfile(Job) string   { return f.loaded }
func (f *fakeDemandProfiles) EntryProfile(string) string { return f.loaded }

// demandJobStatus reads a job's durable status (self-contained: never depends
// on another suite's helpers, which concurrent packets move around).
func demandJobStatus(t *testing.T, q *Queue, id string) Status {
	t.Helper()
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return j.Status
}

// demandRecorder is a minimal recording CardAdmit seam (self-contained).
type demandRecorder struct {
	offers []wire.Dispatched
}

func (r *demandRecorder) Offer(d wire.Dispatched) OfferOutcome {
	r.offers = append(r.offers, d)
	return OfferAccepted
}

func (r *demandRecorder) Cancel(jobID string) error { return nil }

// admitNamedOn admits a uid-less (starts queued) named-model job on a persona.
func admitNamedOn(t *testing.T, q *Queue, subject, persona, model string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: persona, Priority: &v,
		Purpose: "chat.interactive", NamedModel: model,
		NativeSession: fixtureIdentity(q, persona)})
	if r.Error != nil {
		t.Fatalf("admit named %s (%q): %v", subject, model, r.Error)
	}
	return r.Job.JobID
}

// TestProfileDemandPublishedForHoldDemand: a waiting named-model job whose
// exact profile is not loaded on a registered remote slot's entry publishes
// ONE demand row (profile + entry + source + priority fact + freshness), and
// publishing changes nothing about the job: it stays queued and held (demand
// is data, never authority or routing).
func TestProfileDemandPublishedForHoldDemand(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	j := admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)

	if len(feed.rows) != 1 {
		t.Fatalf("published %d rows, want exactly 1 demand row: %+v", len(feed.rows), feed.rows)
	}
	r := feed.rows[0]
	if r.Entry != remoteRb || r.Profile == nil || *r.Profile != "model-small" {
		t.Fatalf("row = (%q, %v), want (%q, model-small)", r.Entry, r.Profile, remoteRb)
	}
	if r.Source != wire.ProfileDemandSourceQueue {
		t.Fatalf("source = %q, want %q", r.Source, wire.ProfileDemandSourceQueue)
	}
	if !r.DemandOnly || r.DemandID == "" || r.At != 1_730_000_000 {
		t.Fatalf("row marker/id/freshness = (%v, %q, %v), want (true, non-empty, 1730000000)", r.DemandOnly, r.DemandID, r.At)
	}
	if r.Priority != 3 {
		t.Fatalf("priority fact = %d, want the admitted 3 (INV-queue-4: carried unchanged)", r.Priority)
	}
	// Demand mints no authority: the job is still queued (held), never
	// dispatched-then-failed at preflight.
	if s := demandJobStatus(t, q, j); s != StatusQueued {
		t.Fatalf("status after publication = %v, want queued (the hold is untouched)", s)
	}
}

// TestProfileDemandReleasedWhenDemandEnds: the row's life is the job's wait —
// when the job leaves the queue its demand is released (profile null) naming
// the exact demand_id of the row it ends. No demand history survives.
func TestProfileDemandReleasedWhenDemandEnds(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	j := admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)
	wantID := feed.rows[0].DemandID

	if _, err := q.Cancel(j); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if len(feed.rows) != 2 {
		t.Fatalf("published %d rows, want 2 (demand + release): %+v", len(feed.rows), feed.rows)
	}
	rel := feed.rows[1]
	if rel.Profile != nil {
		t.Fatalf("release row carries profile %v, want the explicit null release", *rel.Profile)
	}
	if rel.DemandID != wantID || rel.Entry != remoteRb || rel.Source != wire.ProfileDemandSourceQueue {
		t.Fatalf("release = (%q, %q, %q), want the released demand's (%q, %q, %q)",
			rel.DemandID, rel.Entry, rel.Source, wantID, remoteRb, wire.ProfileDemandSourceQueue)
	}
	if rel.DemandOnly != true {
		t.Fatal("the release is demand data too (wake-class marker stays const true)")
	}
}

// TestProfileDemandNotForLocalEntries: named-model demand on a LOCAL card
// entry publishes nothing — local entries switch no profile, and the queue
// never interprets entry names (the registry lookup is the only test).
func TestProfileDemandNotForLocalEntries(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	admitNamedOn(t, q, "service:a", "model-local", "model-coder", 3)

	if len(feed.rows) != 0 {
		t.Fatalf("published %v, want nothing for a local entry", feed.rows)
	}
}

// TestProfileDemandOnlyForRegisteredProfiles: the demand is for a registered
// remote PROFILE of the targeted entry (registry membership, never a name
// interpretation) — a hold demand naming an unregistered name publishes
// nothing (contrast: the registered name publishes).
func TestProfileDemandOnlyForRegisteredProfiles(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	// Negative: an unregistered name (even one the readiness seam knows) is
	// not this feed's demand — the hold stays the job's own correctness wait.
	admitNamedOn(t, q, "service:a", "rbq.device-b", "unregistered-name", 3)
	if len(feed.rows) != 0 {
		t.Fatalf("published %v for an unregistered name, want nothing", feed.rows)
	}

	// Positive: the registered profile publishes.
	admitNamedOn(t, q, "service:b", "rbq.device-b", "model-small", 3)
	if len(feed.rows) != 1 {
		t.Fatalf("published %d rows for the registered name, want 1: %+v", len(feed.rows), feed.rows)
	}
}

// TestProfileDemandOnlyWhileHeld: the feed is named-model HOLD demand — a job
// that names no model, or whose exact named profile is already loaded,
// publishes nothing (contrast: the same job with the profile not loaded
// publishes).
func TestProfileDemandOnlyWhileHeld(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: "model-small"}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	// Loaded exactly: no hold, no demand.
	admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)
	// Names no model: no demand.
	v := 3
	if r := q.Admit(AdmitInput{Subject: "service:b", Persona: "rbq.device-b", Priority: &v,
		Purpose: "chat.interactive"}); r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	if len(feed.rows) != 0 {
		t.Fatalf("published %v, want nothing for satisfied/absent demand", feed.rows)
	}

	// Contrast: the named profile NOT loaded -> the demand publishes.
	prof.loaded = ""
	admitNamedOn(t, q, "service:c", "rbq.device-b", "model-small", 3)
	if len(feed.rows) != 1 {
		t.Fatalf("published %d rows after the contrast, want 1: %+v", len(feed.rows), feed.rows)
	}
}

// TestProfileDemandPublishedForPinDemand (INV-config-12 `card@model`,
// 2026-12-09): a `current` persona (names no model) pinned to a remote slot's
// registered profile publishes the SAME switch demand a named job does when
// the pin is not loaded — this is what lets the queue switch a remote slot's
// profile by itself (the work/review lanes). The demand mints no hold and no
// authority: the job stays queued.
func TestProfileDemandPublishedForPinDemand(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: "other-profile"} // model-small NOT loaded
	feed := &fakeProfileFeed{}
	q := pinDemandHarness(t, prof, feed)

	j := admitCurrentOn(t, q, "service:a", "rbpin.device-b", 3)

	if len(feed.rows) != 1 {
		t.Fatalf("published %d rows, want exactly 1 pin-demand row: %+v", len(feed.rows), feed.rows)
	}
	r := feed.rows[0]
	if r.Entry != remoteRb || r.Profile == nil || *r.Profile != "model-small" {
		t.Fatalf("row = (%q, %v), want (%q, model-small)", r.Entry, r.Profile, remoteRb)
	}
	if r.Source != wire.ProfileDemandSourceQueue {
		t.Fatalf("source = %q, want %q", r.Source, wire.ProfileDemandSourceQueue)
	}
	if !r.DemandOnly || r.DemandID == "" || r.Priority != 3 {
		t.Fatalf("row marker/id/priority = (%v, %q, %d), want (true, non-empty, 3)", r.DemandOnly, r.DemandID, r.Priority)
	}
	// Demand mints no authority: the job is still queued, never dispatched.
	if s := demandJobStatus(t, q, j); s != StatusQueued {
		t.Fatalf("status after publication = %v, want queued", s)
	}
}

// TestProfileDemandPinLoadedPublishesNothing: the pin demand is released the
// moment the pinned profile is loaded — the job runs, no demand stands. The
// contrast: a different profile loaded still demands the pin.
func TestProfileDemandPinLoadedPublishesNothing(t *testing.T) {
	// Pinned profile loaded: no demand.
	prof := &fakeDemandProfiles{loaded: "model-small"}
	feed := &fakeProfileFeed{}
	q := pinDemandHarness(t, prof, feed)
	admitCurrentOn(t, q, "service:a", "rbpin.device-b", 3)
	if len(feed.rows) != 0 {
		t.Fatalf("published %v for a loaded pin, want nothing", feed.rows)
	}

	// A different profile loaded: the pin is still demanded.
	prof.loaded = "other-profile"
	feed2 := &fakeProfileFeed{}
	q2 := pinDemandHarness(t, prof, feed2)
	admitCurrentOn(t, q2, "service:b", "rbpin.device-b", 3)
	if len(feed2.rows) != 1 {
		t.Fatalf("published %d rows for an unloaded pin, want 1: %+v", len(feed2.rows), feed2.rows)
	}
}

// TestProfileDemandNotForBareOrNonProfilePin: a `current` persona on a BARE
// entry (no pin) publishes nothing — it runs whatever the entry holds
// (ModelCurrent); and a pin naming a registered model that is NOT a profile of
// the entry publishes nothing (the registry-membership test, never a name
// interpretation).
func TestProfileDemandNotForBareOrNonProfilePin(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: "other-profile"}
	feed := &fakeProfileFeed{}
	q := pinDemandHarness(t, prof, feed)

	// Bare entry: no pin, no demand.
	admitCurrentOn(t, q, "service:a", "rbbare.device-b", 3)
	// Pin to a registered model that is not a profile of the entry: no demand.
	admitCurrentOn(t, q, "service:b", "rbnotprofile.device-b", 3)

	if len(feed.rows) != 0 {
		t.Fatalf("published %v for a bare/non-profile pin, want nothing", feed.rows)
	}
}

// TestProfileDemandPriorityOrderedAndDeduped: the demand identity is the
// (entry, profile) PAIR, not the job — three jobs demanding one pair are one
// standing row (re-published under the same demand_id only when the pair's
// head priority fact sharpens, never as per-job noise). Band 1 is the
// strongest (docs/an internal design note): a lower band number sharpens the head.
func TestProfileDemandPriorityOrderedAndDeduped(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)
	if len(feed.rows) != 1 || feed.rows[0].Priority != 3 {
		t.Fatalf("first demand = %+v, want one model-small@3 row", feed.rows)
	}
	firstID := feed.rows[0].DemandID

	// A P2 arrival sharpens the pair's head: the same row (same demand_id)
	// re-publishes with the fresh priority fact.
	admitNamedOn(t, q, "service:b", "rbq.device-b", "model-small", 2)
	if len(feed.rows) != 2 {
		t.Fatalf("head sharpening published %d rows, want 1 re-publish: %+v", len(feed.rows), feed.rows)
	}
	if feed.rows[1].DemandID != firstID || feed.rows[1].Priority != 2 {
		t.Fatalf("re-published row = (%q, P%d), want the same id %q at P2", feed.rows[1].DemandID, feed.rows[1].Priority, firstID)
	}

	// A weaker-band (P4) job for the same pair changes no fact: nothing
	// re-publishes (three jobs, one standing identity).
	admitNamedOn(t, q, "service:c", "rbq.device-b", "model-small", 4)
	if len(feed.rows) != 2 {
		t.Fatalf("a no-op head change published %+v, want nothing", feed.rows[2:])
	}
}

// TestProfileDemandBatchIsPriorityOrdered: one batch carrying several new
// pairs is ordered by the admitted priority, band 1 first (the queue publishes
// its demand priority-ordered; the priority fact rides each row). The P5 pair
// is admitted FIRST, in the same second, so neither the wait nor the admission
// sequence can put the P2 pair at the head — only its band does.
func TestProfileDemandBatchIsPriorityOrdered(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{fail: errors.New("stream down")}
	q := demandTestHarness(t, prof, feed)

	admitNamedOn(t, q, "service:b", "rbq.device-b", "beta-profile", 5)
	admitNamedOn(t, q, "service:a", "rbq.device-b", "alpha-profile", 2)
	if len(feed.rows) != 0 {
		t.Fatalf("a failing feed recorded %v, want nothing", feed.rows)
	}

	feed.fail = nil
	v := 3
	if r := q.Admit(AdmitInput{Subject: "service:c", Persona: "rbq.device-b", Priority: &v,
		Purpose: "chat.interactive"}); r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	if len(feed.rows) != 2 {
		t.Fatalf("recovered batch has %d rows, want both standing demands: %+v", len(feed.rows), feed.rows)
	}
	if feed.rows[0].Profile == nil || *feed.rows[0].Profile != "alpha-profile" || feed.rows[0].Priority != 2 {
		t.Fatalf("batch head = %+v, want alpha-profile@2 (band 1 first publication)", feed.rows[0])
	}
	if feed.rows[1].Profile == nil || *feed.rows[1].Profile != "beta-profile" || feed.rows[1].Priority != 5 {
		t.Fatalf("batch second = %+v, want beta-profile@5", feed.rows[1])
	}
}

// TestSelectProfilePublishesOperatorDemand: the operator's explicit selection
// rides the same event (source operator-selection) and follows explicit
// selection semantics — one selection per entry, replaced on re-selection,
// released on clear; an unregistered entry is refused by name and publishes
// nothing.
func TestSelectProfilePublishesOperatorDemand(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{}
	q := demandTestHarness(t, prof, feed)

	if err := q.SelectProfile(remoteRb, "model-small"); err != nil {
		t.Fatalf("SelectProfile: %v", err)
	}
	if len(feed.rows) != 1 {
		t.Fatalf("published %d rows, want 1 operator demand: %+v", len(feed.rows), feed.rows)
	}
	r := feed.rows[0]
	if r.Source != wire.ProfileDemandSourceOperator || r.Profile == nil || *r.Profile != "model-small" {
		t.Fatalf("operator row = (%q, %v), want (operator-selection, model-small)", r.Source, r.Profile)
	}
	if r.Priority != 0 {
		t.Fatalf("operator row carries priority fact %d, want none (an explicit selection has no job priority)", r.Priority)
	}

	// Re-selection releases the old row and demands the new one.
	if err := q.SelectProfile(remoteRb, "other-profile"); err != nil {
		t.Fatalf("SelectProfile: %v", err)
	}
	if len(feed.rows) != 3 {
		t.Fatalf("published %d rows, want 3 (demand, release, demand): %+v", len(feed.rows), feed.rows)
	}
	if feed.rows[1].Profile != nil || feed.rows[1].DemandID != r.DemandID {
		t.Fatalf("re-selection release = %+v, want profile-null of %q", feed.rows[1], r.DemandID)
	}

	// Clear releases the standing selection; a second clear is a no-op.
	if err := q.SelectProfile(remoteRb, ""); err != nil {
		t.Fatalf("SelectProfile clear: %v", err)
	}
	if len(feed.rows) != 4 || feed.rows[3].Profile != nil {
		t.Fatalf("clear published %+v, want one more release row", feed.rows[3:])
	}
	if err := q.SelectProfile(remoteRb, ""); err != nil {
		t.Fatalf("SelectProfile clear: %v", err)
	}
	if len(feed.rows) != 4 {
		t.Fatalf("a second clear published %+v, want nothing (no demand to release)", feed.rows[4:])
	}

	// An unregistered entry, an unregistered profile, or an empty entry is
	// refused by name.
	if err := q.SelectProfile("remote-nope", "x"); err == nil {
		t.Error("SelectProfile on an unregistered entry must refuse by name")
	}
	if err := q.SelectProfile(remoteRb, "unregistered-name"); err == nil {
		t.Error("SelectProfile on an unregistered profile must refuse by name")
	}
	if err := q.SelectProfile("", "x"); err == nil {
		t.Error("SelectProfile without an entry must refuse")
	}
	if len(feed.rows) != 4 {
		t.Fatalf("refused selections published %+v, want nothing", feed.rows[4:])
	}
}

// TestProfileDemandFeedFailureRetriesNothingLost: a failed delivery records
// nothing — the next reconciliation re-emits the whole un-delivered delta
// (demands and releases alike) with the SAME demand_id, and an unreadable or
// unwired path never loses a standing row.
func TestProfileDemandFeedFailureRetriesNothingLost(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	feed := &fakeProfileFeed{fail: errors.New("stream down")}
	q := demandTestHarness(t, prof, feed)

	j := admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)
	if len(feed.rows) != 0 {
		t.Fatalf("a failing feed recorded %v, want nothing", feed.rows)
	}

	// Delivery recovers: the queued-set trigger re-emits the demand.
	feed.fail = nil
	admitNamedOn(t, q, "service:b", "rbq.device-b", "other-profile", 3)
	if len(feed.rows) != 2 {
		t.Fatalf("after recovery published %d rows, want both standing demands: %+v", len(feed.rows), feed.rows)
	}
	var smallID string
	for _, r := range feed.rows {
		if r.Profile != nil && *r.Profile == "model-small" {
			smallID = r.DemandID
		}
	}
	if smallID == "" {
		t.Fatalf("the retried model-small demand never re-emitted: %+v", feed.rows)
	}

	// A failed RELEASE records nothing either: the demand stays tracked and
	// the release re-emits with the same demand_id once delivery recovers.
	feed.fail = errors.New("stream down")
	if _, err := q.Cancel(j); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if len(feed.rows) != 2 {
		t.Fatalf("a failing feed recorded %v during release, want nothing", feed.rows[2:])
	}
	feed.fail = nil
	v := 3
	if r := q.Admit(AdmitInput{Subject: "service:c", Persona: "rbq.device-b", Priority: &v,
		Purpose: "chat.interactive"}); r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	if len(feed.rows) != 3 {
		t.Fatalf("retried release batch = %+v, want exactly one release row", feed.rows[2:])
	}
	release := feed.rows[2]
	if release.Profile != nil {
		t.Fatalf("retried release carries profile %v, want the explicit null release", *release.Profile)
	}
	if release.DemandID != smallID {
		t.Fatalf("retried release id = %q, want the standing demand's %q", release.DemandID, smallID)
	}
}

// TestProfileDemandUnwiredSeamFailsSafe: with no feed wired the queue is
// unchanged — the named-model hold still holds and nothing panics (the
// publisher is an injected seam, never a required dependency).
func TestProfileDemandUnwiredSeamFailsSafe(t *testing.T) {
	prof := &fakeDemandProfiles{loaded: ""}
	q := demandTestHarness(t, prof, nil)

	j := admitNamedOn(t, q, "service:a", "rbq.device-b", "model-small", 3)
	if s := demandJobStatus(t, q, j); s != StatusQueued {
		t.Fatalf("status = %v, want queued (the INV-queue-14 hold is independent of the feed)", s)
	}
	rec := &demandRecorder{}
	d, _, _ := q.Dispatch(rec)
	if d.JobID != "" || len(rec.offers) != 0 {
		t.Fatalf("dispatch = (%q, %d offers), want no offer while held", d.JobID, len(rec.offers))
	}
}

// TestProfileDemandPreempts (docs/QUEUE_PLAN.md A.2-11): a published demand
// row carries `preempt` when the demanding job's aged band on the entry is
// strictly stronger than the strongest aged band of the loaded runtime's
// queued work there, or when the demanding job is foreign there and due; not
// otherwise, and never when the loaded runtime has no queued work (the
// execution side's demand_preemption_seconds and idle grace decide).
func TestProfileDemandPreempts(t *testing.T) {
	t.Parallel()
	w3 := time.Duration(defaultBandWaits[2]) * time.Second
	for _, tc := range []struct {
		name       string
		demandBand int
		loadedWork int           // band of the loaded profile's queued job; 0 = none queued
		wait       time.Duration // how long both have waited at the reconcile
		want       bool
	}{
		{"a stronger band", 2, 3, 0, true},
		{"the same band inside its window", 3, 3, w3 - time.Second, false},
		{"a foreign job due at its window", 3, 3, w3, true},
		{"a weaker band", 4, 3, 0, false},
		{"the loaded profile has no queued work", 2, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prof := &fakeDemandProfiles{loaded: "other-profile"}
			feed := &fakeProfileFeed{}
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newFromStore(profileDemandRegistry(t), newTempStore(t, "pdpreempt"),
				Options{Clock: clk, Profiles: prof, ProfileDemand: feed})
			t.Cleanup(func() { _ = q.Close() })
			if tc.loadedWork > 0 {
				admitNamedOn(t, q, "service:loaded", "rbq.device-b", "other-profile", tc.loadedWork)
			}
			admitNamedOn(t, q, "service:demand", "rbq.device-b", "model-small", tc.demandBand)
			clk.Advance(tc.wait)
			q.Ordered() // a pass observes the entry's loaded profile
			if err := q.syncProfileDemand(); err != nil {
				t.Fatalf("syncProfileDemand: %v", err)
			}
			var last *wire.ProfileDemand
			for i := range feed.rows {
				if r := feed.rows[i]; r.Profile != nil && *r.Profile == "model-small" {
					last = &feed.rows[i]
				}
			}
			if last == nil {
				t.Fatalf("no demand row for model-small in %+v", feed.rows)
			}
			if last.Preempt != tc.want {
				t.Fatalf("preempt = %v, want %v (row %+v)", last.Preempt, tc.want, *last)
			}
		})
	}
}
