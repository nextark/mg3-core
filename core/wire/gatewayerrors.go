package wire

import (
	"strings"
)

// INV-gateway-7: the public error of a rejected enqueue is the stable v1 value
// `admission_failed`, unchanged across releases. The precise rejection rides
// `upstream_code`, sanitized to lowercase ascii alphanumeric, `_` and `-`, at
// most 64 characters. This file (owner: core/wire) is the single place the
// stable code and the sanitizer live, so no other packet re-declares them.
//
// The stable code is a string; the precise upstream_code is a STRING here too
// (the gateway contract's admission rejection carries the precise rejection
// text, e.g. `scoped_job_identity_conflict`, not an integer — see
// docs/contracts/gateway.md). The older lease refusal path (receipts.go) still
// carries an integer upstream_code; the two envelopes are intentionally
// different and coexist.

// CodeAdmissionFailed is the stable v1 public error code for a rejected
// enqueue. It never changes across releases.
const CodeAdmissionFailed = "admission_failed"

// UpstreamSanitize restricts a precise rejection code to lowercase ascii
// alphanumeric characters plus `_` and `-`, at most 64 characters long. Every
// other character is dropped; ascii letters are lowercased. A code longer than
// 64 characters is truncated, never truncated in the middle of a run silently
// beyond the cap. It is the INV-gateway-7 sanitizer.
func UpstreamSanitize(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'A' && r <= 'Z':
			r = r - 'A' + 'a' // lowercase ascii letter
			fallthrough
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			if b.Len() >= 64 {
				return b.String() // cap reached; drop the rest
			}
			b.WriteRune(r)
		default:
			// drop: anything not in the sanitized charset
		}
	}
	return b.String()
}

// AdmissionError is the gateway's rejection envelope for a rejected enqueue
// (INV-gateway-7). Code is always the stable `admission_failed`; upstream_code
// carries the sanitized precise rejection; Message is documentation only.
type AdmissionError struct {
	// Code is the stable public code: always CodeAdmissionFailed.
	Code string `json:"code"`
	// UpstreamCode is the sanitized precise rejection (INV-gateway-7).
	UpstreamCode string `json:"upstream_code"`
	// Message is a human-readable description.
	Message string `json:"message"`
}

// NewAdmissionFailed builds the canonical admission rejection. The precise code
// is sanitized (INV-gateway-7) and the stable public code is pinned.
func NewAdmissionFailed(upstreamPrecise string) *AdmissionError {
	return &AdmissionError{
		Code:         CodeAdmissionFailed,
		UpstreamCode: UpstreamSanitize(upstreamPrecise),
		Message:      "public-stable; precise code on upstream_code",
	}
}

// Error implements the error interface using the human-readable message.
func (e *AdmissionError) Error() string { return e.Message }
