package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
)

// RemoteSlot is the slot.ExecutionClient for a remote slot (INV-execution-9):
// a frozen remote endpoint from the config registry (config.Slot, INV-config-8
// — the host/port form or the full-URL http(s) form) with no local GPU lease
// and no local VRAM. It never names a model in code — its identities are the
// registry's slot entry and the slot's configured probe identity: for a
// PROFILED slot the loaded profile's `model` (the served artifact path,
// probe.go's ProfileIdentity — `advertised` is rejected alongside `profiles`
// at decode, one probe-identity source per slot), for a profile-free slot the
// advertised id (`advertised`, the exact name the endpoint's /v1/models must
// serve — identity-defaulting to `model` when the entry names none; the
// runtime binding key stays `model`, INV-config-8).
//
// Readiness is the positive endpoint probe (reachable AND verified AND serving
// the advertised id — never "started", INV-execution-9). The probe URL is
// derived from the slot's DECLARED ENDPOINT (both endpoint forms): its scheme
// and authority plus the /v1/models route — so a full-URL https slot probes
// https://host/…/v1/models, never the host/port reconstruction (whose readers
// read not-set for that form, INV-config-8).
// Complete runs the generation against the endpoint's chat-completions route
// (the real OpenAI/llama-server shape) and extracts its telemetry (the remote
// producer observes no residency, so the record reports
// ResidencyUnobserved). Release is the no-op drain (a remote slot has no local
// VRAM to drain): the proof is positive; with the slot's `drain: "probe"`
// policy a post-drain endpoint probe must additionally verify before the
// proof reads positive (INV-config-8's drain discipline).
type RemoteSlot struct {
	entry    string
	slot     *config.Slot
	probe    Probe
	probeURL string
	client   *http.Client
}

// NewRemoteSlot builds the remote-slot client for one registry slot entry.
// entry is the chain-entry id the queue targets (`remote-<name>`). The probe
// URL is derived from the slot's declared endpoint form (ProbeURL). The probe
// names the slot's own runtime key so a remote credential refusal is the named
// class for the right key (auth.go); a remote slot carries no key file and the
// probe sends no credentials (unchanged).
func NewRemoteSlot(entry string, s *config.Slot) *RemoteSlot {
	probeURL := modelsProbeURL(s.Endpoint())
	r := &RemoteSlot{
		entry:    entry,
		slot:     s,
		probeURL: probeURL,
		client: &http.Client{
			Timeout: 0, // the run's own ctx bounds the call (the actor's shutdown)
		},
	}
	r.probe = &HTTPProbe{ModelsURL: probeURL, ModelKey: r.Key()}
	return r
}

// ProbeURL is the /v1/models readiness-probe URL this slot probes
// (INV-execution-9): the declared endpoint's scheme and authority plus the
// /v1/models route — one derivation for both INV-config-8 endpoint forms (the
// host/port form's http://host:port and a full-URL form's http(s) origin, the
// paygo shape: https://…/v1/models). An endpoint that yields no absolute URL
// reports "" and readiness then fails closed — a probe URL is never guessed.
func (r *RemoteSlot) ProbeURL() string { return r.probeURL }

// modelsProbeURL derives the model-list probe URL from the slot's declared
// chat-completions endpoint (INV-config-8): scheme + authority (host with its
// explicit port, or the scheme default when the URL names none) plus
// /v1/models. The config reader validates the endpoint is an absolute http(s)
// URL (INV-config-8); anything else yields "" (fail closed, never a guessed
// URL).
func modelsProbeURL(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/v1/models"
}

// Key is the runtime key this remote slot serves: the slot's runtime binding
// key (INV-config-8 `model` — the chain entry's declared registered runtime
// the actor's chain-entry clause admits on; the probe identity is the separate
// `advertised` id). When config names none the client reports the slot's own
// entry id: no persona binding can equal that, so an un-targeted offer answers
// busy and a chain-targeted offer is refused (the missing runtime binding
// stays visible — it is never invented).
func (r *RemoteSlot) Key() string {
	if m := r.slot.Model(); m != "" {
		return m
	}
	return r.entry
}

// Card reports no local card (a remote slot holds no local GPU lease,
// INV-execution-9).
func (r *RemoteSlot) Card() string { return "" }

// Readiness positively verifies the remote endpoint (INV-execution-9 /
// INV-config-8's documented probe identity): a live, verified backend serving
// the slot's probe identity — for a PROFILED slot the loaded profile's
// `model` (the served artifact path; any registered profile positively served
// passes — WHICH profile may serve a job is the admission's served-identity
// clause over ObserveIdentity, probe.go's ProfileIdentity/ReadySlot), for a
// profile-free slot the advertised probe id (Slot.Advertised()). Never
// "started".
func (r *RemoteSlot) Readiness(ctx context.Context) bool {
	res, err := r.probe.Probe(ctx)
	return err == nil && res.ReadySlot(r.slot)
}

// ServesIdentity reports whether name is an identity this slot can serve
// (slot.ServedIdentity): a profiled slot's registered profile names, a
// profile-free slot's runtime binding key — the one runtime it declares.
func (r *RemoteSlot) ServesIdentity(name string) bool {
	if profiles := r.slot.Profiles(); len(profiles) > 0 {
		_, ok := profiles[name]
		return ok
	}
	return name == r.Key()
}

// ObserveIdentity is the slot's typed readiness observation together with the
// identity serving now (slot.ServedIdentity, CORE_REQUESTS 2026-11-24 R4/R5):
// for a PROFILED slot the registered profile NAME whose pinned model the
// endpoint positively serves (the one shared matcher, ProfileIdentity — the
// plane's profile tracker reads the same), "" when the observation shows
// none; for a profile-free slot its declared runtime key, the one runtime it
// serves (readiness alone is the observation, as before).
func (r *RemoteSlot) ObserveIdentity(ctx context.Context) (slot.ReadinessState, string) {
	res, err := r.probe.Probe(ctx)
	state := ObservationOf(err == nil && res.ReadySlot(r.slot), err)
	pins := ProfilePins(r.slot)
	if len(pins) == 0 {
		return state, r.Key()
	}
	if state != slot.ReadinessReady {
		return state, ""
	}
	return state, ProfileIdentity(res.Models, pins)
}

// Complete runs one admitted generation against the remote endpoint (the
// frozen route the registry validated). A transport failure or a non-200
// answer is a failed run (ClientResult.Err): the actor's boundary maps it to
// job.error (INV-execution-5). It never invents a result.
func (r *RemoteSlot) Complete(ctx context.Context, jobID string, payload json.RawMessage, entry string) (slot.ClientResult, error) {
	started := time.Now()
	url := r.slot.Endpoint()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return slot.ClientResult{}, fmt.Errorf("lifecycle: remote completion request for %s: %w", jobID, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return slot.ClientResult{}, fmt.Errorf("lifecycle: remote completion of %s at %s: %w", jobID, url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCompletionBytes))
	if err != nil {
		return slot.ClientResult{}, fmt.Errorf("lifecycle: remote completion body of %s: %w", jobID, err)
	}
	if resp.StatusCode != http.StatusOK {
		// INV-execution-15: decoded and classified at the decode owner (the
		// local backend's Complete shares the same rule) — a hard capacity
		// refusal is the typed `context_length_exceeded` failure; anything
		// else is the transient safe fallback.
		return slot.ClientResult{}, fmt.Errorf("lifecycle: remote completion of %s: %w",
			jobID, DecodeBackendFailure(resp.StatusCode, body))
	}
	res := slot.ParseCompletion(body)
	// INV-execution-13: the telemetry join key is the dispatched chain-entry
	// id (never the raw endpoint identity); a remote producer observes no
	// residency and no load cost. The model is the identity admission
	// observed serving (RunIdentity.Runtime, R4), never the declared anchor;
	// a run carrying none (the external Complete path) reads the slot's key.
	model := slot.RunIdentityFrom(ctx).Runtime
	if model == "" {
		model = r.Key()
	}
	res.Timings = ExtractTimings(body, GenerationFacts{
		Model:      model,
		Card:       entry,
		StartedAt:  float64(started.UnixNano()) / float64(time.Second),
		FinishedAt: float64(time.Now().UnixNano()) / float64(time.Second),
		Residency:  ResidencyUnobserved,
	})
	return res, nil
}

// Release is the remote slot's drain (INV-execution-9): no local VRAM and no
// child to reap, so the ordinary drain is a proven no-op. The registry's
// `drain: "probe"` policy additionally requires a post-drain endpoint probe
// (INV-config-8): the proof then reports the endpoint verified, and an
// unverifiable endpoint keeps the job boundary open (fail closed).
func (r *RemoteSlot) Release() (slot.DrainProof, error) {
	if r.slot.Drain() != "probe" {
		return slot.DrainProof{Proven: true}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), remoteDrainProbeTimeout)
	defer cancel()
	if !r.Readiness(ctx) {
		return slot.DrainProof{}, refuse(CodeGateNotPositive,
			"post-drain probe of remote slot %s not verified (drain: probe)", r.entry)
	}
	return slot.DrainProof{Proven: true}, nil
}

// remoteDrainProbeTimeout bounds the `drain: "probe"` post-drain endpoint
// probe (a hung endpoint must not stall the job boundary forever).
const remoteDrainProbeTimeout = 5 * time.Second

// compile-time checks: the remote slot is the slot actor's client, and its
// served identity is observed (the served-identity clause).
var (
	_ slot.ExecutionClient = (*RemoteSlot)(nil)
	_ slot.ServedIdentity  = (*RemoteSlot)(nil)
)
