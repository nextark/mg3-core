package wire

import "fmt"

// WireError is the single error type produced and consumed by this package.
//
// It records what failed (code), a human-readable message, and optional
// severity. Severity is advisory: callers decide how to act on it, so a
// caller that only reads code still gets correct behaviour.
type WireError struct {
	// Code identifies the failure class for callers and tests. It is the
	// stable part of the contract; the message is documentation only.
	Code string `json:"code"`
	// Message is a human-readable description. Never sent to a client verbatim
	// unless the caller sanitizes it.
	Message string `json:"message"`
	// Severity is one of severityLow / severityHigh. Optional; zero value
	// (severityUnknown) means the caller has not classified it.
	Severity string `json:"severity,omitempty"`
	// cause is the underlying error when one exists (a read error's net
	// error), kept so errors.Is sees a deadline expiry through the code.
	cause error
}

// Unwrap returns the underlying error (nil when none).
func (e *WireError) Unwrap() error { return e.cause }

// Severity levels. The two meaningful values are severityLow and severityHigh;
// anything else (including the zero value) is treated as unclassified.
const (
	severityLow     = "low"
	severityHigh    = "high"
	severityUnknown = "unknown"
)

func (e *WireError) Error() string { return e.Message }

// NewWireError builds a WireError with a severity. It is the only constructor
// tests should need for positive-path construction.
func NewWireError(code, message, severity string) *WireError {
	return &WireError{Code: code, Message: message, Severity: severity}
}

// SeverityOf normalizes a severity string to one of severityLow, severityHigh,
// or severityUnknown. Empty or unrecognized values map to severityUnknown.
func SeverityOf(s string) string {
	switch s {
	case severityLow:
		return severityLow
	case severityHigh:
		return severityHigh
	default:
		return severityUnknown
	}
}

// severityLevel maps a severity string to an ordinal 0 (unclassified) / 1 (low)
// / 2 (high) for tests.
func severityLevel(s string) int {
	switch SeverityOf(s) {
	case severityHigh:
		return 2
	case severityLow:
		return 1
	default:
		return 0
	}
}

// Errorf is a convenience for building a WireError from a format string.
func Errorf(code, format string, args ...interface{}) *WireError {
	return &WireError{Code: code, Message: fmt.Sprintf(format, args...)}
}
