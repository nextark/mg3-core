package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// Remote-model profile registry (INV-config-8 `profiles`, INV-config-14).
//
// A remote slot may declare the registered profile set its entry may serve:
// a map of profile name -> profile entry. Profile NAMES are opaque registered
// named_model identities (the "registered model/profile" namespace of
// docs/contracts/gateway.md and INV-queue-14): compared exactly, never
// interpreted, never special-cased — the queue's exact-name hold works on the
// names verbatim.
//
// INV-config-14: a profile is admitted only with a pinned whole-file sha256
// for EVERY artifact it names — the model artifact (`model` + `sha256`) and
// each optional `binary`/`mmproj` pair (`path` + `sha256`). An entry with a
// missing, empty, malformed or duplicated digest fails validation at install
// and at reload with the exact gap named (INV-config-4 discipline). The
// registry holds pins only: artifact bytes live on the remote device and are
// verified at install/transfer (the installer's device pack), never here.
//
// Every field is exposed only through the exported accessors below; each
// accessor is the one and only reader of its backing field (INV-config-6).

// Artifact is one sha256-pinned side artifact of a remote profile
// (INV-config-14): the optional device binary or the optional mmproj pair.
type Artifact struct {
	path   string
	sha256 string
}

// Path is the device-side path of the artifact.
func (a *Artifact) Path() string { return a.path }

// SHA256 is the pinned whole-file sha256 of the artifact (64 lowercase hex
// digits).
func (a *Artifact) SHA256() string { return a.sha256 }

// Profile is one registered remote model profile (INV-config-8 `profiles`).
// The name is an opaque named_model identity; `model` is the served model
// artifact path — the readiness-probe identity of the loaded profile (the one
// probe-identity source for a profiled slot; `advertised` is rejected
// alongside `profiles`).
type Profile struct {
	name          string
	model         string
	contextTokens int
	gpuKV         bool
	sha256        string
	binary        *Artifact
	mmproj        *Artifact
}

// Name is the opaque registered profile identity.
func (p *Profile) Name() string { return p.name }

// Model is the served model artifact path (the loaded profile's
// readiness-probe identity).
func (p *Profile) Model() string { return p.model }

// ContextTokens is the profile's served context window in tokens.
func (p *Profile) ContextTokens() int { return p.contextTokens }

// GPUKV reports whether the profile's KV cache is served on the GPU (false =
// CPU KV on the device).
func (p *Profile) GPUKV() bool { return p.gpuKV }

// SHA256 is the pinned whole-file sha256 of the model artifact (64 lowercase
// hex digits, INV-config-14).
func (p *Profile) SHA256() string { return p.sha256 }

// Binary is the profile's pinned device binary, or nil when not declared.
func (p *Profile) Binary() *Artifact { return p.binary }

// MMProj is the profile's pinned mmproj pair (a multimodal profile), or nil
// when not declared (a text profile).
func (p *Profile) MMProj() *Artifact { return p.mmproj }

// rawProfile accepts the contract profile keys (model, context_tokens,
// gpu_kv, sha256, binary, mmproj) with a CLOSED key set (DisallowUnknownFields
// below): an unknown or typo'd field fails the load naming it. The pointers
// distinguish a missing required field from a present-but-invalid one (each
// gap gets its own named error, INV-config-4).
type rawProfile struct {
	Model         string          `json:"model"`
	ContextTokens *int            `json:"context_tokens"`
	GPUKV         *bool           `json:"gpu_kv"`
	SHA256        *string         `json:"sha256"`
	Binary        json.RawMessage `json:"binary"`
	MMProj        json.RawMessage `json:"mmproj"`
}

// rawArtifact accepts the closed artifact-pair keys (path, sha256).
type rawArtifact struct {
	Path   string  `json:"path"`
	SHA256 *string `json:"sha256"`
}

// digestShapeMsg is the one named gap for an empty or malformed digest.
const digestShapeMsg = "must be 64 lowercase hex digits (the pinned whole-file sha256, INV-config-14)"

// isLowerHexSHA256 reports whether s is exactly 64 lowercase hex digits —
// the whole-file sha256 pin shape (INV-config-14). Never a regex: a plain
// character scan (the slots' URL validator precedent).
func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// rejectDuplicateJSONKeys walks one raw JSON value and fails naming the first
// object that declares the same key twice (encoding/json would silently
// last-win): a duplicated profile name in the `profiles` map or a duplicated
// `sha256` declaration in one entry are both gaps (INV-config-14's
// missing/duplicate/empty digest discipline).
func rejectDuplicateJSONKeys(field string, raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return rejectDuplicateKeysIn(dec, field)
}

// rejectDuplicateKeysIn consumes exactly one JSON value from dec, tracking
// object keys at every depth along the dotted field path.
func rejectDuplicateKeysIn(dec *json.Decoder, field string) error {
	tok, err := dec.Token()
	if err != nil {
		return newConfigError(field, fmt.Sprintf("must be a JSON value: %v", err))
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
				return newConfigError(field, fmt.Sprintf("invalid object: %v", err))
			}
			key, _ := keyTok.(string)
			if seen[key] {
				return newConfigError(field, fmt.Sprintf("contains a duplicate key %q", key))
			}
			seen[key] = true
			if err := rejectDuplicateKeysIn(dec, field+"."+key); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing '}'
			return newConfigError(field, fmt.Sprintf("invalid object: %v", err))
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := rejectDuplicateKeysIn(dec, fmt.Sprintf("%s[%d]", field, i)); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing ']'
			return newConfigError(field, fmt.Sprintf("invalid array: %v", err))
		}
	}
	return nil
}

// decodeProfiles reads a slot's optional `profiles` block (INV-config-8) at
// the given dotted field path. Absent or null = not set (nil map, never a
// silent empty default); an explicitly DECLARED block must name at least one
// profile (the INV-config-12 "explicitly empty is broken config" precedent).
// Keys starting with metadataKeyPrefix are registry metadata (metadata.go),
// not profiles; every other key is an opaque profile identity, non-empty and
// stored verbatim (INV-queue-14 exact-name semantics). Duplicate keys at any
// depth fail naming the key.
func decodeProfiles(field string, raw json.RawMessage) (map[string]*Profile, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil // not set (INV-config-8: zero/empty means not set)
	}
	if err := rejectDuplicateJSONKeys(field, raw); err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, newConfigError(field,
			"must be an object mapping profile names to profile entries")
	}
	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic first-gap order
	out := map[string]*Profile{}
	for _, name := range names {
		if isMetadataKey(name) {
			continue // registry metadata (`_comment`), not a profile (metadata.go)
		}
		if name == "" {
			return nil, newConfigError(field, "profile names must not be empty")
		}
		p, err := parseProfile(field+"."+name, name, obj[name])
		if err != nil {
			return nil, err
		}
		out[name] = p
	}
	if len(out) == 0 {
		return nil, newConfigError(field,
			"must name at least one profile when declared (or be absent)")
	}
	return out, nil
}

// parseProfile reads one profile entry: the required model artifact (model,
// context_tokens, gpu_kv, sha256) and the optional binary/mmproj pairs. The
// key set is closed; each required field has its own named gap; the digests
// are pinned whole-file sha256 (INV-config-14).
func parseProfile(field, name string, raw json.RawMessage) (*Profile, error) {
	var r rawProfile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, newConfigError(field, fmt.Sprintf("invalid profile: %v", err))
	}
	if r.Model == "" {
		return nil, newConfigError(field+".model",
			"is required (the served model artifact path)")
	}
	if r.ContextTokens == nil {
		return nil, newConfigError(field+".context_tokens",
			"is required (the served context window in tokens)")
	}
	if *r.ContextTokens <= 0 {
		return nil, newConfigError(field+".context_tokens",
			"must be a positive integer")
	}
	if r.GPUKV == nil {
		return nil, newConfigError(field+".gpu_kv",
			"is required (true = the device serves the KV cache on the GPU)")
	}
	// INV-config-14 pins a DECLARED digest (64 lowercase hex). ABSENT = not
	// pinned: mg3's own remote registries (runtime_serving/config/llm/
	// device-a-text.json) registered {model, context_tokens} with no digest — the
	// same registry-extras ruling as the relaxed model-size requirement. A
	// validator that rejected that shape would reject the original's own config.
	sha := ""
	if r.SHA256 != nil {
		if !isLowerHexSHA256(*r.SHA256) {
			return nil, newConfigError(field+".sha256", digestShapeMsg)
		}
		sha = *r.SHA256
	}
	p := &Profile{
		name:          name,
		model:         r.Model,
		contextTokens: *r.ContextTokens,
		gpuKV:         *r.GPUKV,
		sha256:        sha,
	}
	// Optional pairs: absent or null = not declared; a declared pair must be a
	// complete path+sha256 shape (valid-empty vs missing is a named gap each).
	if len(r.Binary) > 0 && string(r.Binary) != "null" {
		a, err := parseArtifact(field+".binary", r.Binary)
		if err != nil {
			return nil, err
		}
		p.binary = a
	}
	if len(r.MMProj) > 0 && string(r.MMProj) != "null" {
		a, err := parseArtifact(field+".mmproj", r.MMProj)
		if err != nil {
			return nil, err
		}
		p.mmproj = a
	}
	// INV-config-14: one digest pins ONE artifact. Two artifacts of one entry
	// sharing a digest means at least one pin binds the wrong bytes (the
	// copy-paste failure class) and is refused by name. Distinct profiles may
	// still pin the same artifact (same bytes, same pin).
	if err := rejectSharedDigests(field, p); err != nil {
		return nil, err
	}
	return p, nil
}

// rejectSharedDigests fails when one entry pins the same digest to two of its
// artifacts (INV-config-14).
func rejectSharedDigests(field string, p *Profile) error {
	seen := map[string]string{p.sha256: "model"}
	for _, pair := range []struct {
		label string
		a     *Artifact
	}{{"binary", p.binary}, {"mmproj", p.mmproj}} {
		if pair.a == nil {
			continue
		}
		if prev, dup := seen[pair.a.sha256]; dup {
			return newConfigError(field+"."+pair.label+".sha256",
				fmt.Sprintf("digest duplicates the digest of the %s artifact — each artifact needs its own pinned whole-file sha256 (INV-config-14)", prev))
		}
		seen[pair.a.sha256] = pair.label
	}
	return nil
}

// parseArtifact reads one binary/mmproj pair (INV-config-14): a closed
// path+sha256 shape, both required, the digest pinned whole-file.
func parseArtifact(field string, raw json.RawMessage) (*Artifact, error) {
	var r rawArtifact
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, newConfigError(field,
			fmt.Sprintf("must be an object with only recognized keys (path, sha256): %v", err))
	}
	if r.Path == "" {
		return nil, newConfigError(field+".path", "is required")
	}
	if r.SHA256 == nil {
		return nil, newConfigError(field+".sha256",
			"is required (the pinned whole-file digest, INV-config-14)")
	}
	if !isLowerHexSHA256(*r.SHA256) {
		return nil, newConfigError(field+".sha256", digestShapeMsg)
	}
	return &Artifact{path: r.Path, sha256: *r.SHA256}, nil
}
