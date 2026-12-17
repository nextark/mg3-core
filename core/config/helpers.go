package config

// firstNonEmpty returns the first non-empty string among its arguments.
func firstNonEmpty(parts ...string) string {
	for _, p := range parts {
		if p != "" {
			return p
		}
	}
	return ""
}

// firstNonZero returns the first positive integer among its arguments, or 0.
func firstNonZero(parts ...int) int {
	for _, p := range parts {
		if p > 0 {
			return p
		}
	}
	return 0
}

// sizeBytes returns the model size in bytes, preferring the explicit
// size_bytes field and falling back to size_mb (converted to bytes).
func sizeBytes(sizeBytes, sizeMB int64) int64 {
	if sizeBytes > 0 {
		return sizeBytes
	}
	return sizeMB * 1024 * 1024
}

// capabilityUniverse is the set of capabilities the loaded models provide.
// Every configured model provides chat and coding text capability; a model
// that is a vision model adds llm.vision and a multi-token-prediction model
// adds llm.mtp. A persona's required capabilities must all be in this set
// (INV-config-3/4).
func capabilityUniverse(models map[string]*Model) map[string]bool {
	u := map[string]bool{"llm.chat": true, "llm.coding": true}
	for _, m := range models {
		if m.Vision() {
			u["llm.vision"] = true
		}
		if m.MTP() {
			u["llm.mtp"] = true
		}
	}
	return u
}
