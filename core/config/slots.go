package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
)

// Slot is one remote-slot registry entry (INV-config-8). It carries the
// endpoint of a remote inference route — declared in exactly one form (the
// host/port form: host+port, reconstructed as
// http://host:port/v1/chat/completions; or the full-URL form: endpoint as an
// absolute http(s) URL) — and the enabled flag that keeps that route active;
// it carries no routing of its own (the chain order lives in personas.json). Its optional fields (model, advertised, wake,
// idle_grace_seconds, switch_backoff_secs, drain, profiles) are typed and
// validated where present; zero/empty means not set, never a silent policy default (the
// same discipline as the persona runtime entries) — `advertised` alone carries
// a documented IDENTITY default (Advertised() falls back to Model()), never a
// policy default. Every field is exposed only through the exported accessor
// below (INV-config-6).
type Slot struct {
	name      string
	host      string
	port      int
	endpoint  string
	enabled   bool
	hasPort   bool
	hasEabled bool

	// Optional INV-config-8 fields: zero/empty = not set, never defaulted
	// (advertised falls back to model at its reader — the identity default).
	model             string
	advertised        string
	wake              string
	idleGraceSeconds  int
	switchBackoffSecs int
	drain             string
	profiles          map[string]*Profile
}

// Name is the slot key the registry references it by, e.g. "remote-device-a".
func (s *Slot) Name() string { return s.name }

// Host is the remote host the slot points at (the host/port endpoint form's
// field; "" when the slot declares the full-URL form — never derived from the
// URL).
func (s *Slot) Host() string { return s.host }

// Port is the remote port the slot points at (0 when the slot declares the
// full-URL form — never derived from the URL).
func (s *Slot) Port() int { return s.port }

// Endpoint is the slot's chat-completions endpoint: the host/port form's
// reconstruction (http://host:port/v1/chat/completions) or the declared full
// URL (INV-config-8's endpoint forms).
func (s *Slot) Endpoint() string { return s.endpoint }

// Enabled reports whether the slot's route is active (INV-config-8).
func (s *Slot) Enabled() bool { return s.enabled }

// Model is the slot's runtime binding key (INV-config-8 `model`): the
// registered runtime the slot's chain-targeted actor serves (a chain-targeted
// entry serves its declared runtime — INV-execution-8), or "" when not set (an
// absent declaration is never guessed or invented — the actor answers refused
// by name). It is NOT the readiness-probe identity: the probe demands
// Advertised(). The deployed data sets registered runtime keys
// (config/models.json ids).
func (s *Slot) Model() string { return s.model }

// Advertised is the exact model id the readiness probe must see in the
// endpoint's /v1/models (INV-config-8 `advertised`) — the probe identity,
// split from the runtime binding key because a remote endpoint advertises its
// own served id (typically a model artifact path, not the registered runtime
// key). Absent (or empty) is an IDENTITY DEFAULT, not a policy: the probe
// identity then equals the runtime binding key (Model()), so a slot whose
// endpoint serves its registered key needs no separate `advertised`. "Any
// live, verified backend" remains possible only when both identities are
// unset — never as a silent default of `advertised`. For a slot that declares
// `profiles` the probe identity is the LOADED PROFILE's Model() (one
// probe-identity source per slot): `advertised` is rejected alongside
// `profiles` at decode, so this reader's default only ever serves
// profile-free slots.
func (s *Slot) Advertised() string {
	if s.advertised != "" {
		return s.advertised
	}
	return s.model
}

// Wake is the HTTP URL the execution actor may POST to request a backend load
// on the remote side, or "" when not set (no external wake).
func (s *Slot) Wake() string { return s.wake }

// IdleGraceSeconds is the loaded-backend idle-grace window in seconds — the
// window after which an idle remote entry returns to its anchor profile — or
// 0 when not set (the window never applies to this slot). It is the single
// named reader feeding ProfilePolicy.IdleGrace (core/execution/lifecycle).
// The field was renamed from `cold_start_grace_secs` (2026-10-28, D5): the
// deployed 300/600 values ARE mg3's idle_grace_seconds, and the old
// spelling fails the closed entry key set by name.
func (s *Slot) IdleGraceSeconds() int { return s.idleGraceSeconds }

// SwitchBackoffSecs is the latched-switch-failure backoff, or 0 when not set.
func (s *Slot) SwitchBackoffSecs() int { return s.switchBackoffSecs }

// Drain is the drain discipline ("none" or "probe"; probe requires a
// post-drain endpoint probe), or "" when not set.
func (s *Slot) Drain() string { return s.drain }

// Profiles is the registered remote-model profile set this entry may serve
// (INV-config-8 `profiles`, INV-config-14), keyed by opaque profile name, or
// nil when not declared. Names are registered named_model identities —
// compared exactly, never interpreted (INV-queue-14's exact-name hold
// semantics; INV-config-5). Each profile's Model() is the readiness-probe
// identity for the loaded profile (the one probe-identity source when
// profiles are declared).
func (s *Slot) Profiles() map[string]*Profile { return s.profiles }

// absoluteHTTPURL reports whether raw is an absolute http(s) URL — the one
// URL validator for every URL-shaped slot field (`wake`, and the full-URL
// endpoint form). The check is net/url's parse plus the scheme/host shape the
// contract names; never a regex (INV-config-8).
func absoluteHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an absolute http(s) URL, got %q", raw)
	}
	return nil
}

// decode reads a slot entry from its raw JSON, key naming the entry for the
// exact-gap paths of the nested `profiles` block (INV-config-4). The endpoint
// is declared in
// exactly one form (INV-config-8): the host/port form (host + port; the
// endpoint is reconstructed as http://host:port/v1/chat/completions and an
// `endpoint` field, when present, must equal that reconstruction — its
// consistency echo, never a second declaration) OR the full-URL form
// (`endpoint` = an absolute http(s) URL, https included; host and port are not
// declared and their readers read not-set, never derived). Declaring both
// forms — an `endpoint` that is not the reconstruction alongside host/port —
// fails with the exact gap named; declaring neither fails with the existing
// host-required error.
func (s *Slot) decode(key string, raw json.RawMessage) error {
	var r rawSlot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return newConfigError("slots", fmt.Sprintf("invalid slot: %v", err))
	}
	hasHost := r.Host != ""
	hasPort := r.Port != nil
	hasEndpoint := r.Endpoint != ""
	if hasHost || hasPort {
		// The host/port form must be complete (the existing named gaps).
		if !hasHost {
			return newConfigError("slots.host", "host is required")
		}
		if !hasPort {
			return newConfigError("slots.port", "port is required")
		}
		if *r.Port < 1 || *r.Port > 65535 {
			return newConfigError("slots.port", "port must be in the range 1..65535")
		}
	} else if !hasEndpoint {
		// Neither endpoint form is declared: the existing gap.
		return newConfigError("slots.host", "host is required")
	}
	if r.Enabled == nil {
		return newConfigError("slots.enabled", "enabled is required")
	}
	// Optional INV-config-8 fields: validated where the contract defines a
	// shape or range; zero/empty means not set and is never defaulted.
	if r.Wake != "" {
		if err := absoluteHTTPURL(r.Wake); err != nil {
			return newConfigError("slots.wake", err.Error())
		}
	}
	if r.IdleGraceSeconds < 0 {
		return newConfigError("slots.idle_grace_seconds",
			"must not be negative (zero means not set)")
	}
	if r.SwitchBackoffSecs < 0 {
		return newConfigError("slots.switch_backoff_secs",
			"must not be negative (zero means not set)")
	}
	if r.Drain != "" && r.Drain != "none" && r.Drain != "probe" {
		return newConfigError("slots.drain",
			fmt.Sprintf("must be \"none\" or \"probe\", got %q", r.Drain))
	}
	// The readiness probe has exactly one identity source per slot (INV-config-8):
	// a profiled slot probes the loaded profile's `model`, so `advertised` must
	// not be declared alongside `profiles` — two sources would declare the same
	// probe identity and fail naming the gap.
	if r.Advertised != "" && len(r.Profiles) > 0 && string(r.Profiles) != "null" {
		return newConfigError(fmt.Sprintf("slots.%s.advertised", key),
			"must not be declared alongside \"profiles\": the readiness probe takes the loaded profile's model (exactly one probe-identity source per slot, never two)")
	}
	profiles, err := decodeProfiles(fmt.Sprintf("slots.%s.profiles", key), r.Profiles)
	if err != nil {
		return err
	}
	// The anchor rule (INV-config-8 as amended by the device-b port's P5 review):
	// a slot declaring `profiles` MUST name one of its registered profile
	// names in `model` — the binding key IS the entry's anchor profile (the
	// INV-execution-12 rule-4 idle-return target), so an absent or
	// unregistered anchor would make the idle return unreachable (refused
	// switch_unknown_profile at the switch transaction). Refused by name at
	// load (INV-config-4), the gap named.
	if len(profiles) > 0 {
		if r.Model == "" {
			return newConfigError(fmt.Sprintf("slots.%s.model", key),
				`must name one of the slot's registered profiles (the anchor profile of a slot declaring "profiles") — "model" is absent`)
		}
		if _, ok := profiles[r.Model]; !ok {
			names := make([]string, 0, len(profiles))
			for name := range profiles {
				names = append(names, name)
			}
			sort.Strings(names)
			return newConfigError(fmt.Sprintf("slots.%s.model", key),
				fmt.Sprintf(`must name one of the slot's registered profiles (the anchor profile of a slot declaring "profiles"), got %q; registered: %v`, r.Model, names))
		}
	}
	// The endpoint: exactly one form (INV-config-8).
	host := r.Host
	var port int
	var endpoint string
	if hasHost || hasPort {
		port = *r.Port
		endpoint = fmt.Sprintf("http://%s:%d/v1/chat/completions", host, port)
		if hasEndpoint && r.Endpoint != endpoint {
			return newConfigError("slots.endpoint", fmt.Sprintf(
				"must equal %q (http://host:port/v1/chat/completions) — declare exactly one endpoint form (host/port or a full URL), never both",
				endpoint))
		}
	} else {
		if err := absoluteHTTPURL(r.Endpoint); err != nil {
			return newConfigError("slots.endpoint", err.Error())
		}
		endpoint = r.Endpoint
	}
	s.name = ""
	s.host = host
	s.port = port
	s.endpoint = endpoint
	s.enabled = *r.Enabled
	s.hasPort = true
	s.hasEabled = true
	s.model = r.Model
	s.advertised = r.Advertised
	s.wake = r.Wake
	s.idleGraceSeconds = r.IdleGraceSeconds
	s.switchBackoffSecs = r.SwitchBackoffSecs
	s.drain = r.Drain
	s.profiles = profiles
	return nil
}

func (s *Slot) setID(id string) { s.name = id }

func decodeSlot(key string, raw json.RawMessage) (Slot, error) {
	var s Slot
	err := s.decode(key, raw)
	return s, err
}

// loadSlots decodes the top-level slots registry into the registry's slot map,
// keyed by the entry's map key. The key must be a remote-slot key
// (remote-<name>); anything else names the wrong class (INV-config-8).
func (r *Registry) loadSlots(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return newConfigError("slots", "must be an object")
	}
	for key, entry := range obj {
		if len(key) < len("remote-") || key[:len("remote-")] != "remote-" {
			return newConfigError("slots",
				fmt.Sprintf("slot key %q must be a remote-<name> slot", key))
		}
		slot, err := decodeSlot(key, entry)
		if err != nil {
			return err
		}
		slot.name = key
		r.slots[key] = &slot
	}
	return nil
}

// rawSlot accepts the contract field names (host, port, endpoint, enabled and
// the optional model/advertised/wake/idle_grace_seconds/switch_backoff_secs/
// drain/profiles). The pointers on port/enabled distinguish a missing field from a zero
// value; the optional fields use the zero value for not set (INV-config-8).
// host/port and endpoint are the two endpoint forms (exactly one per slot,
// decode above). The key set is closed: the pre-rename `cold_start_grace_secs`
// spelling is rejected by name (the roles.json precedent), never silently
// dropped.
// The plain string tags give the optional strings their typed decode check: a
// non-string value is a typed decode failure naming the exact gap. `profiles`
// stays raw: its nested profile schema is parsed and validated at its one
// named reader (profiles.go).
type rawSlot struct {
	Host              string          `json:"host"`
	Port              *int            `json:"port"`
	Endpoint          string          `json:"endpoint"`
	Enabled           *bool           `json:"enabled"`
	Model             string          `json:"model"`
	Advertised        string          `json:"advertised"`
	Wake              string          `json:"wake"`
	IdleGraceSeconds  int             `json:"idle_grace_seconds"`
	SwitchBackoffSecs int             `json:"switch_backoff_secs"`
	Drain             string          `json:"drain"`
	Profiles          json.RawMessage `json:"profiles"`
}
