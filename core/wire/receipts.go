package wire

// Receipt is the gateway's response body for an admission decision.
//
// Success:
//
//	{"status":"accepted","lease":{...}}
//	// or, for idempotent replays:
//	{"status":"accepted","idempotent":true}
//
// Failure:
//
//	{"status":"rejected","error":{"code":"admission_failed",...,"upstream_code":<int>}}
//
// The shape is documented in docs/contracts/gateway.md.
type Receipt struct {
	Status     string     `json:"status"`
	ID         string     `json:"id,omitempty"`
	Lease      *Lease     `json:"lease,omitempty"`
	Idempotent bool       `json:"idempotent,omitempty"`
	Error      *ErrorBody `json:"error,omitempty"`
}

// Receipt statuses.
const (
	ReceiptAccepted = "accepted"
	ReceiptRejected = "rejected"
)

// ErrorBody is the standard error envelope inside a rejected Receipt.
type ErrorBody struct {
	// Code is the gateway-level classification. The contract enumerates a
	// subset; other codes are accepted verbatim.
	Code string `json:"code"`
	// Message is a human-readable description.
	Message string `json:"message"`
	// Severity is advisory.
	Severity string `json:"severity,omitempty"`
	// UpstreamCode carries the originating system's status integer (e.g. an
	// HTTP status) when the error came from upstream. Zero means not set.
	UpstreamCode int `json:"upstream_code,omitempty"`
}

// AdmissionFailed builds the canonical rejection for a lease that the arbiter
// refused.
func AdmissionFailed(id, refusalReason, message string, upstreamCode int) *Receipt {
	return &Receipt{
		Status: ReceiptRejected,
		ID:     id,
		Error: &ErrorBody{
			Code:         codeAdmissionFailed,
			Message:      message,
			UpstreamCode: upstreamCode,
		},
	}
}

// codeAdmissionFailed is the error code for a refused lease.
const codeAdmissionFailed = "admission_failed"

// BodyParts are the optional fields of a receipt body beyond status. They are
// validated together (exactly one of Lease / Idempotent / Error must be set
// for a Receipt), but represented as a plain struct so serialization round-trips
// the documented shapes.
type BodyParts struct {
	Lease      *Lease
	Idempotent bool
	HasError   bool
}

// parts summarizes which result field a Receipt carries.
func (r Receipt) parts() BodyParts {
	p := BodyParts{}
	switch {
	case r.Lease != nil:
		p.Lease = r.Lease
	case r.Idempotent:
		p.Idempotent = true
	case r.Error != nil:
		p.HasError = true
	}
	return p
}

// Validate checks that a Receipt has exactly one result payload and that its
// sub-parts (Lease, Error) are internally consistent.
//
// It returns a *WireError describing the first problem found, or nil.
func (r Receipt) Validate() error {
	parts := r.parts()
	count := 0
	if parts.Lease != nil {
		count++
	}
	if parts.Idempotent {
		count++
	}
	if parts.HasError {
		count++
	}
	if count == 0 {
		return NewWireError("invalid_receipt", "receipt must carry a lease, an idempotent flag, or an error", severityHigh)
	}
	if count > 1 {
		return NewWireError("invalid_receipt", "receipt must carry exactly one of lease, idempotent, or error", severityHigh)
	}
	if parts.Lease != nil {
		if err := parts.Lease.Validate(); err != nil {
			return err
		}
	}
	if parts.HasError {
		if r.Error.Code == "" {
			return NewWireError("invalid_receipt", "error body must have a code", severityHigh)
		}
	}
	return nil
}

// Validate checks that a Lease is internally consistent.
func (l Lease) Validate() error {
	switch l.State {
	case LeaseAccepted:
		if l.LeaseTTL <= 0 {
			return NewWireError("invalid_lease", "accepted lease must carry a positive lease_ttl_secs", severityHigh)
		}
	case LeaseRefused:
		if l.Refusal == nil {
			return NewWireError("invalid_lease", "refused lease must carry a refusal", severityHigh)
		}
	case LeaseYielded:
		if l.Yield == nil {
			return NewWireError("invalid_lease", "yielded lease must carry a yield", severityHigh)
		}
	default:
		return NewWireError("invalid_lease", "lease state must be one of accepted, refused, yielded", severityHigh)
	}
	if l.ID == "" {
		return NewWireError("invalid_lease", "lease must carry an id", severityHigh)
	}
	return nil
}

// validateErrorBody checks an ErrorBody is well-formed.
func (e ErrorBody) validate() error {
	if e.Code == "" {
		return NewWireError("invalid_error", "error body must have a code", severityHigh)
	}
	return nil
}
