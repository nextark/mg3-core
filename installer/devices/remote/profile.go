package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The registered remote-profile schema (INV-config-8 `profiles`, INV-config-14)
// is SHARED with core/config's registry parse (core/config/profiles.go
// is the registry's one reader). This is the device pack's parse of the same
// shape — the bundle's profiles.json carries exactly the registry's profile
// entries. The two parses are bound to one shared verdict table in
// profile_drift_test.go so they cannot diverge silently; where this pack must
// be STRICTER, the extra rule lives at its own boundary and is named there
// (see Bundle Assemble's render-eligible name check).

// ProfileNameRE is the closed shape of a profile name the pack can render
// into its forced command and sudoers text. Registry names are opaque
// (accepted verbatim by ParseProfiles below, INV-queue-14 exact-name
// semantics); a name outside this shape is refused where names are
// INTERPOLATED into shell/sudoers text — RenderProvisioning, ParseRequest and
// Bundle Assemble — not at parse time. That is a deliberate boundary split:
// parse agrees with the registry; rendering protects its own text.
var ProfileNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// hex64RE is the whole-file sha256 spelling every artifact pin uses
// (64 LOWERCASE hex digits, INV-config-14).
var hex64RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// absolutePathRE is the closed shape of a path interpolated into rendered
// provisioning text (sudoers argv, forced command, unit text): no whitespace,
// quotes, glob or shell metacharacters. Artifact paths are NOT interpolated
// into text and carry no such rule (they match the registry's parse).
var absolutePathRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// Artifact is one sha256-pinned side artifact of a profile (INV-config-14):
// the optional device binary or the optional mmproj pair. A pair is absent,
// null, or COMPLETE (path + sha256) — a partial pair is a named gap.
type Artifact struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
}

// Profile is one registered named profile (INV-config-8 `profiles`). Binary
// and MMProj are optional pairs: a profile served by the device's stock
// binary OMITS `binary` (INV-config-14, the stock-binary semantics — the
// stock binary is sha256-pinned at install in the device config, never
// replaced on disk); a multimodal profile declares `mmproj`. Backend is the
// optional per-profile inference backend (DEVICE PACK ONLY — the registry
// parse does not admit it; no drift row feeds one to the registry): absent =
// today's llama-server behavior exactly.
type Profile struct {
	Model         string    `json:"model"`
	ContextTokens int       `json:"context_tokens"`
	GpuKV         bool      `json:"gpu_kv"`
	Sha256        string    `json:"sha256"`
	Binary        *Artifact `json:"binary,omitempty"`
	MMProj        *Artifact `json:"mmproj,omitempty"`
	// Backend is parse-only (json:"-"): the device profiles.json is
	// hand-edited state, the registry does not admit the key, and no Render
	// output may carry it (ParseProfiles accepts it from the wire; nothing
	// in this pack re-serialises it).
	Backend *Backend `json:"-"`
}

// Inference engines the device pack can serve a profile with. The engine
// name is the discriminator; an ABSENT backend is EngineLlamaServer's
// behavior exactly (today's hardcoded llama.cpp CUDA argv, /props+/slots
// identity, KV slot save/restore).
const (
	EngineLlamaServer = "llama-server"
	EnginePithos      = "pithos"
)

// Backend is the optional per-profile inference backend declaration. Engine
// is required when the object is present; the engine-specific sub-object is
// required when its engine is (Pithos iff engine==pithos; Llama knobs are
// optional for both engines). The JSON tags mirror the wire key set exactly
// (the raw structs are what ParseProfiles decodes); Profile's own tag is
// json:"-" — the backend is parse-only on the Profile (Render drops it; the
// device profiles.json carries the key by hand).
type Backend struct {
	Engine string         `json:"engine"`           // EngineLlamaServer | EnginePithos
	Pithos *PithosBackend `json:"pithos,omitempty"` // required iff Engine == EnginePithos
	Llama  *LlamaBackend  `json:"llama,omitempty"`  // optional placement knobs, both engines
}

// PithosBackend are the Pithos server knobs the device serve argv emits
// (rev-pinned README CLI contract). Gpu defaults to "opencl"; the budget,
// thread and reasoning knobs are required within the object.
type PithosBackend struct {
	Gpu       string `json:"gpu"`       // opencl | off | auto | vulkan (default opencl)
	VramMB    int    `json:"vram_mb"`   // --gpu-mem budget (positive)
	Threads   int    `json:"threads"`   // -t (positive)
	Reasoning string `json:"reasoning"` // --reasoning: high | medium | low | off | positive int budget
}

// Pithos GPU backend values.
const (
	PithosGpuOpenCL = "opencl"
	PithosGpuOff    = "off"
	PithosGpuAuto   = "auto"
	PithosGpuVulkan = "vulkan"
)

// Pithos reasoning settings.
const (
	PithosReasoningHigh   = "high"
	PithosReasoningMedium = "medium"
	PithosReasoningLow    = "low"
	PithosReasoningOff    = "off"
)

// LlamaBackend are the optional llama.cpp placement knobs (the
// schema-expressible fallback). Each key overrides its hardcoded serve
// default when present; absent means today's default exactly. The JSON tags
// mirror the wire key set: gpu_layers is a count OR the string "all"
// (marshalRaw emits the count shape or the literal; GpuLayersAll drives the
// literal). ParseProfiles accepts both shapes by name.
type LlamaBackend struct {
	GpuLayers      int    `json:"gpu_layers"`      // --n-gpu-layers count (positive; 0 = absent)
	CpuMoe         int    `json:"cpu_moe"`         // --n-cpu-moe (positive int; 0 = absent)
	Fit            string `json:"fit"`             // --fit: on | off
	OverrideTensor string `json:"override_tensor"` // --override-tensor (non-empty pattern=buffer)

	// GpuLayersAll is the "all" spelling of GpuLayers; it is a Go-side
	// discriminator, never a wire key (the wire carries gpu_layers:"all").
	GpuLayersAll bool `json:"-"`
}

// BackendWire renders the backend as the wire object ParseProfiles decodes
// (exported for the device fixture's raw-body injection).
func (b *Backend) BackendWire() ([]byte, error) {
	out := map[string]any{"engine": b.Engine}
	if b.Pithos != nil {
		out["pithos"] = b.Pithos
	}
	if b.Llama != nil {
		l := map[string]any{}
		if b.Llama.GpuLayersAll {
			l["gpu_layers"] = "all"
		} else if b.Llama.GpuLayers > 0 {
			l["gpu_layers"] = b.Llama.GpuLayers
		}
		if b.Llama.CpuMoe > 0 {
			l["cpu_moe"] = b.Llama.CpuMoe
		}
		if b.Llama.Fit != "" {
			l["fit"] = b.Llama.Fit
		}
		if b.Llama.OverrideTensor != "" {
			l["override_tensor"] = b.Llama.OverrideTensor
		}
		out["llama"] = l
	}
	return json.Marshal(out)
}

// KVSlotCapable reports whether the profile's backend exposes the llama-server
// KV slot save/restore API (/slots/0?action=save|restore). An ABSENT backend
// is llama-server's behavior; a pithos backend has no /slots and no KV slot
// API (rev-pinned /props contract: total_slots=1, NO /slots endpoint).
func (p Profile) KVSlotCapable() bool {
	return p.Backend == nil || p.Backend.Engine != EnginePithos
}

// Profiles is the registered profile set, keyed by opaque profile name —
// the same shape core/config's registry parse admits (bound by
// profile_drift_test.go).
type Profiles map[string]Profile

// rawProfile accepts the contract profile keys with a CLOSED key set. The
// pointers distinguish a missing required field from a present-but-invalid
// one (each gap gets its own named error), exactly as the registry parse does.
type rawProfile struct {
	Model         string          `json:"model"`
	ContextTokens *int            `json:"context_tokens"`
	GpuKV         *bool           `json:"gpu_kv"`
	Sha256        *string         `json:"sha256"`
	Binary        json.RawMessage `json:"binary"`
	MMProj        json.RawMessage `json:"mmproj"`
	Backend       json.RawMessage `json:"backend"`
}

// rawBackend accepts the closed backend key set (engine, pithos, llama).
// Absent/null backend = today's behavior (no Backend on the Profile).
type rawBackend struct {
	Engine *string         `json:"engine"`
	Pithos json.RawMessage `json:"pithos"`
	Llama  json.RawMessage `json:"llama"`
}

// rawPithos accepts the closed Pithos knob key set.
type rawPithos struct {
	Gpu       *string `json:"gpu"`
	VramMB    *int    `json:"vram_mb"`
	Threads   *int    `json:"threads"`
	Reasoning *string `json:"reasoning"`
}

// rawLlama accepts the closed llama.cpp placement knob key set. gpu_layers
// is a JSON number or the string "all" (raw: both shapes are admitted and
// discriminated by name).
type rawLlama struct {
	GpuLayers      json.RawMessage `json:"gpu_layers"`
	CpuMoe         *int            `json:"cpu_moe"`
	Fit            *string         `json:"fit"`
	OverrideTensor *string         `json:"override_tensor"`
}

// rawArtifact accepts the closed artifact-pair keys (path, sha256).
type rawArtifact struct {
	Path   string  `json:"path"`
	Sha256 *string `json:"sha256"`
}

// ParseProfiles parses a profiles.json body (the registry profile-entry
// shape). Verdicts match core/config's registry parse one-for-one
// (profile_drift_test.go): required fields each named, optional pairs
// absent-or-null-or-complete, duplicate JSON keys refused at any depth,
// one digest pinning two artifacts of one entry refused, digests 64
// lowercase hex, and a DECLARED block must name at least one profile.
// Keys prefixed "_" are registry metadata (core/config/metadata.go) and
// are skipped, not profiles. Profile names are opaque and preserved verbatim.
//
// The optional `backend` object is DEVICE-PACK-ONLY (the registry parse does
// not admit it; no drift row feeds one to the registry). Its verdict is this
// pack's alone: closed key set at every level, each gap a named error.
func ParseProfiles(raw []byte) (Profiles, error) {
	if err := rejectDuplicateJSONKeys("profiles", raw); err != nil {
		return nil, err
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("profiles.json: must be an object mapping profile names to profile entries: %w", err)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic first-gap order
	out := Profiles{}
	for _, name := range names {
		if strings.HasPrefix(name, "_") {
			continue // registry metadata, not a profile (metadata.go)
		}
		if name == "" {
			return nil, fmt.Errorf("profiles.json: profile names must not be empty")
		}
		p, err := parseProfile("profiles."+name, name, entries[name])
		if err != nil {
			return nil, err
		}
		out[name] = p
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("profiles.json: must name at least one profile when declared")
	}
	return out, nil
}

func parseProfile(field, name string, raw json.RawMessage) (Profile, error) {
	var r rawProfile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Profile{}, fmt.Errorf("%s: invalid profile: %w", field, err)
	}
	if r.Model == "" {
		return Profile{}, fmt.Errorf("%s.model: is required (the served model artifact path)", field)
	}
	if r.ContextTokens == nil {
		return Profile{}, fmt.Errorf("%s.context_tokens: is required (the served context window in tokens)", field)
	}
	if *r.ContextTokens <= 0 {
		return Profile{}, fmt.Errorf("%s.context_tokens: must be a positive integer", field)
	}
	if r.GpuKV == nil {
		return Profile{}, fmt.Errorf("%s.gpu_kv: is required (true = the device serves the KV cache on the GPU)", field)
	}
	if r.Sha256 == nil {
		return Profile{}, fmt.Errorf("%s.sha256: is required (the pinned whole-file digest of the model artifact, INV-config-14)", field)
	}
	if !hex64RE.MatchString(*r.Sha256) {
		return Profile{}, fmt.Errorf("%s.sha256: %s", field, digestShapeMsg)
	}
	p := Profile{
		Model:         r.Model,
		ContextTokens: *r.ContextTokens,
		GpuKV:         *r.GpuKV,
		Sha256:        *r.Sha256,
	}
	// Optional pairs: absent or null = not declared; a declared pair must be
	// a complete path+sha256 shape (valid-empty vs missing is a named gap).
	if len(r.Binary) > 0 && string(r.Binary) != "null" {
		a, err := parseArtifact(field+".binary", r.Binary)
		if err != nil {
			return Profile{}, err
		}
		p.Binary = &a
	}
	if len(r.MMProj) > 0 && string(r.MMProj) != "null" {
		a, err := parseArtifact(field+".mmproj", r.MMProj)
		if err != nil {
			return Profile{}, err
		}
		p.MMProj = &a
	}
	// The optional per-profile backend: absent or null = today's behavior
	// exactly (llama-server). A declared object is closed-keyed and every
	// gap is its own named error. The backend is PARSE-ONLY (the Backend
	// struct carries no JSON tags — Go field names never reach JSON);
	// Validate re-checks an in-memory set structurally instead of
	// re-parsing rendered keys the wire shape never carries.
	if len(r.Backend) > 0 && string(r.Backend) != "null" {
		b, err := parseBackend(field+".backend", r.Backend)
		if err != nil {
			return Profile{}, err
		}
		p.Backend = &b
	}
	// INV-config-14: one digest pins ONE artifact. Two artifacts of one entry
	// sharing a digest means at least one pin binds the wrong bytes (the
	// copy-paste failure class) and is refused by name. Distinct profiles may
	// still pin the same artifact (same bytes, same pin).
	if err := rejectSharedDigests(field, p); err != nil {
		return Profile{}, err
	}
	return p, nil
}

// digestShapeMsg is the one named gap for an empty or malformed digest
// (wording matches the registry parse's).
const digestShapeMsg = "must be 64 lowercase hex digits (the pinned whole-file sha256, INV-config-14)"

func parseArtifact(field string, raw json.RawMessage) (Artifact, error) {
	var r rawArtifact
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Artifact{}, fmt.Errorf("%s: must be an object with only recognized keys (path, sha256): %w", field, err)
	}
	if r.Path == "" {
		return Artifact{}, fmt.Errorf("%s.path: is required", field)
	}
	if r.Sha256 == nil {
		return Artifact{}, fmt.Errorf("%s.sha256: is required (the pinned whole-file digest, INV-config-14)", field)
	}
	if !hex64RE.MatchString(*r.Sha256) {
		return Artifact{}, fmt.Errorf("%s.sha256: %s", field, digestShapeMsg)
	}
	return Artifact{Path: r.Path, Sha256: *r.Sha256}, nil
}

// parseBackend parses one declared backend object. The key set is CLOSED at
// every level (DisallowUnknownFields); each validation gap is its own named
// error. Absent backend never reaches here — the caller keeps today's
// behavior exactly.
func parseBackend(field string, raw json.RawMessage) (Backend, error) {
	var r rawBackend
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Backend{}, fmt.Errorf("%s: must be an object with only recognized keys (engine, pithos, llama): %w", field, err)
	}
	if r.Engine == nil {
		return Backend{}, fmt.Errorf("%s.engine: is required (%q or %q)", field, EngineLlamaServer, EnginePithos)
	}
	switch *r.Engine {
	case EngineLlamaServer, EnginePithos:
	default:
		return Backend{}, fmt.Errorf("%s.engine: %q is not a recognized engine (%q or %q)", field, *r.Engine, EngineLlamaServer, EnginePithos)
	}
	b := Backend{Engine: *r.Engine}
	if *r.Engine == EnginePithos {
		// The engine-specific sub-object is required when its engine is.
		if len(r.Pithos) == 0 || string(r.Pithos) == "null" {
			return Backend{}, fmt.Errorf("%s.pithos: is required (engine is %q)", field, EnginePithos)
		}
		p, err := parsePithosBackend(field+".pithos", r.Pithos)
		if err != nil {
			return Backend{}, err
		}
		b.Pithos = &p
	}
	if len(r.Llama) > 0 && string(r.Llama) != "null" {
		l, err := parseLlamaBackend(field+".llama", r.Llama)
		if err != nil {
			return Backend{}, err
		}
		b.Llama = &l
	}
	return b, nil
}

// parsePithosBackend parses the Pithos sub-object (closed key set). gpu
// defaults to opencl; the budget, thread and reasoning knobs are required.
func parsePithosBackend(field string, raw json.RawMessage) (PithosBackend, error) {
	var r rawPithos
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return PithosBackend{}, fmt.Errorf("%s: must be an object with only recognized keys (gpu, vram_mb, threads, reasoning): %w", field, err)
	}
	gpu := PithosGpuOpenCL
	if r.Gpu != nil {
		switch *r.Gpu {
		case PithosGpuOpenCL, PithosGpuOff, PithosGpuAuto, PithosGpuVulkan:
			gpu = *r.Gpu
		default:
			return PithosBackend{}, fmt.Errorf("%s.gpu: %q is not a recognized GPU backend (opencl, off, auto, vulkan)", field, *r.Gpu)
		}
	}
	if r.VramMB == nil {
		return PithosBackend{}, fmt.Errorf("%s.vram_mb: is required (the --gpu-mem VRAM budget in MiB)", field)
	}
	if *r.VramMB <= 0 {
		return PithosBackend{}, fmt.Errorf("%s.vram_mb: must be a positive integer", field)
	}
	if r.Threads == nil {
		return PithosBackend{}, fmt.Errorf("%s.threads: is required (the -t thread count)", field)
	}
	if *r.Threads <= 0 {
		return PithosBackend{}, fmt.Errorf("%s.threads: must be a positive integer", field)
	}
	if r.Reasoning == nil {
		return PithosBackend{}, fmt.Errorf("%s.reasoning: is required (high, medium, low, off, or a positive token budget)", field)
	}
	switch *r.Reasoning {
	case PithosReasoningHigh, PithosReasoningMedium, PithosReasoningLow, PithosReasoningOff:
	default:
		n, err := strconv.Atoi(*r.Reasoning)
		if err != nil || n <= 0 {
			return PithosBackend{}, fmt.Errorf("%s.reasoning: %q is not a recognized reasoning setting (high, medium, low, off, or a positive token budget)", field, *r.Reasoning)
		}
	}
	return PithosBackend{
		Gpu:       gpu,
		VramMB:    *r.VramMB,
		Threads:   *r.Threads,
		Reasoning: *r.Reasoning,
	}, nil
}

// parseLlamaBackend parses the optional llama.cpp placement knobs (closed key
// set). Each key overrides its hardcoded serve default when present; absent
// means today's default exactly.
func parseLlamaBackend(field string, raw json.RawMessage) (LlamaBackend, error) {
	var r rawLlama
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return LlamaBackend{}, fmt.Errorf("%s: must be an object with only recognized keys (gpu_layers, cpu_moe, fit, override_tensor): %w", field, err)
	}
	var l LlamaBackend
	if len(r.GpuLayers) > 0 {
		var asString string
		var asNumber int
		switch {
		case json.Unmarshal(r.GpuLayers, &asString) == nil:
			if asString == "all" {
				l.GpuLayersAll = true
				break
			}
			return LlamaBackend{}, fmt.Errorf("%s.gpu_layers: %q is not a positive integer or %q", field, asString, "all")
		case json.Unmarshal(r.GpuLayers, &asNumber) == nil:
			if asNumber <= 0 {
				return LlamaBackend{}, fmt.Errorf("%s.gpu_layers: %d is not a positive integer", field, asNumber)
			}
			l.GpuLayers = asNumber
		default:
			return LlamaBackend{}, fmt.Errorf("%s.gpu_layers: must be a positive integer or %q", field, "all")
		}
	}
	if r.CpuMoe != nil {
		if *r.CpuMoe <= 0 {
			return LlamaBackend{}, fmt.Errorf("%s.cpu_moe: must be a positive integer", field)
		}
		l.CpuMoe = *r.CpuMoe
	}
	if r.Fit != nil {
		switch *r.Fit {
		case "on", "off":
			l.Fit = *r.Fit
		default:
			return LlamaBackend{}, fmt.Errorf("%s.fit: %q is not %q or %q", field, *r.Fit, "on", "off")
		}
	}
	if r.OverrideTensor != nil {
		if *r.OverrideTensor == "" {
			return LlamaBackend{}, fmt.Errorf("%s.override_tensor: must not be empty", field)
		}
		l.OverrideTensor = *r.OverrideTensor
	}
	return l, nil
}

// rejectSharedDigests fails when one entry pins the same digest to two of its
// artifacts (INV-config-14, the registry parse's rule).
func rejectSharedDigests(field string, p Profile) error {
	seen := map[string]string{p.Sha256: "model"}
	for _, pair := range []struct {
		label string
		a     *Artifact
	}{{"binary", p.Binary}, {"mmproj", p.MMProj}} {
		if pair.a == nil {
			continue
		}
		if prev, dup := seen[pair.a.Sha256]; dup {
			return fmt.Errorf("%s.%s.sha256: digest duplicates the digest of the %s artifact — each artifact needs its own pinned whole-file sha256 (INV-config-14)",
				field, pair.label, prev)
		}
		seen[pair.a.Sha256] = pair.label
	}
	return nil
}

// rejectDuplicateJSONKeys walks one raw JSON value and fails naming the first
// object that declares the same key twice (encoding/json would silently
// last-win) — the registry parse's rule at every depth.
func rejectDuplicateJSONKeys(field string, raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return rejectDuplicateKeysIn(dec, field)
}

func rejectDuplicateKeysIn(dec *json.Decoder, field string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: must be a JSON value: %w", field, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // scalar: nothing nested to check
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%s: invalid object: %w", field, err)
			}
			key, _ := keyTok.(string)
			if seen[key] {
				return fmt.Errorf("%s: contains a duplicate key %q", field, key)
			}
			seen[key] = true
			if err := rejectDuplicateKeysIn(dec, field+"."+key); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing '}'
			return fmt.Errorf("%s: invalid object: %w", field, err)
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := rejectDuplicateKeysIn(dec, fmt.Sprintf("%s[%d]", field, i)); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing ']'
			return fmt.Errorf("%s: invalid array: %w", field, err)
		}
	}
	return nil
}

// Validate re-checks a parsed set (parse-time rules per entry). The backend
// is parse-only (Backend carries no JSON tags, so Render drops it), hence
// the entry's core rules re-parse from the raw entry and the backend is
// re-checked structurally — a Render roundtrip never re-decodes backend
// keys the wire shape never carries.
func (ps Profiles) Validate() error {
	if len(ps) == 0 {
		return fmt.Errorf("profiles.json: must name at least one profile when declared")
	}
	for _, name := range sortedNames(ps) {
		if name == "" {
			return fmt.Errorf("profiles.json: profile names must not be empty")
		}
		if _, err := parseProfile("profiles."+name, name, mustJSON(ps[name])); err != nil {
			return err
		}
		// The backend is parse-only (json:"-"): mustJSON drops it, so the
		// entry re-parse above never sees backend keys — check the backend
		// structurally.
		if b := ps[name].Backend; b != nil {
			if err := validateBackend("profiles."+name+".backend", b); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateBackend re-checks an in-memory backend against the same rules the
// wire parse enforces (each gap named).
func validateBackend(field string, b *Backend) error {
	switch b.Engine {
	case EngineLlamaServer, EnginePithos:
	default:
		return fmt.Errorf("%s.engine: %q is not a recognized engine (%q or %q)", field, b.Engine, EngineLlamaServer, EnginePithos)
	}
	if b.Engine == EnginePithos {
		if b.Pithos == nil {
			return fmt.Errorf("%s.pithos: is required (engine is %q)", field, EnginePithos)
		}
		p := b.Pithos
		switch p.Gpu {
		case PithosGpuOpenCL, PithosGpuOff, PithosGpuAuto, PithosGpuVulkan:
		default:
			return fmt.Errorf("%s.pithos.gpu: %q is not a recognized GPU backend (opencl, off, auto, vulkan)", field, p.Gpu)
		}
		if p.VramMB <= 0 {
			return fmt.Errorf("%s.pithos.vram_mb: must be a positive integer", field)
		}
		if p.Threads <= 0 {
			return fmt.Errorf("%s.pithos.threads: must be a positive integer", field)
		}
		switch p.Reasoning {
		case PithosReasoningHigh, PithosReasoningMedium, PithosReasoningLow, PithosReasoningOff:
		default:
			if n, err := strconv.Atoi(p.Reasoning); err != nil || n <= 0 {
				return fmt.Errorf("%s.pithos.reasoning: %q is not a recognized reasoning setting (high, medium, low, off, or a positive token budget)", field, p.Reasoning)
			}
		}
	}
	return nil
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// Render serialises the profile set deterministically (sorted keys, indented,
// trailing newline): the bundle's profiles.json bytes must be reproducible so
// the manifest pin means one thing.
func (ps Profiles) Render() ([]byte, error) {
	if err := ps.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// Artifacts lists every artifact the profile names: the model, the declared
// binary, and the optional mmproj. Order is stable (model, binary, mmproj).
func (p Profile) Artifacts() []Artifact {
	out := []Artifact{{Path: p.Model, Sha256: p.Sha256}}
	if p.Binary != nil {
		out = append(out, *p.Binary)
	}
	if p.MMProj != nil {
		out = append(out, *p.MMProj)
	}
	return out
}

// VerifyWholeFile streams path and refuses it unless its whole-file sha256
// equals want. A digest mismatch names the path — the artifact is refused BY
// NAME (INV-config-14). This is the check that rejects a correct-size,
// wrong-hash artifact: size is never evidence.
func VerifyWholeFile(path, want string) error {
	if !hex64RE.MatchString(want) {
		return fmt.Errorf("artifact %s: %q is not a whole-file sha256", path, want)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("artifact %s: %w", path, err)
	}
	defer f.Close()
	got, err := DigestStream(f)
	if err != nil {
		return fmt.Errorf("artifact %s: %w", path, err)
	}
	if got != want {
		return fmt.Errorf("artifact %s: whole-file sha256 mismatch: got %s want %s", path, got, want)
	}
	return nil
}

// VerifyProfileArtifacts verifies every artifact digest the profile names
// before the profile becomes selectable (registration-time checking kept from
// the reviewed install transaction). A mismatch refuses BY NAME. A
// stock-binary profile (no declared binary) names only its model artifacts
// here — the stock binary pin is verified at exec.
func VerifyProfileArtifacts(name string, p Profile, verify func(path, want string) error) error {
	if _, err := parseProfile("profiles."+name, name, mustJSON(p)); err != nil {
		return err
	}
	if p.Backend != nil {
		if err := validateBackend("profiles."+name+".backend", p.Backend); err != nil {
			return err
		}
	}
	for _, a := range p.Artifacts() {
		if err := verify(a.Path, a.Sha256); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
	}
	return nil
}

// DigestStream whole-file sha256s r.
func DigestStream(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DigestFile whole-file sha256s the file at path.
func DigestFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return DigestStream(f)
}

func sortedNames(ps Profiles) []string {
	out := make([]string, 0, len(ps))
	for name := range ps {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
