package config

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// Endpoint is the loopback endpoint a local model's unit serves (CO-14: every
// local model names its `unit`, unit.go; no model runs as a child of
// mg3-execution, so there is no launch argv): the facts the shared backend
// clients read — the probe and completion URLs and the credential.
//
// `api_key_file` names the backend API key file whose first usable line is
// the key (ReadAPIKey — the `--api-key-file` file format: one key per line,
// `#` comments). Its shape is validated at parse WHEN PRESENT (timing ruling
// 2026-10-27 — shape-when-present): a present but non-regular or
// world-accessible file fails the load naming it, while an ABSENT file never
// fails the config load — the named failure is deferred to where the
// credential is consumed (ReadAPIKey/openKeyFile at the client read). mg3's
// own HTTP clients send `Authorization: Bearer <key>` (the retired consumers'
// header, core/utils/backend_auth.py's backend_auth_headers).
type Endpoint struct {
	// Host is the loopback address the unit binds (127.0.0.1, ::1 or
	// localhost; anything else fails validation).
	Host string
	// Port is the unit's HTTP port (unique across models.json, 1..65535).
	Port int
	// APIKeyFile is the backend API key file mg3's probe/completion clients
	// read to send `Authorization: Bearer <key>`. Empty = the backend needs no
	// credentials and the clients send none.
	APIKeyFile string
}

// loopbackHosts are the only bind addresses a unit may name: mg3's clients
// reach local models over loopback only.
var loopbackHosts = map[string]bool{
	"127.0.0.1": true,
	"::1":       true,
	"localhost": true,
}

// keyFileOthersMask is the "others" permission nibble a backend key file must
// not carry: the deployed shape is a root-created, serving-plane-group file
// (owner+group only), so any world access is a mis-provisioned secret.
const keyFileOthersMask = 0o007

// unwrapModels accepts either the bare entry container or the whole
// models.json file: a top-level `models` wrapper (the deployed nested shape,
// the same handling as the registry's parseFile) is unwrapped to its entry
// container. Every other top-level object is treated as the flat entry form.
func unwrapModels(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || raw[0] != '{' {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	if v, ok := obj["models"]; ok && len(v) > 0 && (v[0] == '[' || v[0] == '{') {
		return v
	}
	return raw
}

// openKeyFile opens the backend API key file and proves its SHAPE (the
// `api_key_file` rule, INV-config-9): a regular file (a directory or device is
// not a key file), not accessible to "others" (keyFileOthersMask — the
// deployed root-created, serving-plane-group shape), and openable for reading
// (an unreadable file is named, never silently treated as "no credentials").
// The caller owns the returned handle. The CONTENT is never read here and
// never appears in any error: the path and the failed rule are the message.
func openKeyFile(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("key file %s is not a regular file", path)
	}
	if st.Mode().Perm()&keyFileOthersMask != 0 {
		f.Close()
		return nil, fmt.Errorf("key file %s is accessible to others (mode %04o)",
			path, st.Mode().Perm())
	}
	return f, nil
}

// CheckAPIKeyFile validates the key file's shape without reading its content
// (openKeyFile): the proof that a credential is provisioned correctly
// (INV-config-9). The parse calls it only when the file is present
// (checkAPIKeyFileWhenPresent — the timing ruling); the client read path
// proves the same shape through openKeyFile when the credential is actually
// used.
func CheckAPIKeyFile(path string) error {
	f, err := openKeyFile(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// checkAPIKeyFileWhenPresent is the parse-time shape gate (INV-config-9's
// api_key_file rule, shape-when-present): CheckAPIKeyFile when the file
// exists; an ABSENT file is not a parse failure — its named failure comes at
// the client read (ReadAPIKey/openKeyFile), which fails
// named at start. Any other stat failure is named here, never swallowed.
func checkAPIKeyFileWhenPresent(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // absent defers its named failure to the read paths
		}
		return fmt.Errorf("key file %s: %w", path, err)
	}
	// SHAPE via metadata only — the parse-time check never opens the key: the
	// service account owns it (0600) and config validation runs as the
	// operator. Readability is proven by openKeyFile at
	// the client read, in the process that actually consumes the credential.
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("key file %s: not a regular file (shape: a plain file)", path)
	}
	if perm := fi.Mode().Perm(); perm&0o007 != 0 {
		return fmt.Errorf("key file %s: others-bits set (%04o) — a credential must not be accessible to others", path, perm)
	}
	return nil
}

// ReadAPIKey reads the backend API key from one `--api-key-file` format file
// (INV-config-9): one key per line, `#` comments — the FIRST usable line is
// the key (the retired stack's read_backend_key semantics,
// core/utils/backend_auth.py). The shape checks run first (openKeyFile), a
// file with no usable line is a named failure (never an empty credential),
// and the key content is returned to the caller only — it is never formatted
// into an error or a log line.
func ReadAPIKey(path string) (string, error) {
	f, err := openKeyFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("key file %s: %w", path, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line, nil
	}
	return "", fmt.Errorf("key file %s carries no usable key line", path)
}
