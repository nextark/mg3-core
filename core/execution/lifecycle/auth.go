package lifecycle

import (
	"fmt"
	"net/http"

	"github.com/nextark/mg3-core/core/config"
)

// Backend authentication parity with the retired stack (INV-config-9): the
// units serve with `--api-key-file <unit.api_key_file>` (their env file) and
// mg3's own HTTP clients authenticate to them EXACTLY the way
// the retired consumers do — `Authorization: Bearer <key>`, the header
// core/utils/backend_auth.py's backend_auth_headers sends (the worker's
// completions) and runtime_serving/tools/wait_for_http_ready.py sends (the
// backend readiness gate). llama-server accepts Bearer or x-api-key; the
// retired stack sends Bearer, so old consumers keep working unchanged and mg3
// sends the same.
//
// Failure is the NAMED class `backend_auth_failed:<model>` (AuthError) — a 401
// is surfaced, never swallowed into "not ready" or "no result": the model key
// is part of the class name so a mis-provisioned credential is attributable.

// AuthError is one backend authentication failure, named for its model
// (`backend_auth_failed:<model>: <detail>`). The detail never carries key
// content — only the path and the failed rule, or the backend's status code.
type AuthError struct {
	// Model is the runtime key (models.json id) the failure is attributed to.
	Model string
	// Detail is the exact gap (never key content).
	Detail string
}

// Error renders the named class.
func (e *AuthError) Error() string {
	return "backend_auth_failed:" + e.Model + ": " + e.Detail
}

// authFailed builds one named backend authentication failure.
func authFailed(model, format string, args ...any) *AuthError {
	return &AuthError{Model: model, Detail: fmt.Sprintf(format, args...)}
}

// IsAuthFailure reports whether err is the named backend authentication
// failure class and returns it.
func IsAuthFailure(err error) (*AuthError, bool) {
	a, ok := err.(*AuthError)
	return a, ok
}

// setBackendAuth attaches the backend credential to one request (the parity
// header above). keyFile == "" means the endpoint needs no credentials and
// nothing is attached. A key file that cannot produce a usable key is the
// named class above — never an unauthenticated request and never a silent
// fallback.
func setBackendAuth(req *http.Request, keyFile, model string) error {
	if keyFile == "" {
		return nil
	}
	key, err := config.ReadAPIKey(keyFile)
	if err != nil {
		return authFailed(model, "read the backend api key file: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return nil
}

// authStatus reports whether an HTTP status is the backend's credential
// refusal (the class above): 401 without/with a wrong key, 403 forbidden.
func authStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}
