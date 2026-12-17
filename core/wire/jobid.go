package wire

import "strings"

// Job-id scope sanitization (the live surface of this file).
//
// 2026-10-29 wiring-audit decision: the INV-gateway-5 scoped-family parser
// (JobID / ParseJobID / String / JobIDFragmentLen) was deleted — its family
// path died with the 2026-10-28 operator ruling and it had no production
// caller left (the queue's derivation owns the `<scope>-<64 hex>` mint and
// carries its own fragment length). SanitizeJobScope STAYS: the prepared-slot
// mint (core/control/queue/prepared.go) folds caller labels into job-id
// scopes with it.

// SanitizeJobScope normalizes a raw scope string for use in a job-id scope
// position. It trims surrounding whitespace and lowercases ASCII letters.
//
// It rejects if the result is empty, longer than 64 characters, or contains a
// character outside [a-z0-9-] (which would make the canonical scoped form
// unparseable), or if it begins/ends with a hyphen or contains '--'.
func SanitizeJobScope(raw string) (string, error) {
	scope := strings.ToLower(strings.TrimSpace(raw))
	if scope == "" {
		return "", NewWireError("invalid_scope", "scope must not be empty", severityLow)
	}
	if len(scope) > 64 {
		return "", NewWireError("invalid_scope", "scope must be 64 characters or fewer", severityLow)
	}
	for i := 0; i < len(scope); i++ {
		c := scope[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return "", NewWireError("invalid_scope", "scope may contain only lowercase letters, digits and hyphens", severityLow)
	}
	if strings.HasPrefix(scope, "-") || strings.HasSuffix(scope, "-") || strings.Contains(scope, "--") {
		return "", NewWireError("invalid_scope", "scope must not begin or end with a hyphen or contain '--'", severityLow)
	}
	return scope, nil
}
