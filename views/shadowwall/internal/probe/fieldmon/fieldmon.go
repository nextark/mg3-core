// Package fieldmon reads the field field state for the shadow-wall: which
// field components run (VM, capture, web UI, phone auto-attach, VNC watchdog,
// reverse tunnel) from `pgrep -af 'field|scrcpy|x11vnc|qemu.*field'`, plus the
// web-UI reachability probe against http://127.0.0.1:7070/. Mirrors the old
// wall's _field.py flags. Read-only: pgrep + one bounded GET, never POST.
package fieldmon

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindCommandFailed: pgrep exited abnormally or could not run.
	KindCommandFailed ErrorKind = "command_failed"
	// KindTimeout: the bounded fetch ran out of time.
	KindTimeout ErrorKind = "timeout"
)

// Error is a typed fieldmon failure. UI reachability is snapshot state, not an
// error — see Snapshot.UI.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "fieldmon: " + e.Op + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "fieldmon: " + e.Op + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Components is which field field components are running right now.
type Components struct {
	VM              bool // qemu-system guest with field
	Capture         bool // field-vm-capture.py
	WebUI           bool // field-webui.py
	PhoneAutoAttach bool // field-phone-autoattach.sh
	VNCWatchdog     bool // field-x11vnc-watchdog.sh
	Tunnel          bool // ssh reverse tunnel carrying the gateway port
}

// UI is the web-UI probe state. Reachable means an HTTP response arrived
// (401/404 still prove the service is up); Err holds the transport error
// when not reachable.
type UI struct {
	Reachable  bool
	StatusCode int
	Err        error
}

// Snapshot is one bounded field sample.
type Snapshot struct {
	At           time.Time
	Components   Components
	ProcessCount int // filtered pgrep matches
	UI           UI
}

// pgrepPattern is the old wall's process pattern.
const pgrepPattern = `field|scrcpy|x11vnc|qemu.*field`

// DefaultUIURL is the field web UI.
const DefaultUIURL = "http://127.0.0.1:7070/"

// Runner executes a command and returns its stdout. Injectable for tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Collector samples the field state. Zero value is not usable; call New.
type Collector struct {
	// UIURL; default http://127.0.0.1:7070/.
	UIURL string
	// Run executes pgrep; default exec.CommandContext.
	Run Runner
	// Client for the UI probe; default a client bounded by Timeout.
	Client *http.Client
	// Timeout bounds one Fetch; default 2s (old probe budget).
	Timeout time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
}

// New returns a live collector.
func New() *Collector {
	return &Collector{
		UIURL:   DefaultUIURL,
		Timeout: 2 * time.Second,
		Now:     time.Now,
	}
}

// Fetch samples pgrep and the web-UI probe. pgrep failure is a typed error;
// UI unreachability is recorded in Snapshot.UI (the reachability IS the
// signal). It never panics.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}

	snap := &Snapshot{At: now}

	run := c.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		}
	}
	raw, err := run(ctx, "pgrep", "-af", pgrepPattern)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// pgrep exit 1: no processes matched — a valid empty sample.
			raw = nil
		} else {
			kind := KindCommandFailed
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				kind = KindTimeout
			}
			return nil, &Error{Kind: kind, Op: "run pgrep", Err: err}
		}
	}
	lines := processLines(string(raw))
	snap.ProcessCount = len(lines)
	snap.Components = classifyComponents(lines)

	uiURL := c.UIURL
	if uiURL == "" {
		uiURL = DefaultUIURL
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	snap.UI = probeUI(ctx, client, uiURL)
	return snap, nil
}

// processLines drops the noise lines pgrep emits for its own invocation
// (the same filter the old wall used) and blank lines.
func processLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, "pgrep -af") || strings.Contains(line, "zsh -c") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// classifyComponents mirrors the old _field.py proc_flags.
func classifyComponents(lines []string) Components {
	var f Components
	for _, ln := range lines {
		switch {
		case strings.Contains(ln, "field-vm-capture.py"):
			f.Capture = true
		case strings.Contains(ln, "field-webui.py"):
			f.WebUI = true
		case strings.Contains(ln, "field-phone-autoattach.sh"):
			f.PhoneAutoAttach = true
		case strings.Contains(ln, "field-x11vnc-watchdog.sh"):
			f.VNCWatchdog = true
		}
		if strings.Contains(ln, "qemu-system") && strings.Contains(ln, "field") {
			f.VM = true
		}
		if isReverseTunnel(ln) {
			f.Tunnel = true
		}
	}
	return f
}

// isReverseTunnel reports an ssh reverse tunnel carrying the gateway port
// (the old "proxy" flag): the retired proxy's job moved to
// field-vm-tunnel, whose exec'd ssh is only visible as "ssh".
func isReverseTunnel(line string) bool {
	if strings.Contains(line, "field-vm-tunnel") || strings.Contains(line, ":9090:127.0.0.1:9090") {
		return true
	}
	return strings.Contains(line, "ssh") && strings.Contains(line, " -R ") && strings.Contains(line, ":9090")
}

// probeUI does one bounded GET (the outer Fetch context bounds it). Any HTTP
// response counts as reachable (401/404 prove the UI is up); transport
// failures are recorded, not fatal.
func probeUI(ctx context.Context, client *http.Client, url string) UI {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return UI{Err: err}
	}
	resp, err := client.Do(req)
	if err != nil {
		return UI{Err: err}
	}
	defer resp.Body.Close()
	return UI{Reachable: true, StatusCode: resp.StatusCode}
}
