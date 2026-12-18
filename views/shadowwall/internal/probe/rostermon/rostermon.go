// Package rostermon carries the ROSTER coder roster across the account boundary,
// in two halves. The socket is ROSTER's full control API and belongs to the
// operator's account, so the wall never holds it: Collector (socket client,
// mirroring the old wall's producer runtime/roster_agents.py: one
// newline-delimited JSON "session.snapshot" request, one response line, then a
// sanitized projection) runs in the operator's mg3-shadowwall-roster user unit,
// which publishes the projection to a status file (status.go); Reader is the
// wall's side of that file. Failures are typed so the wall can mark the pane
// stale; nothing ever panics.
package rostermon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnavailable: connect/read failed (socket down, EOF, IO).
	KindUnavailable ErrorKind = "unavailable"
	// KindTimeout: the bounded fetch ran out of time.
	KindTimeout ErrorKind = "timeout"
	// KindProtocol: the response was not a ROSTER session snapshot.
	KindProtocol ErrorKind = "protocol"
	// KindTooLarge: the response exceeded MaxResponseBytes.
	KindTooLarge ErrorKind = "too_large"
	// KindStale: the status file's publisher stopped publishing.
	KindStale ErrorKind = "stale"
)

// Error is a typed rostermon failure. Kind is stable for callers; Err carries
// the underlying cause for errors.Is/As.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "rostermon: " + e.Op + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "rostermon: " + e.Op + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Status is a coder session state, clamped to the old wall's vocabulary.
type Status string

const (
	StatusWorking Status = "working"
	StatusIdle    Status = "idle"
	StatusBlocked Status = "blocked"
	StatusDone    Status = "done"
	StatusUnknown Status = "unknown"
)

// Agent is one sanitized roster row. Key is an opaque stable hash (never a
// raw workspace/tab id); Workspace is the sanitized label of the ROSTER
// workspace it runs in; Session is the sanitized display label.
type Agent struct {
	Key       string `json:"key"`
	Agent     string `json:"agent"`
	Workspace string `json:"workspace"`
	Status    Status `json:"status"`
	Session   string `json:"session"`
	Focused   bool   `json:"focused"`
	Sequence  int    `json:"sequence"`
}

// Snapshot is one sanitized roster sample.
type Snapshot struct {
	At     time.Time `json:"at"`
	Agents []Agent   `json:"agents"`
}

const defaultSocketPath = "/run/user/1000/roster.sock"

// Collector talks to the ROSTER socket. Zero value is not usable; call New.
type Collector struct {
	// SocketPath; default from MG3_SHADOW_ROSTER_SOCKET or
	// /run/user/1000/roster.sock.
	SocketPath string
	// Timeout bounds connect+request+response; default 1s (old wall budget).
	Timeout time.Duration
	// MaxResponseBytes caps the response line; default 256 KiB.
	MaxResponseBytes int
	// Now stamps the sample; default time.Now.
	Now func() time.Time
	// Dial overrides the unix dialer (tests may substitute; nil = net dial).
	Dial func(ctx context.Context, path string) (net.Conn, error)
}

// New returns a live collector against the default socket.
func New() *Collector {
	path := os.Getenv("MG3_SHADOW_ROSTER_SOCKET")
	if path == "" {
		path = defaultSocketPath
	}
	return &Collector{
		SocketPath:       path,
		Timeout:          time.Second,
		MaxResponseBytes: 256 << 10,
		Now:              time.Now,
	}
}

const requestLine = `{"id":"mg3-shadow-snapshot","method":"session.snapshot","params":{}}` + "\n"

// Fetch performs exactly one snapshot request (the old producer's wire
// behaviour) and returns the sanitized roster. Any failure is typed; a
// protocol error never yields a partial roster.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = time.Second
	}
	path := c.SocketPath
	if path == "" {
		path = defaultSocketPath
	}
	maxResp := c.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = 256 << 10
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dial := c.Dial
	if dial == nil {
		dial = func(ctx context.Context, path string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	}
	conn, err := dial(ctx, path)
	if err != nil {
		kind := KindUnavailable
		if errors.Is(err, context.DeadlineExceeded) {
			kind = KindTimeout
		}
		return nil, &Error{Kind: kind, Op: "connect " + path, Err: err}
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(requestLine)); err != nil {
		return nil, &Error{Kind: classifyIO(err), Op: "write request", Err: err}
	}

	raw, err := readResponseLine(conn, maxResp)
	if err != nil {
		return nil, err
	}

	agents, err := projectAgents(raw)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	return &Snapshot{At: now, Agents: agents}, nil
}

func classifyIO(err error) ErrorKind {
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return KindTimeout
	}
	return KindUnavailable
}

// readResponseLine reads up to the first newline like the old producer
// (whole response when EOF comes first), bounded by maxResp.
func readResponseLine(conn net.Conn, maxResp int) ([]byte, error) {
	reader := bufio.NewReaderSize(conn, 64<<10)
	var buf []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > maxResp {
			return nil, &Error{Kind: KindTooLarge, Op: "read response", Err: errors.New("response exceeds cap")}
		}
		if err == nil {
			break // newline found
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			break // EOF-terminated response, as the old code accepted
		}
		return nil, &Error{Kind: classifyIO(err), Op: "read response", Err: err}
	}
	buf = trimFirstLine(buf)
	if len(buf) == 0 {
		return nil, &Error{Kind: KindProtocol, Op: "read response", Err: errors.New("empty response")}
	}
	return buf, nil
}

func trimFirstLine(buf []byte) []byte {
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		buf = buf[:i]
	}
	return []byte(strings.TrimSpace(string(buf)))
}

// --- projection (mirrors roster_agents.project_snapshot) ---

var (
	safeTextRe = regexp.MustCompile(`[^A-Z0-9 %.:,_+?!#&'()\[\]>=-]+`)
	pathTextRe = regexp.MustCompile(`(?i)(?:^|[\s=:])/(?:HOME|OPT|ROOT|SRV|TMP|VAR|ETC|USR)(?:/|\s|$)`)
)

func cleanText(value any, limit int, fallback string) string {
	text := stringify(value)
	text = strings.ReplaceAll(text, "\u2192", ">")
	text = strings.ReplaceAll(text, "->", ">")
	text = strings.ToUpper(text)
	text = safeTextRe.ReplaceAllString(text, " ")
	text = strings.Join(strings.Fields(text), " ")
	if limit >= 0 && len(text) > limit {
		text = text[:limit]
	}
	text = strings.TrimRight(text, " ")
	if text == "" {
		return fallback
	}
	return text
}

// stringify renders JSON scalars the way Python's str() fed them to clean();
// containers are not display text and become "".
func stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return ""
	}
}

// truthy mirrors Python's `value or ""` falsy handling on row fields.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	case bool:
		return t
	case float64:
		return t != 0
	default:
		return true
	}
}

func sessionLabel(row map[string]any, agent string) string {
	explicitRaw := stringify(firstValue(row, "name", "title"))
	explicit := ""
	if !pathTextRe.MatchString(explicitRaw) {
		explicit = cleanText(explicitRaw, 56, "")
	}
	if explicit != "" {
		return explicit
	}
	terminalRaw := stringify(firstValue(row, "terminal_title_stripped"))
	terminal := ""
	if !pathTextRe.MatchString(terminalRaw) {
		terminal = cleanText(terminalRaw, 64, "")
	}
	if agent == "OPENCODE" && strings.HasPrefix(terminal, "OC ") {
		terminal = strings.TrimLeft(terminal[len("OC "):], "|/- ")
	}
	// A title that only names the tool says nothing about the session.
	if terminal == "" || terminal == agent {
		return agent + " SESSION"
	}
	if len(terminal) > 56 {
		terminal = terminal[:56]
	}
	return terminal
}

func firstValue(row map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := row[k]; ok && truthy(v) {
			return v
		}
	}
	return nil
}

// opaqueKey mirrors the old sha256(agent:workspace_id:tab_id:pane_id)[:16].
func opaqueKey(row map[string]any, agent string) string {
	parts := make([]string, 0, 3)
	for _, k := range []string{"workspace_id", "tab_id", "pane_id"} {
		parts = append(parts, stringify(row[k]))
	}
	sum := sha256.Sum256([]byte(agent + ":" + strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])[:16]
}

func clampStatus(row map[string]any) Status {
	s := strings.ToLower(strings.TrimSpace(stringify(row["agent_status"])))
	if s == "" {
		s = "unknown"
	}
	switch Status(s) {
	case StatusWorking, StatusIdle, StatusBlocked, StatusDone:
		return Status(s)
	default:
		return StatusUnknown
	}
}

func sequenceOf(row map[string]any) int {
	switch v := row["state_change_seq"].(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func focusedOf(row map[string]any) bool {
	switch v := row["focused"].(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return false
}

// projectAgents validates the response envelope and builds the roster: one
// sanitized row per agent, with its workspace's label joined on.
func projectAgents(raw []byte) ([]Agent, error) {
	var payload struct {
		Result *struct {
			Type     string `json:"type"`
			Snapshot *struct {
				Workspaces []struct {
					ID    string `json:"workspace_id"`
					Label string `json:"label"`
				} `json:"workspaces"`
				Agents []json.RawMessage `json:"agents"`
			} `json:"snapshot"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &Error{Kind: KindProtocol, Op: "decode response", Err: err}
	}
	result := payload.Result
	if result == nil || result.Type != "session_snapshot" {
		return nil, &Error{Kind: KindProtocol, Op: "decode response", Err: errors.New("not a ROSTER session snapshot")}
	}
	if result.Snapshot == nil {
		return nil, &Error{Kind: KindProtocol, Op: "decode response", Err: errors.New("missing ROSTER snapshot")}
	}
	if result.Snapshot.Agents == nil {
		return nil, &Error{Kind: KindProtocol, Op: "decode response", Err: errors.New("missing ROSTER agents")}
	}

	workspaces := make(map[string]string, len(result.Snapshot.Workspaces))
	for _, w := range result.Snapshot.Workspaces {
		if !pathTextRe.MatchString(w.Label) {
			workspaces[w.ID] = cleanText(w.Label, 24, "")
		}
	}
	agents := make([]Agent, 0, len(result.Snapshot.Agents))
	for _, one := range result.Snapshot.Agents {
		var row map[string]any
		if err := json.Unmarshal(one, &row); err != nil {
			continue // tolerate odd rows like the old producer
		}
		agent := cleanText(firstValue(row, "display_agent", "agent"), 18, "")
		if agent == "" {
			continue
		}
		agents = append(agents, Agent{
			Key:       opaqueKey(row, agent),
			Agent:     agent,
			Workspace: workspaces[stringify(row["workspace_id"])],
			Status:    clampStatus(row),
			Session:   sessionLabel(row, agent),
			Focused:   focusedOf(row),
			Sequence:  sequenceOf(row),
		})
	}
	return agents, nil
}
