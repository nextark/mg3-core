// Package device is the kernel-owned device control seam (S2): the wire types,
// the control-wire protocol, and the composition seam through which a deployment
// injects its device-runtime adapters.
//
// The kernel never names a device pack. A device-runtime adapter (a remote
// device's control channel — its start/stop/status/select verbs and its
// physical-identity status body) is an implementation of DeviceControl that a
// deployment injects through ControlChannelFor. The types below are the wire
// shapes the kernel reads and writes; they are field-identical to what a device
// pack's client returns, so a pack satisfies the interfaces structurally
// without importing the kernel's internals.
//
// The control-wire protocol (Request/Response, the strict decoders, Client) is
// the contract between the kernel's host side and any device's control endpoint.
// Both ends speak this wire; the kernel ships the host side (Client over a
// Channel) and the wire grammar. A device pack supplies only its transport
// (how a request line reaches the device) — it never re-declares the wire types.
//
// Owner: core/execution/device.
package device

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// ProfileNameRE is the registered profile identity shape: a profile name is one
// alphanumeric-or-separator token of at most 64 characters. The switch
// transaction and the control wire both enforce it — an unregistered or
// malformed name is never selected blind.
var ProfileNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Status is the physical-identity status body a device reports: the running
// state, the currently loaded profile, the model artifact and context size the
// process owns, whether it is busy, and the process identity. State is exactly
// "ready" or "stopped" (a device that reports anything else is not positively
// idle). Busy is true while a job runs on the device.
type Status struct {
	State         string `json:"state"`
	Profile       string `json:"profile"`
	Model         string `json:"model,omitempty"`
	ContextTokens int    `json:"context_tokens,omitempty"`
	Busy          bool   `json:"busy"`
	PID           int    `json:"pid"`
	TaskID        *int   `json:"task_id,omitempty"`
}

// SaveReceipt is the KV-slot save receipt a transition produced (n_saved is an
// integer >= 0). A device that does not support KV save returns nil.
type SaveReceipt struct {
	NSaved   int    `json:"n_saved"`
	Filename string `json:"filename"`
}

// RestoreReceipt is the KV-slot restore receipt a transition produced (n_restored
// must be > 0 for a restore to count). A device that does not support KV restore
// returns nil.
type RestoreReceipt struct {
	NRestored int    `json:"n_restored"`
	Filename  string `json:"filename"`
}

// TransitionResult is the body of a device lifecycle verb (start/stop/select):
// the resulting status plus the KV receipts the transition produced.
type TransitionResult struct {
	Status
	KVSave    *SaveReceipt    `json:"kv_save,omitempty"`
	KVRestore *RestoreReceipt `json:"kv_restore,omitempty"`
}

// Lifecycle is the device's readiness evidence plus the closed action set it
// serves (the GET /lifecycle body).
type Lifecycle struct {
	Ready              bool     `json:"ready"`
	State              string   `json:"state"`
	Profile            string   `json:"profile"`
	Unit               string   `json:"unit"`
	PID                int      `json:"pid"`
	RegisteredProfiles []string `json:"registered_profiles"`
	Actions            []string `json:"actions"`
}

// ErrorBody is every non-2xx body: the exact reason, never a bare "invalid".
type ErrorBody struct {
	Error string `json:"error"`
}

// SwitchControl is the device control seam the switch transaction flips through.
// Narrow on purpose: the transaction reads status and selects profiles; start/
// stop and lifecycle are the recovery machinery's verbs (DeviceControl).
type SwitchControl interface {
	Status(ctx context.Context) (Status, error)
	Select(ctx context.Context, profile string) (TransitionResult, error)
}

// DeviceControl is the device control channel the wiring composes the switch
// transaction AND the recovery paths around: the transaction's Status/Select
// (SwitchControl) plus the lifecycle verbs the finished-owner terminal recovery
// gracefully closes and relaunches through.
type DeviceControl interface {
	SwitchControl
	Start(ctx context.Context) (TransitionResult, error)
	Stop(ctx context.Context) (TransitionResult, error)
}

// ControlChannelFor is the composition seam: for one registry entry, return the
// device control channel, or nil when the entry has no device control (a local
// model entry, an unwireable endpoint). The kernel calls this instead of naming
// a device pack; a deployment injects its own factory here.
//
// The factory returns nil for entries without a device channel. A non-nil
// error is a named failure (the composition fails by name — never a silent
// no-switcher).
type ControlChannelFor func(entry string) (DeviceControl, error)

// ---------------------------------------------------------------------------
// Control-wire protocol
//
// The wire is one typed request line per session ("GET /status",
// "POST /control/select/<name>"); the response is one HTTP/1.1 message with a
// strict Content-Length and a strict JSON body. Every body is strictly decoded
// (unknown fields refused) so a device that drifts from the contract is caught
// at the boundary, never silently mis-read.
// ---------------------------------------------------------------------------

// Request is one typed control request: a method and a path from the closed
// action set.
type Request struct {
	Method  string // GET or POST
	Path    string // /lifecycle, /status, /control/start, /control/stop, /control/select/<name>
	Profile string // set only for a select request
}

// String renders the forced-command request line.
func (r Request) String() string { return r.Method + " " + r.Path }

// ParseRequest parses a forced-command request line ("GET /status") or its
// argv spelling ("GET", "/status"). Anything outside the closed shape is
// refused here — the request never reaches the router untyped.
func ParseRequest(fields ...string) (Request, error) {
	var line string
	switch len(fields) {
	case 1:
		line = fields[0]
	case 2:
		line = fields[0] + " " + fields[1]
	default:
		return Request{}, fmt.Errorf("control request: want 1 or 2 fields, got %d", len(fields))
	}
	method, path, ok := strings.Cut(line, " ")
	if !ok {
		return Request{}, fmt.Errorf("control request %q is not a request line", line)
	}
	if strings.ContainsAny(path, " \t\r\n") {
		return Request{}, fmt.Errorf("control request %q: path carries whitespace", line)
	}
	req := Request{Method: method, Path: path}
	switch {
	case method == "GET" && path == "/lifecycle":
	case method == "GET" && path == "/status":
	case method == "POST" && path == "/control/start":
	case method == "POST" && path == "/control/stop":
	case method == "POST" && strings.HasPrefix(path, "/control/select/"):
		name := strings.TrimPrefix(path, "/control/select/")
		if !ProfileNameRE.MatchString(name) {
			return Request{}, fmt.Errorf("control request %q: profile name %q is outside the registered identity shape", line, name)
		}
		req.Profile = name
	default:
		return Request{}, fmt.Errorf("control request %q is not in the closed action set", line)
	}
	return req, nil
}

// Response is one typed control response: an HTTP status and a JSON body.
type Response struct {
	Status int
	Body   []byte
}

// Encode writes the response as one HTTP/1.1 message.
func (r Response) Encode(w io.Writer) error {
	text := "OK"
	if r.Status != 200 {
		text = httpStatusText(r.Status)
	}
	if _, err := fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		r.Status, text, len(r.Body)); err != nil {
		return err
	}
	_, err := w.Write(r.Body)
	return err
}

// DecodeResponse parses one HTTP/1.1 response message strictly: a status
// line, Content-Length, and the body. The body is kept raw; typed decoding is
// the caller's (strict).
func DecodeResponse(r io.Reader) (Response, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return Response{}, err
	}
	head, body, ok := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !ok {
		return Response{}, fmt.Errorf("control response: no header/body separator")
	}
	lines := strings.Split(string(head), "\r\n")
	fields := strings.Fields(lines[0])
	if len(fields) < 2 || fields[0] != "HTTP/1.1" {
		return Response{}, fmt.Errorf("control response: malformed status line %q", lines[0])
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return Response{}, fmt.Errorf("control response: malformed status code %q", fields[1])
	}
	length := -1
	for _, h := range lines[1:] {
		name, value, _ := strings.Cut(h, ":")
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 {
				return Response{}, fmt.Errorf("control response: malformed Content-Length")
			}
		}
	}
	if length != len(body) {
		return Response{}, fmt.Errorf("control response: body length %d does not match Content-Length %d", len(body), length)
	}
	return Response{Status: status, Body: body}, nil
}

func httpStatusText(code int) string {
	switch code {
	case 400:
		return "Bad Request"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 409:
		return "Conflict"
	case 500:
		return "Internal Server Error"
	}
	return "Status"
}

// Channel carries one request line to the device and returns the raw stdout
// of the forced command. A device pack's transport implements this; tests
// inject a fake.
type Channel interface {
	Do(ctx context.Context, requestLine string) ([]byte, error)
}

// Client is the typed control client: the kernel's host side of the wire. It
// runs one typed request per Channel session and strictly validates each
// response. A device pack supplies only the Channel (its transport); the
// Client's verbs and the wire grammar are the kernel's.
type Client struct {
	Ch Channel
}

// Status runs GET /status and strictly validates the body.
func (c Client) Status(ctx context.Context) (Status, error) {
	raw, err := c.do(ctx, "GET /status")
	if err != nil {
		return Status{}, err
	}
	return DecodeStatus(raw)
}

// Lifecycle runs GET /lifecycle and strictly validates the body.
func (c Client) Lifecycle(ctx context.Context) (Lifecycle, error) {
	raw, err := c.do(ctx, "GET /lifecycle")
	if err != nil {
		return Lifecycle{}, err
	}
	return DecodeLifecycle(raw)
}

// Start runs POST /control/start.
func (c Client) Start(ctx context.Context) (TransitionResult, error) {
	return c.transition(ctx, "POST /control/start")
}

// Stop runs POST /control/stop.
func (c Client) Stop(ctx context.Context) (TransitionResult, error) {
	return c.transition(ctx, "POST /control/stop")
}

// Select runs POST /control/select/<profile>.
func (c Client) Select(ctx context.Context, profile string) (TransitionResult, error) {
	req, err := ParseRequest("POST /control/select/" + profile)
	if err != nil {
		return TransitionResult{}, err
	}
	return c.transition(ctx, req.String())
}

func (c Client) transition(ctx context.Context, line string) (TransitionResult, error) {
	raw, err := c.do(ctx, line)
	if err != nil {
		return TransitionResult{}, err
	}
	return DecodeTransitionResult(raw)
}

// do runs one request line and separates the typed error bodies of non-2xx
// responses from transport failures. A 2xx body is returned raw for the typed
// decoder; anything else surfaces the device's exact reason.
func (c Client) do(ctx context.Context, line string) ([]byte, error) {
	stdout, err := c.Ch.Do(ctx, line)
	if err != nil {
		return nil, err
	}
	resp, err := DecodeResponse(bytes.NewReader(stdout))
	if err != nil {
		return nil, fmt.Errorf("control response %q: %w", line, err)
	}
	if resp.Status < 200 || resp.Status > 299 {
		body, derr := DecodeError(resp.Body)
		if derr != nil {
			return nil, fmt.Errorf("control response %q: HTTP %d with unreadable body: %v", line, resp.Status, derr)
		}
		return nil, fmt.Errorf("control response %q: HTTP %d: %s", line, resp.Status, body.Error)
	}
	return resp.Body, nil
}

// StrictBody validates and re-encodes a typed body for a response. Bodies the
// router emits must themselves decode strictly — the wire shape is a closed
// contract in both directions.
func StrictBody(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	switch v.(type) {
	case Status:
		_, err = DecodeStatus(raw)
	case TransitionResult:
		_, err = DecodeTransitionResult(raw)
	case Lifecycle:
		_, err = DecodeLifecycle(raw)
	case ErrorBody:
		_, err = DecodeError(raw)
	case SaveReceipt:
		var s SaveReceipt
		err = decodeStrict(raw, &s)
		if err == nil && (s.NSaved < 0 || s.Filename == "") {
			err = fmt.Errorf("kv_save receipt is malformed")
		}
	case RestoreReceipt:
		var rr RestoreReceipt
		err = decodeStrict(raw, &rr)
		if err == nil && (rr.NRestored <= 0 || rr.Filename == "") {
			err = fmt.Errorf("kv_restore receipt is malformed")
		}
	default:
		err = fmt.Errorf("no closed body shape for %T", v)
	}
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// DecodeStatus strictly decodes a Status body: a dict whose state is
// ready|stopped, plus the typed fields.
func DecodeStatus(raw []byte) (Status, error) {
	var s Status
	if err := decodeStrict(raw, &s); err != nil {
		return Status{}, err
	}
	if s.State != "ready" && s.State != "stopped" {
		return Status{}, fmt.Errorf("status body: state %q is not ready|stopped", s.State)
	}
	if s.Profile == "" {
		return Status{}, fmt.Errorf("status body: profile is empty")
	}
	if s.PID < 0 {
		return Status{}, fmt.Errorf("status body: pid %d is negative", s.PID)
	}
	if s.State == "ready" {
		if s.Model == "" || s.ContextTokens <= 0 {
			return Status{}, fmt.Errorf("status body: ready state without model/context identity")
		}
	}
	return s, nil
}

// DecodeTransitionResult strictly decodes a transition body and validates the
// receipt shapes (n_saved >= 0; n_restored > 0 when a restore is claimed).
func DecodeTransitionResult(raw []byte) (TransitionResult, error) {
	var t TransitionResult
	if err := decodeStrict(raw, &t); err != nil {
		return TransitionResult{}, err
	}
	if _, err := DecodeStatus(mustReencode(t.Status)); err != nil {
		return TransitionResult{}, err
	}
	if t.KVSave != nil && (t.KVSave.NSaved < 0 || t.KVSave.Filename == "") {
		return TransitionResult{}, fmt.Errorf("kv_save receipt is malformed: %+v", *t.KVSave)
	}
	if t.KVRestore != nil && (t.KVRestore.NRestored <= 0 || t.KVRestore.Filename == "") {
		return TransitionResult{}, fmt.Errorf("kv_restore receipt is malformed: %+v", *t.KVRestore)
	}
	return t, nil
}

// DecodeLifecycle strictly decodes a lifecycle body.
func DecodeLifecycle(raw []byte) (Lifecycle, error) {
	var l Lifecycle
	if err := decodeStrict(raw, &l); err != nil {
		return Lifecycle{}, err
	}
	if l.State != "ready" && l.State != "stopped" {
		return Lifecycle{}, fmt.Errorf("lifecycle body: state %q is not ready|stopped", l.State)
	}
	return l, nil
}

// DecodeError strictly decodes an error body.
func DecodeError(raw []byte) (ErrorBody, error) {
	var e ErrorBody
	if err := decodeStrict(raw, &e); err != nil {
		return ErrorBody{}, err
	}
	if e.Error == "" {
		return ErrorBody{}, fmt.Errorf("error body is empty")
	}
	return e, nil
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing JSON after body")
	}
	return nil
}

func mustReencode(s Status) []byte {
	raw, _ := json.Marshal(s)
	return raw
}