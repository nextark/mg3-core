// Package adapt is the shadow-wall's pure probe→schema adapter layer: one
// mapping function per collector snapshot type into the typed contract in
// internal/state (schema.go). It performs no I/O and never touches a clock —
// ages are derived only from collector sample stamps (Snapshot.At), and
// freshness stamping stays the store's job (store-side at publish time).
//
// Mapping rules (see the per-file tables):
//   - pointer optionals (gpumon *float64/*int64) map to zero values;
//   - collector MiB fields become schema bytes (× 1024 × 1024);
//   - every enum input is clamped: unknown/empty maps to the documented
//     neutral value and is covered by a test;
//   - valid-empty input (a fresh sample with no rows) maps to a valid-empty
//     result — never a fabricated placeholder. "Never published" is a
//     freshness fact (DomainFreshness.LastOK zero) and is not representable
//     in the mapped values.
package adapt

// clampFloat maps a rate/age metric to its non-negative, non-NaN part.
func clampFloat(v float64) float64 {
	if v != v || v < 0 {
		return 0
	}
	return v
}
