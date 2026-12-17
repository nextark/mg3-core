package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Load reads models.json, cards.json and personas.json from dir, validates
// them against the frozen schema (docs/contracts/config-registry.md) and
// returns the validated registry. Every failure names the exact gap
// (INV-config-4).
//
// The three files carry the physical and routing identity the scheduler needs;
// code references personas and capabilities only, never a model name or a card
// number (INV-config-5). A file whose schema version is present and wrong is
// rejected loudly (INV-config-4 applied to the version field). The schema is
// strict: the pre-rename roles.json shape is rejected by name (see
// TestOldShapeRejected).
func Load(dir string) (*Registry, error) {
	r := &Registry{
		models:      map[string]*Model{},
		cards:       map[string]*Card{},
		personas:    map[string]*Persona{},
		unknownKeys: map[string]bool{},
	}

	r.slots = map[string]*Slot{}

	version := ""
	versionSet := false

	names := []struct{ file, kind string }{
		{"models.json", "models"},
		{"cards.json", "cards"},
		{"personas.json", "personas"},
	}
	var queue json.RawMessage
	var slots json.RawMessage
	var execution json.RawMessage
	var modelsEntry json.RawMessage
	var host json.RawMessage
	var render json.RawMessage

	for _, n := range names {
		raw, err := os.ReadFile(filepath.Join(dir, n.file))
		if err != nil {
			return nil, newConfigError(n.file, fmt.Sprintf("cannot read: %v", err))
		}
		ver, hasVer, unknown, entry, q, sl, ex, err := parseFile(n.file, raw)
		if err != nil {
			return nil, err
		}
		r.unknownTopLevel += len(unknown)
		for _, k := range unknown {
			r.unknownKeys[k] = true
		}
		if hasVer {
			if versionSet && ver != version {
				return nil, newConfigError(n.file,
					fmt.Sprintf("mixed schema versions %q and %q", version, ver))
			}
			version = ver
			versionSet = true
		}
		// Adopt a queue block only when the file actually carries one, so a
		// block named in any one file isn't clobbered by a later file that
		// carries none (INV-queue-6: the band wait windows are read from
		// whichever file carries them, whatever its order).
		if len(q) > 0 {
			queue = q
		}
		// Adopt a slots block only when the file actually carries one, so a
		// block named in any one file isn't clobbered by a later file that
		// carries none (mirror of the queue/subjects adoption above).
		if len(sl) > 0 {
			slots = sl
		}
		// Adopt an execution block only when the file actually carries one
		// (INV-config-15; the same whichever-file-carries-it rule).
		if len(ex) > 0 {
			execution = ex
		}
		// The host block (INV-arbiter-13), same whichever-file-carries-it rule.
		if h := topLevelBlock(raw, "host"); len(h) > 0 {
			host = h
		}
		// The render executors (QUEUE_PLAN C.1), same rule.
		if rb := topLevelBlock(raw, "render"); len(rb) > 0 {
			render = rb
		}

		if err := r.loadNamed(n.kind, entry); err != nil {
			return nil, err
		}
		if n.kind == "models" {
			modelsEntry = entry
		}
	}

	// The version check fires on a mismatched, PRESENT version. An absent
	// version (the deployment's files) is accepted.
	if versionSet && version != SchemaVersion {
		return nil, newConfigError("version",
			fmt.Sprintf("expected %q, file carries %q", SchemaVersion, version))
	}

	if err := r.loadSlots(slots); err != nil {
		return nil, err
	}
	if err := r.validate(queue); err != nil {
		return nil, err
	}
	// INV-config-9 is enforced at install: the models file's unit specs are
	// validated before Load returns (grammar, loopback host, port range and
	// uniqueness across all entries), so a bad config fails at load, not at the
	// first request. It runs after the structural checks so an entry-level gap
	// keeps naming its own field first.
	units, err := ParseManagedUnits(modelsEntry)
	if err != nil {
		return nil, err
	}
	r.units = units
	r.deriveResidentUnits()
	if err := r.validateHoldsCards(); err != nil {
		return nil, err
	}
	if err := r.validateHostRAM(); err != nil {
		return nil, err
	}
	if err := r.loadHostBlock(host); err != nil {
		return nil, err
	}
	if err := r.loadRenderBlock(render); err != nil {
		return nil, err
	}
	// INV-system-5's wake vocabulary (INV-config-5): the launcher registry's
	// registered profile NAMES (launchers.go). Absent = no vocabulary; the
	// argv knobs and their neutral-sampler load rules are host supervision's
	// (ParseLaunchers) and are not re-read here.
	if err := r.loadLauncherNames(dir); err != nil {
		return nil, err
	}
	if windows, err := parseBandWait(queue); err != nil {
		return nil, err
	} else {
		r.bandWait = windows
	}
	// The R1 "his chat" list (docs/BATCH_RELEASE_PLAN.md item 1, R6): the
	// persona names whose requests count as INTERACTIVE. Absent = none listed
	// (only a session makes a request interactive) — the R2 fail-safe
	// direction. A present value must be an array of persona names; a bad one
	// fails the load naming the field.
	if personas, err := parseInteractivePersonas(queue); err != nil {
		return nil, err
	} else {
		r.interactivePersonas = personas
	}
	// The P0 root-lane allowlist (operator 2026-12-14, INV-queue-3 as amended):
	// the persona names whose requests may DECLARE priority 0 — the operator's
	// own interactive lane. Absent = none listed (a declared 0 is Admit's named
	// refusal). A present value must be an array of persona names; a bad one
	// fails the load naming the field.
	if personas, err := parseRootLanePersonas(queue); err != nil {
		return nil, err
	} else {
		r.rootLanePersonas = personas
	}
	// The job wall-clock bound (INV-config-13): validated at load like the
	// band wait windows; a bad value fails the load naming the field.
	if wallClock, err := parseJobWallClock(queue); err != nil {
		return nil, err
	} else {
		r.jobWallClock = wallClock
	}
	// The queue-block policy knobs (INV-config-11 as amended): the pending-
	// observation hold (INV-execution-16), the doomed-source circuit breaker
	// pair (INV-queue-18) and the accept-then-fail entry breaker pair
	// (INV-queue-25). Each is validated at load naming its field.
	if hold, err := parseObservationHold(queue); err != nil {
		return nil, err
	} else {
		r.observationHold = hold
	}
	if consecutive, err := parseSourceBreakerConsecutive(queue); err != nil {
		return nil, err
	} else {
		r.sourceBreakerConsecutive = consecutive
	}
	if breakerHold, err := parseSourceBreakerHold(queue); err != nil {
		return nil, err
	} else {
		r.sourceBreakerHold = breakerHold
	}
	if consecutive, err := parseEntryBreakerConsecutive(queue); err != nil {
		return nil, err
	} else {
		r.entryBreakerConsecutive = consecutive
	}
	if entryHold, err := parseEntryBreakerHold(queue); err != nil {
		return nil, err
	} else {
		r.entryBreakerHold = entryHold
	}
	if alarm, err := parseIdleWithWorkAlarm(queue); err != nil {
		return nil, err
	} else {
		r.idleWithWorkAlarm = alarm
	}
	if limit, err := parseLaunchRetryLimit(queue); err != nil {
		return nil, err
	} else {
		r.launchRetryLimit = limit
	}
	// The execution-block policy knobs (INV-config-15): the named-demand
	// preemption bound (INV-execution-18) and the cooperative-cancel
	// confirmation budget (D2). Same fail-closed load boundary.
	if preempt, err := parseDemandPreemption(execution); err != nil {
		return nil, err
	} else {
		r.demandPreemption = preempt
	}
	if cancelBudget, err := parseCancelAbortBudget(execution); err != nil {
		return nil, err
	} else {
		r.cancelAbortBudget = cancelBudget
	}
	return r, nil
}

// parseNamed decodes a JSON value that is either an array of entries or an
// object mapping an id to an entry, into a slice of T.
//
// Array form (the deployed registry): each element carries its own id. Object
// form (the contract illustration): each element is decoded with the id left
// empty and setID names it from the map key.
func decodeNamed[T any](raw json.RawMessage, decodeE func(json.RawMessage) (T, error), setID func(*T, string)) ([]T, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, newConfigError("data", "entries must be a JSON array or object")
		}
		out := make([]T, 0, len(arr))
		for _, el := range arr {
			t, err := decodeE(el)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, newConfigError("data", "entries must be a JSON array or object")
	}
	out := make([]T, 0, len(obj))
	for key, el := range obj {
		t, err := decodeE(el)
		if err != nil {
			return nil, err
		}
		setID(&t, key)
		out = append(out, t)
	}
	return out, nil
}

// reservedFileKeys are the top-level keys of a registry file that are never an
// entry id: the entry wrappers and the separate structures (queue / slots /
// execution / host / render; subjects is refused by name in parseFile).
var reservedFileKeys = map[string]struct{}{
	"queue": {}, "subjects": {}, "slots": {}, "execution": {}, "host": {}, "render": {},
	"models": {}, "cards": {}, "personas": {},
}

// ReservedFileKey reports whether a registry file's top-level key is reserved
// (a wrapper, a separate structure, or metadata — metadataKeyPrefix) rather
// than an entry id. It is the one owner of that set: parseFile reads it, and a
// consumer that enumerates a deployed file's entry ids calls it instead of
// keeping a mirror.
func ReservedFileKey(k string) bool {
	_, ok := reservedFileKeys[k]
	return ok || isMetadataKey(k)
}

// parseFile splits one file's top level into its version, its entry container,
// the optional queue / slots / execution blocks, and the unknown top-level
// keys. The entry container is a single raw value (an array in nested form, an
// object in flat form) ready for decodeNamed.
//
// The registry may nest entries under a models/cards/personas wrapper (the
// deployed shape) or carry them at the top level under their ids (the contract
// shape). Either way every top-level key is recognized as metadata
// (metadataKeyPrefix, metadata.go), a wrapper, a separate structure (queue/
// slots/execution), or an entry; anything else is counted as unknown
// (INV-config: counted, not dropped).
func parseFile(name string, raw json.RawMessage) (version string, hasVersion bool,
	unknown []string, entry json.RawMessage, queue json.RawMessage,
	slots json.RawMessage, execution json.RawMessage, err error) {

	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false, nil, nil, nil, nil, nil, newConfigError(name, "must be a JSON object")
	}

	// The subjects registry was removed by the 2026-10-28 operator ruling (no
	// authentication). A file still carrying the block is rejected BY NAME —
	// the strict-schema idiom (never silently dropped, never misread as an
	// entry): delete the block, there is nothing to migrate.
	if _, ok := m["subjects"]; ok {
		return "", false, nil, nil, nil, nil, nil,
			newConfigError(name+".subjects",
				"the subjects registry was removed (operator ruling 2026-10-28: no authentication); delete the block")
	}

	if v, ok := m["version"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return "", false, nil, nil, nil, nil, nil,
				newConfigError(name+".version", "must be a string")
		}
		version, hasVersion = s, true
	}

	if q, ok := m["queue"]; ok {
		queue = q
	}
	if sl, ok := m["slots"]; ok {
		slots = sl
	}
	if ex, ok := m["execution"]; ok {
		execution = ex
	}

	nested := false
	for _, k := range []string{"models", "cards", "personas"} {
		if _, ok := m[k]; ok {
			nested = true
			break
		}
	}

	if nested {
		for _, k := range []string{"models", "cards", "personas"} {
			if v, ok := m[k]; ok {
				entry = v
				break
			}
		}
	} else {
		entries := map[string]json.RawMessage{}
		for k := range m {
			if ReservedFileKey(k) {
				continue
			}
			entries[k] = m[k]
		}
		if len(entries) > 0 {
			b, merr := json.Marshal(entries)
			if merr != nil {
				return "", false, nil, nil, nil, nil, nil,
					newConfigError(name, "cannot encode entries")
			}
			entry = b
		}
	}

	for k := range m {
		if ReservedFileKey(k) {
			continue
		}
		if !nested {
			continue
		}
		unknown = append(unknown, k)
	}
	sort.Strings(unknown)

	return version, hasVersion, unknown, entry, queue, slots, execution, nil
}

// loadNamed decodes one file's entry container into the registry map for that
// kind. The map key is the entry id (from the element in array form, or the
// map key in object form).
func (r *Registry) loadNamed(kind string, entry json.RawMessage) error {
	switch kind {
	case "models": // mg3-idiom: dispatch on the registry document's own container key (decoded config data, not a wire enum) owner=config
		list, err := decodeNamed(entry, decodeModel, (*Model).setID)
		if err != nil {
			return err
		}
		for i := range list {
			r.models[list[i].ID()] = &list[i]
		}
	case "cards": // mg3-idiom: dispatch on the registry document's own container key (decoded config data, not a wire enum) owner=config
		list, err := decodeNamed(entry, decodeCard, (*Card).setID)
		if err != nil {
			return err
		}
		for i := range list {
			r.cards[list[i].ID()] = &list[i]
		}
	case "personas": // mg3-idiom: dispatch on the registry document's own container key (decoded config data, not a wire enum) owner=config
		list, err := decodeNamed(entry, decodePersona, (*Persona).setID)
		if err != nil {
			return err
		}
		for i := range list {
			r.personas[list[i].Name()] = &list[i]
		}
	default:
		return newConfigError(kind, "unknown entry kind")
	}
	return nil
}
