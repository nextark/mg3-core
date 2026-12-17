package config

import "strings"

// Reserved registry metadata keys (the entry-container documentation
// convention).
//
// An entry-container key that begins with metadataKeyPrefix is REGISTRY
// METADATA — the deployed config files carry `_comment` documentation blocks
// beside their entries — and is never a model entry, a card, a persona or a
// unit spec. Metadata keys are comments, not specs: every entry-container
// reader ignores them (the INV-config-4 "unknown keys are counted" discipline
// applies to real keys; metadata is not unknown and is never counted).
//
// The rule is defined ONCE, here, and used by every reader that walks an entry
// container:
//
//   - parseFile (load.go) — the config.Load entry point;
//   - ParseManagedUnits (unit.go) — the one named unit-spec reader
//     (INV-config-6/9), which receives the models.json bytes verbatim from
//     the execution composition and must accept the deployed `_comment`
//     blocks without any boundary workaround (it skips them in the entry
//     container and inside a unit object).
//
// Everything OUTSIDE this convention stays strict: a non-reserved key must be
// a real entry or the parse fails naming it. The prefix is the whole rule —
// there is deliberately no "looks like a comment" heuristic and no value
// sniffing, so an unknown key can never hide from validation by carrying a
// string value (the failure mode the deleted launch-input adapter had).
const metadataKeyPrefix = "_"

// isMetadataKey reports whether an entry-container key is reserved registry
// metadata (metadataKeyPrefix).
func isMetadataKey(key string) bool {
	return strings.HasPrefix(key, metadataKeyPrefix)
}
