package gateway

// GET /api/gpu/status — the read-only GPU/lease status surface (the switch's
// idle-boundary source of truth, an internal design note §2(c); declared shape in
// docs/contracts/gateway.md Wire "GPU status read").
//
// The route was already DECLARED in the route table (authz.go routeLeaseStatus,
// GET /api/gpu/status) but had no GET response shape: it fell through to the
// lease ACTION decoder, so a status read could only ever answer with a lease
// decision envelope. This handler is its real body: a pure projection of live
// state — one read over the arbiter's open lease rows (arbiter.OpenLeases, the
// read-only status enumeration), its external claims (arbiter.ExternalClaims:
// what outside the queue holds or awaits a card, SE-11) and the reported
// profile truth (profiles.go's ReportedProfiles).
//
// Fail-closed discipline: a store read failure is a named error on the stable
// envelope (INV-gateway-7), never `{"leases": []}` — an empty set reads IDLE
// and a read failure must never read idle. The readers (mgctl's gate) fail
// closed on any body that is not exactly this shape
// (`not_idle:mg3:leases-unverified`).
//
// Honesty rules (the shape is data; nothing here decides anything):
//
//   - every lease row carries its live-owner proof per row (owner_proven,
//     INV-arbiter-1): an UNPROVEN owner is flagged, never hidden — an
//     unreaped row with an unverified owner is exactly the state where
//     idleness cannot be proven (arbiter/status.go's honesty rules);
//   - the profile block distinguishes "no report exists" (reported=false —
//     boot, departed peer, source not wired) from "the peer reported nothing
//     loaded" (reported=true, empty entries). Both read as nothing loaded;
//     only the first may name no per-model key. Warmth is never invented.

import (
	"net/http"
	"sort"
	"time"

	"github.com/nextark/mg3-core/core/control/arbiter"
)

// GpuStatusResponse is GET /api/gpu/status's pinned response shape
// (docs/contracts/gateway.md "GPU status read"). `leases`, `external_claims`
// and `profiles` are always present: `leases` is the arbiter's open lease set
// (empty exactly when no lease row is held), `external_claims` every external
// requester holding or waiting for a card (SE-11), `profiles` the reported
// profile truth.
type GpuStatusResponse struct {
	OK             bool                     `json:"ok"`
	Leases         []GpuStatusLease         `json:"leases"`
	ExternalClaims []GpuStatusExternalClaim `json:"external_claims"`
	// HostRefusedClaims is every managed claim standing refused on the host
	// lock or the host RAM fit (CORE-R2-b, 2026-11-17): a polite background
	// consumer of host RAM yields to it.
	HostRefusedClaims []GpuStatusHostRefusedClaim `json:"host_refused_claims"`
	Profiles          GpuStatusProfiles           `json:"profiles"`
}

// GpuStatusHostRefusedClaim is one managed claim the host lock refuses
// (arbiter.HostRefusedClaims): its card and unit, its recorded priority, the
// kind of the fact that refuses it (`why`, the managed_claim line's why kind:
// host_ram_fit, external_lease_live, excluded_card=…) and how long it has
// stood (`since`, the claim's arrival in Unix seconds; `stood_secs` from it).
type GpuStatusHostRefusedClaim struct {
	Card      string  `json:"card"`
	Unit      string  `json:"unit"`
	Priority  int     `json:"priority"`
	Why       string  `json:"why"`
	Since     float64 `json:"since"`
	StoodSecs float64 `json:"stood_secs"`
}

// GpuStatusExternalClaim is one external (unit-less) requester's claim on a
// card, from the arbiter's own rows (arbiter.ExternalClaims): `state` is
// "holding" (it holds the card's lease — also listed under `leases`) or
// "waiting" (a standing claim that holds no lease yet). `since` is the
// arbiter's own anchor in Unix seconds — a holder's first take of the card, a
// waiter's original arrival; neither moves on a renewal or a refresh.
type GpuStatusExternalClaim struct {
	Card     string  `json:"card"`
	Holder   string  `json:"holder"`
	State    string  `json:"state"`
	Priority int     `json:"priority"`
	Since    float64 `json:"since"`
}

// GpuStatusLease is one open lease entry — the closed entry key set of the
// pinned shape: the lease identity keys, the recorded admitted priority
// (unchanged, INV-queue-4), the in-flight job the lease backs ("" when none)
// and the live-owner proof. `owner_proven` is false exactly when the row's
// recorded owner identity (PID + start-ticks) did NOT verify live this cycle —
// "unproven", never "dead" and never hidden.
type GpuStatusLease struct {
	LeaseID     string `json:"lease_id"`
	Card        string `json:"card"`
	Role        string `json:"role"`
	Priority    int    `json:"priority"`
	ActiveJobID string `json:"active_job_id"`
	OwnerProven bool   `json:"owner_proven"`
	// Phase is "active" (the lease backs a running job) or "parked" (the
	// holder's warm park: the job named by active_job_id has ENDED and the
	// card is held for the idle hold). IdleSecs is the park's age, 0 while
	// active. Added 2026-11-02 so a parked lease is never read as a stuck one.
	Phase    string  `json:"phase"`
	IdleSecs float64 `json:"idle_secs"`
}

// GpuStatusProfiles is the reported profile truth per chain entry plus the
// warmth of the model keys the personas need (check (b)'s per-model naming
// source, an internal design note §2(b)).
type GpuStatusProfiles struct {
	// Reported is false when no positively-verified report exists at all
	// (boot, departed peer, source not wired): consumers must not read Ready
	// or Entries as measurements in that state.
	Reported bool `json:"reported"`
	// Ready is the reporting execution plane's own readiness
	// (wire.ProfileState.Ready — the same signal the deep healthz exposes).
	Ready bool `json:"ready"`
	// Entries is the reported profile set per chain entry: only positively-
	// reported entries appear (an unloaded entry is omitted, never an empty
	// value — the profile.state omission rule). Sorted by entry id.
	Entries []GpuStatusEntry `json:"entries"`
	// Models names the model keys the registered personas need and whether
	// each is RESIDENT (positively reported loaded on at least one chain
	// entry). Sorted by model key. See neededModelKeys for the derivation.
	Models []GpuStatusModel `json:"models"`
}

// GpuStatusEntry is one chain entry's positively-reported loaded profile.
type GpuStatusEntry struct {
	Entry   string `json:"entry"`
	Profile string `json:"profile"`
}

// GpuStatusModel is one needed model key's warmth.
type GpuStatusModel struct {
	ModelKey string `json:"model_key"`
	Resident bool   `json:"resident"`
}

// handleGPUStatus serves the pinned read. It answers the GET request; no body
// is read, and the arbiter remains the sole owner of what "open" means
// (arbiter.OpenLeases) while the reported profile truth stays the execution
// plane's (profiles.go).
func (s *Server) handleGPUStatus(w http.ResponseWriter, r *http.Request) {
	leases, err := s.arb.OpenLeases()
	var claims []arbiter.ExternalClaim
	if err == nil {
		claims, err = s.arb.ExternalClaims()
	}
	var refused []arbiter.HostRefusedClaim
	if err == nil {
		refused, err = s.arb.HostRefusedClaims()
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "status_unreported",
			"arbiter_state_unreadable",
			"the arbiter's lease state is unreadable; the status read reports nothing rather than a fabricated idle")
		return
	}
	writeJSON(w, http.StatusOK, s.projectGpuStatus(leases, claims, refused))
}

// projectGpuStatus maps the arbiter's engine view and the reported profile
// truth onto the pinned wire form (the gateway owns the wire form; it never
// re-decides the lease set or invents profile state).
func (s *Server) projectGpuStatus(leases []arbiter.OpenLease, claims []arbiter.ExternalClaim, refused []arbiter.HostRefusedClaim) GpuStatusResponse {
	out := GpuStatusResponse{
		OK:                true,
		Leases:            make([]GpuStatusLease, 0, len(leases)),
		ExternalClaims:    make([]GpuStatusExternalClaim, 0, len(claims)),
		HostRefusedClaims: make([]GpuStatusHostRefusedClaim, 0, len(refused)),
		Profiles:          s.projectProfiles(),
	}
	for _, c := range claims {
		out.ExternalClaims = append(out.ExternalClaims, GpuStatusExternalClaim{
			Card: c.Card, Holder: c.Holder, State: c.State, Priority: c.Priority,
			Since: float64(c.Since.UnixNano()) / float64(time.Second),
		})
	}
	now := s.clock.Now()
	for _, c := range refused {
		stood := now.Sub(c.Since).Seconds()
		if stood < 0 {
			stood = 0
		}
		out.HostRefusedClaims = append(out.HostRefusedClaims, GpuStatusHostRefusedClaim{
			Card: c.Card, Unit: c.Unit, Priority: c.Priority, Why: c.Why,
			Since: float64(c.Since.UnixNano()) / float64(time.Second), StoodSecs: stood,
		})
	}
	for _, l := range leases {
		phase, idle := "active", 0.0
		if !l.IdleSince.IsZero() {
			phase, idle = "parked", now.Sub(l.IdleSince).Seconds()
			if idle < 0 {
				idle = 0
			}
		}
		out.Leases = append(out.Leases, GpuStatusLease{
			LeaseID:     l.LeaseID,
			Card:        l.Card,
			Role:        l.Role,
			Priority:    l.Priority,
			ActiveJobID: l.ActiveJobID,
			OwnerProven: l.OwnerProven,
			Phase:       phase,
			IdleSecs:    idle,
		})
	}
	return out
}

// projectProfiles projects the reported profile truth (the production source
// is the stream-fed ReportedProfiles, wired through SetProfiles; an unwired
// source reports "no report" and never invents warmth).
func (s *Server) projectProfiles() GpuStatusProfiles {
	out := GpuStatusProfiles{
		Entries: []GpuStatusEntry{},
		Models:  []GpuStatusModel{},
	}
	var loaded map[string]string
	if s.profiles != nil {
		snap := s.profiles.Snapshot()
		out.Reported, out.Ready, loaded = snap.Reported, snap.Ready, snap.Loaded
	}
	entries := make([]string, 0, len(loaded))
	for entry := range loaded {
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	for _, entry := range entries {
		out.Entries = append(out.Entries, GpuStatusEntry{Entry: entry, Profile: loaded[entry]})
	}
	for _, key := range s.neededModelKeys() {
		resident := false
		for _, profile := range loaded {
			if profile == key {
				resident = true
				break
			}
		}
		out.Models = append(out.Models, GpuStatusModel{ModelKey: key, Resident: resident})
	}
	return out
}

// neededModelKeys is the derived set of model keys "the personas need"
// (an internal design note §2(b)): every model binding of every registered persona
// (Persona.Model, INV-config-10 — required and never defaulted). The persona
// walk is complete for demand: the wire selector names a persona directly
// (operator ruling 2026-10-28 — no subjects), so every registered persona can
// run a job and needs its model. The set is sorted and duplicate-free (two
// personas may bind one model key).
func (s *Server) neededModelKeys() []string {
	seen := map[string]bool{}
	for _, name := range s.reg.PersonaNames() {
		per, ok := s.reg.Persona(name)
		if !ok {
			continue
		}
		if key := per.Model(); key != "" {
			seen[key] = true
		}
	}
	out := make([]string, 0, len(seen))
	for key := range seen {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// SetProfiles wires the reported-profile-truth source this surface projects.
// It is optional at construction: an unwired source is honestly reported as
// "no report" (never invented warmth). The production composition wires the
// stream-fed ReportedProfiles here.
func (s *Server) SetProfiles(p ProfileSnapshotter) { s.profiles = p }
