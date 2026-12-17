package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"

	"github.com/nextark/mg3-core/core/config"
)

// ProbeResult is one endpoint probe outcome (INV-execution-9). Reachable
// separates "the controller cannot reach at all" (transport failure) from
// "reachable but not the expected live backend" (INV-execution-10's cold-start
// distinction depends on it); Verified is the positive half of readiness —
// the endpoint presented a readable model list (a live, verified backend).
type ProbeResult struct {
	// Reachable: the endpoint answered an HTTP response at all. False means
	// the controller cannot reach it (connection refused, DNS, timeout).
	Reachable bool
	// Verified: the endpoint served a readable /v1/models list (a live,
	// verified backend — never merely "started" or merely reachable).
	Verified bool
	// Models are the advertised model names the endpoint served. Empty when
	// the endpoint presented no readable model list.
	Models []string
}

// Ready reports positive readiness (INV-execution-9): a live, verified
// backend at the endpoint — reachable AND verified AND serving the advertised
// model when the config entry names one (absent = any live, verified backend
// passes, INV-config-8). "started" is never readiness.
func (r ProbeResult) Ready(advertised string) bool {
	if !r.Reachable || !r.Verified {
		return false
	}
	if advertised == "" {
		return true
	}
	return slices.Contains(r.Models, advertised)
}

// ProfilePins renders one slot's registered profile NAME -> MODEL pins (the
// profiled slot's probe-identity vocabulary — INV-config-8: for a slot that
// declares `profiles` the probe identity is the loaded profile's Model(), the
// served artifact path; `advertised` is rejected alongside `profiles` at
// decode, so it never serves a profiled slot).
func ProfilePins(s *config.Slot) map[string]string {
	pins := map[string]string{}
	if s == nil {
		return pins
	}
	for name, p := range s.Profiles() {
		if p != nil {
			pins[name] = p.Model()
		}
	}
	return pins
}

// ProfileIdentity matches a served /v1/models list against the registered
// profile NAME -> MODEL pins and returns the matched profile NAME ("" when the
// endpoint serves no registered profile's pinned model). The lowest name wins
// deterministically when a registry pins one model twice (registration
// aliasing is a registry concern, not an observation). ONE matcher for every
// probe-identity consumer (ReadySlot and the plane's profile tracker) — the
// two can never drift.
func ProfileIdentity(models []string, pins map[string]string) string {
	names := make([]string, 0, len(pins))
	for name := range pins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if slices.Contains(models, pins[name]) {
			return name
		}
	}
	return ""
}

// ReadySlot reports positive readiness of a registry remote slot (INV-
// execution-9 / INV-config-8's documented probe identity). For a PROFILED
// slot the identity is the loaded profile's `model` — the served ARTIFACT
// PATH the endpoint's /v1/models serves — so the slot is ready iff the served
// list positively matches ANY registered profile's pinned model (WHICH
// profile may serve a job is the admission's served-identity clause over
// RemoteSlot.ObserveIdentity, INV-execution-8; the job-level wait is the
// queue's named-model hold, INV-queue-14). For a
// profile-free slot the identity is Slot.Advertised() (the exact /v1/models
// id, falling back to the runtime binding key only through the documented
// identity default): the probe never demands the binding key in place of the
// advertised id.
func (r ProbeResult) ReadySlot(s *config.Slot) bool {
	if !r.Reachable || !r.Verified {
		return false
	}
	if pins := ProfilePins(s); len(pins) > 0 {
		return ProfileIdentity(r.Models, pins) != ""
	}
	return r.Ready(s.Advertised())
}

// Probe positively verifies a backend endpoint. It is the seam tests replace;
// the production probe is HTTPProbe.
type Probe interface {
	// Probe asks the endpoint for its live state. A transport failure returns
	// Reachable=false together with the error (never a fabricated success).
	Probe(ctx context.Context) (ProbeResult, error)
}

// HTTPProbe probes a backend's /v1/models endpoint (the real OpenAI shape the
// deployment's llama-server serves).
type HTTPProbe struct {
	// ModelsURL is the endpoint's model-list URL — the endpoint origin's
	// /v1/models route (a local backend's http://host:port/v1/models, or a
	// remote slot's derived probe URL — RemoteSlot.ProbeURL, both INV-config-8
	// endpoint forms).
	ModelsURL string
	// ModelKey names the probed runtime key in the named backend
	// authentication failure class (`backend_auth_failed:<model>`, auth.go).
	ModelKey string
	// KeyFile is the launch's backend API key file ("" = the endpoint needs
	// no credentials and the probe sends none). With one, the probe sends the
	// retired consumers' header (auth.go) and a credential refusal is the
	// NAMED class above — never a silent "not verified".
	KeyFile string
	// Client is the HTTP client to use; nil means http.DefaultClient.
	Client *http.Client
}

// HTTPProbes is the production ProbeFor factory: an HTTP probe at the
// backend's loopback /v1/models endpoint (INV-execution-9), authenticating
// with the launch's api_key_file when it names one (auth.go).
func HTTPProbes(spec StartSpec) Probe {
	p := &HTTPProbe{ModelsURL: modelsURL(spec.Endpoint), ModelKey: spec.ModelKey}
	if spec.Endpoint != nil {
		p.KeyFile = spec.Endpoint.APIKeyFile
	}
	return p
}

// modelsURL renders the backend's model-list endpoint from its launch spec
// (the loopback host/port INV-config-9 validated).
func modelsURL(l *config.Endpoint) string {
	if l == nil {
		return ""
	}
	return "http://" + net.JoinHostPort(l.Host, strconv.Itoa(l.Port)) + "/v1/models"
}

// modelsResponse is the /v1/models body shape. The deployment serves TWO
// closed generations of it: the OpenAI shape {"data":[{"id":...}]} and the
// retired mg3-era llama shape {"models":[{"name":"<id>","model":"<id>",
// ...}]} (live-verified 2026-10-31 on the card-2's warm resident backend, which
// advertises its model's ARTIFACT PATH in name/model — cards.json: "they
// advertise the artifact path"). Both feed the same served-identity list.
type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
	Models []struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	} `json:"models"`
}

// Probe GETs the model list. A response of any status proves reachability of
// something (Reachable=true) but readiness needs a live, verified model list:
// a non-200 or an unreadable body reports no models, so Ready stays false.
func (p *HTTPProbe) Probe(ctx context.Context) (ProbeResult, error) {
	client := p.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.ModelsURL, nil)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("lifecycle: probe request: %w", err)
	}
	if err := setBackendAuth(req, p.KeyFile, p.ModelKey); err != nil {
		return ProbeResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeResult{Reachable: false}, fmt.Errorf("lifecycle: probe %s: %w", p.ModelsURL, err)
	}
	defer resp.Body.Close()
	res := ProbeResult{Reachable: true}
	if authStatus(resp.StatusCode) {
		// The endpoint refused the credential: the NAMED class (auth.go),
		// surfaced — never a silent "reachable but not verified" (a
		// mis-provisioned key must be attributable, not look like a cold
		// backend forever).
		return res, authFailed(p.ModelKey, "backend answered %d at %s", resp.StatusCode, p.ModelsURL)
	}
	if resp.StatusCode != http.StatusOK {
		return res, nil
	}
	var body modelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		// Reached something that is not serving the API: reachable but not a
		// verified backend (Ready stays false).
		return res, nil
	}
	for _, m := range body.Data {
		res.Models = append(res.Models, m.ID)
	}
	for _, m := range body.Models {
		if m.Name != "" {
			res.Models = append(res.Models, m.Name)
		}
		if m.Model != "" && m.Model != m.Name {
			res.Models = append(res.Models, m.Model)
		}
	}
	// Verified means the endpoint presented a READABLE MODEL LIST. A 200 that
	// matched no known list shape is never a verified backend: the vacuous
	// verified-with-zero-models answer masked the shape mismatch above for
	// hours (a warm backend read as "serving nothing" and the model match
	// could never conclude).
	res.Verified = len(res.Models) > 0
	return res, nil
}
