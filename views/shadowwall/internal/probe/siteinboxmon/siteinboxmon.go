// Package siteinboxmon reads the shared-website mail-relay watcher state for
// the shadow wall (PLAN.md probe table), mirroring the old wall's
// core/monitor/shadow/_site_inbox.py: `systemctl show
// mg3-site-inbox-watcher.service -p LoadState -p ActiveState -p SubState
// -p UnitFileState -p Result`, with the legacy site-inbox-watcher.service
// fallback used only when the primary unit reports LoadState=not-found (the
// 2026-09-26 mg3-prefix rename window). It reports watcher availability
// only — mailbox content stays private — as one lane per wall lane label
// (SITE-B, SITE-C), each mirroring the reporting unit's raw state exactly the
// way _site_inbox.py emitted both lanes from one unit read.
package siteinboxmon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Watched unit names. Primary is the mg3-prefixed unit; Legacy is the
// pre-rename fallback consulted only when the primary is not-found.
const (
	PrimaryUnit = "mg3-site-inbox-watcher.service"
	LegacyUnit  = "site-inbox-watcher.service"
)

// Wall lane labels (the old wall's "SITE-B INBOX" / "SITE-C INBOX" metrics).
const (
	LaneSiteB = "SITE-B"
	LaneSiteC = "SITE-C"
)

// DefaultTimeout bounds one Fetch, matching the old probe budget
// (site_inbox_status ran under timeout=2 with _systemd_show timeout=2).
const DefaultTimeout = 2 * time.Second

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindCommandFailed: systemctl exited non-zero or could not run.
	KindCommandFailed ErrorKind = "command_failed"
	// KindTimeout: the bounded fetch ran out of time.
	KindTimeout ErrorKind = "timeout"
	// KindMalformed: the output answered none of the requested properties.
	KindMalformed ErrorKind = "malformed"
)

// Error is a typed siteinboxmon failure. Unit names which unit read failed.
type Error struct {
	Kind ErrorKind
	Op   string
	Unit string // unit being shown when the failure happened
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "siteinboxmon: " + e.Op + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "siteinboxmon: " + e.Op + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Lane is one mail-relay lane's raw watcher state. Name is the wall lane
// label; Unit is the unit that actually reported (the legacy unit during the
// rename window). State is the lowercased ActiveState, or "not-found" when
// LoadState=not-found, or "" when no usable LoadState was read; DisplayState
// holds the old wall's exact labels.
type Lane struct {
	Name     string // "SITE-B" or "SITE-C"
	Unit     string
	Found    bool // systemd knows the unit (LoadState present and not "not-found")
	State    string
	SubState string
	Enabled  bool // UnitFileState is "enabled" or "enabled-runtime"
	Result   string
}

// DisplayState maps the raw lane state to the old wall's rendered label,
// reproducing the precedence of _site_inbox.py:56-67 exactly:
// LoadState=not-found -> NOT INSTALLED; no usable LoadState -> UNKNOWN;
// ActiveState=active -> WATCHING (even with Result=failed); ActiveState or
// Result failed -> FAILED; everything else -> OFFLINE.
func (l Lane) DisplayState() string {
	switch {
	case l.State == "not-found":
		return "NOT INSTALLED"
	case !l.Found:
		return "UNKNOWN"
	case l.State == "active":
		return "WATCHING"
	case l.State == "failed" || l.Result == "failed":
		return "FAILED"
	default:
		return "OFFLINE"
	}
}

// Snapshot is one unit-read sample; both lanes mirror the same unit state.
type Snapshot struct {
	At    time.Time
	Lanes []Lane
}

// Runner executes a command and returns its stdout. Injectable for tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Collector reads the watcher state. Zero value is not usable; call New.
type Collector struct {
	// Unit is the primary watcher unit; default PrimaryUnit, seeded from
	// env MG3_SITE_INBOX_UNIT in New (the old _site_inbox.py override).
	Unit string
	// Legacy is the fallback unit used when the primary is not-found;
	// default LegacyUnit.
	Legacy string
	// Timeout bounds one Fetch; default 2s.
	Timeout time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
	// Run executes commands; default exec.CommandContext.
	Run Runner
}

// New returns a live collector with env-resolved defaults.
func New() *Collector {
	unit := os.Getenv("MG3_SITE_INBOX_UNIT")
	if unit == "" {
		unit = PrimaryUnit
	}
	return &Collector{
		Unit:    unit,
		Legacy:  LegacyUnit,
		Timeout: DefaultTimeout,
		Now:     time.Now,
	}
}

// Fetch runs the bounded unit reads. It never panics: failed or unparseable
// reads become typed errors (joined) while the snapshot still carries the
// best-known lanes so DisplayState reproduces the old wall's labels.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return &Snapshot{}, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	run := c.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		}
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}

	primary := c.Unit
	if primary == "" {
		primary = PrimaryUnit
	}
	legacy := c.Legacy
	if legacy == "" {
		legacy = LegacyUnit
	}

	var errs []error
	unit := primary
	st, err := showUnit(ctx, run, primary)
	if err != nil {
		errs = append(errs, err)
	}
	if st.loadState == "not-found" {
		// Rename window: report the legacy unit's real state instead of
		// claiming the relay is absent (_site_inbox.py:28-44).
		lst, lerr := showUnit(ctx, run, legacy)
		if lerr != nil {
			errs = append(errs, lerr)
		}
		if lst.loadState != "" && lst.loadState != "not-found" {
			st = lst
			unit = legacy
		}
	}

	snap := &Snapshot{
		At:    now,
		Lanes: []Lane{st.lane(LaneSiteB, unit), st.lane(LaneSiteC, unit)},
	}
	if len(errs) > 0 {
		return snap, errors.Join(errs...)
	}
	return snap, nil
}

// unitState is the leniently-parsed `systemctl show` property set.
type unitState struct {
	loadState     string
	activeState   string
	subState      string
	unitFileState string
	result        string
}

// lane renders the raw state as one wall lane.
func (u unitState) lane(name, unit string) Lane {
	l := Lane{Name: name, Unit: unit}
	switch {
	case u.loadState == "not-found":
		l.State = "not-found"
	case u.loadState == "":
		// No usable LoadState (garbage or failed read): unknown state.
	default:
		l.Found = true
		l.State = u.activeState
	}
	l.SubState = u.subState
	l.Enabled = u.unitFileState == "enabled" || u.unitFileState == "enabled-runtime"
	l.Result = u.result
	return l
}

// showProps are the requested `systemctl show` properties.
var showProps = map[string]bool{
	"LoadState":     true,
	"ActiveState":   true,
	"SubState":      true,
	"UnitFileState": true,
	"Result":        true,
}

// showUnit runs one bounded `systemctl show`. A failed or wholly unparseable
// read is a typed error and yields a zero unitState (-> UNKNOWN lanes).
func showUnit(ctx context.Context, run Runner, unit string) (unitState, error) {
	out, err := run(ctx, "systemctl", "show", unit,
		"-p", "LoadState", "-p", "ActiveState", "-p", "SubState", "-p", "UnitFileState", "-p", "Result")
	if err != nil {
		return unitState{}, &Error{Kind: commandKind(ctx, err), Op: "show " + unit, Unit: unit, Err: err}
	}
	props, answered := parseShow(string(out))
	if answered == 0 {
		return unitState{}, &Error{Kind: KindMalformed, Op: "show " + unit, Unit: unit, Err: errors.New("no unit properties in output")}
	}
	return unitState{
		loadState:     norm(props["LoadState"]),
		activeState:   norm(props["ActiveState"]),
		subState:      norm(props["SubState"]),
		unitFileState: norm(props["UnitFileState"]),
		result:        norm(props["Result"]),
	}, nil
}

// parseShow is lenient exactly like the old _systemd_show: lines without '='
// are skipped, keys split on the first '=', only requested properties kept.
// answered counts distinct requested keys present.
func parseShow(out string) (map[string]string, int) {
	props := make(map[string]string, len(showProps))
	answered := 0
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || !showProps[k] {
			continue
		}
		if _, dup := props[k]; !dup {
			answered++
		}
		props[k] = v
	}
	return props, answered
}

func norm(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

func commandKind(ctx context.Context, err error) ErrorKind {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return KindTimeout
	}
	return KindCommandFailed
}
