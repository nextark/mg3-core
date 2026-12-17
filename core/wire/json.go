package wire

import "encoding/json"

// MarshalJSON for Lease enforces the "one result field" contract on output:
// only the field matching State is emitted. This keeps serialized bytes aligned
// with the documented contract shapes and prevents a lease from leaking an
// unrelated payload.
func (l Lease) MarshalJSON() ([]byte, error) {
	type alias struct {
		ID       string   `json:"id"`
		State    string   `json:"state"`
		LeaseTTL int      `json:"lease_ttl_secs,omitempty"`
		Refusal  *Refusal `json:"refusal,omitempty"`
		Yield    *Yield   `json:"yield,omitempty"`
	}
	a := alias{ID: l.ID, State: l.State}
	switch l.State {
	case LeaseAccepted:
		a.LeaseTTL = l.LeaseTTL
	case LeaseRefused:
		a.Refusal = l.Refusal
	case LeaseYielded:
		a.Yield = l.Yield
	}
	return json.Marshal(a)
}

// MarshalJSON for Receipt drops empty result fields so the output is exactly
// the documented success/failure envelope.
func (r Receipt) MarshalJSON() ([]byte, error) {
	type alias struct {
		Status     string     `json:"status"`
		ID         string     `json:"id,omitempty"`
		Lease      *Lease     `json:"lease,omitempty"`
		Idempotent bool       `json:"idempotent,omitempty"`
		Error      *ErrorBody `json:"error,omitempty"`
	}
	a := alias{Status: r.Status, ID: r.ID}
	p := r.parts()
	switch {
	case p.Lease != nil:
		a.Lease = r.Lease
	case p.Idempotent:
		a.Idempotent = true
	case p.HasError:
		a.Error = r.Error
	}
	return json.Marshal(a)
}

// MarshalJSON for ErrorBody drops the upstream_code field when zero, matching
// the documented envelope (upstream_code present only when set).
func (e ErrorBody) MarshalJSON() ([]byte, error) {
	type alias struct {
		Code         string `json:"code"`
		Message      string `json:"message"`
		Severity     string `json:"severity,omitempty"`
		UpstreamCode int    `json:"upstream_code,omitempty"`
	}
	return json.Marshal(alias{Code: e.Code, Message: e.Message, Severity: e.Severity, UpstreamCode: e.UpstreamCode})
}

// UnmarshalJSON for Lease validates the state enum on the way in. It counts
// unknown fields and reports them, so a malformed state is a counted error
// rather than a silently dropped one.
func (l *Lease) UnmarshalJSON(data []byte) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}

	knownKeys := map[string]bool{"id": true, "state": true, "lease_ttl_secs": true, "refusal": true, "yield": true}
	unknown := 0
	for k := range obj {
		if !knownKeys[k] {
			unknown++
		}
	}

	l.ID = stringField(obj, "id")
	l.State = stringField(obj, "state")
	l.LeaseTTL = intField(obj, "lease_ttl_secs")
	l.Refusal = refusalField(obj, "refusal")
	l.Yield = yieldField(obj, "yield")

	switch l.State {
	case LeaseAccepted, LeaseRefused, LeaseYielded:
	default:
		return NewWireError("invalid_lease_state", "lease state must be one of accepted, refused, yielded", severityHigh)
	}
	if unknown > 0 {
		return Errorf("invalid_lease_unknown_field",
			"lease carried %d unknown field(s)", unknown)
	}
	return nil
}

// stringField extracts a string value for key from a decoded JSON object.
func stringField(obj map[string]json.RawMessage, key string) string {
	raw, ok := obj[key]
	if !ok {
		return ""
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// intField extracts an int value for key from a decoded JSON object.
func intField(obj map[string]json.RawMessage, key string) int {
	raw, ok := obj[key]
	if !ok {
		return 0
	}
	var n int
	_ = json.Unmarshal(raw, &n)
	return n
}

// refusalField extracts a Refusal for key from a decoded JSON object.
func refusalField(obj map[string]json.RawMessage, key string) *Refusal {
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	var r Refusal
	_ = json.Unmarshal(raw, &r)
	return &r
}

// yieldField extracts a Yield for key from a decoded JSON object.
func yieldField(obj map[string]json.RawMessage, key string) *Yield {
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	var y Yield
	_ = json.Unmarshal(raw, &y)
	return &y
}
