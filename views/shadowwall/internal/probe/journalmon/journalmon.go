// Package journalmon classifies host incidents from the kernel journal and
// lists failed systemd units, mirroring the old wall's host_incidents.py:
// `journalctl -k -b <n> -n 300 --no-pager -o short-unix` lines are classified
// into typed incidents (panic/oops/lockup/OOM/GPU Xid/storage I/O) with
// content-derived stable ids, deduplicated, severity-sorted and bounded.
// `systemctl list-units --failed` names the failed units and `systemctl show`
// says what each one is, so a consumer judges a unit by its facts, not its name.
package journalmon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindCommandFailed: journalctl/systemctl exited non-zero or could not run.
	KindCommandFailed ErrorKind = "command_failed"
	// KindTimeout: the bounded fetch ran out of time.
	KindTimeout ErrorKind = "timeout"
)

// Error is a typed journalmon failure. Command names which command failed.
type Error struct {
	Kind    ErrorKind
	Op      string
	Command string // "journalctl" or "systemctl"
	Err     error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "journalmon: " + e.Op + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "journalmon: " + e.Op + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Kind is the incident class.
type Kind string

const (
	KindKernelPanic Kind = "kernel_panic"
	KindKernelOops  Kind = "kernel_oops"
	KindLockup      Kind = "lockup"
	KindOOM         Kind = "oom"
	KindGPUXid      Kind = "gpu_xid"
	KindStorageIO   Kind = "storage_io"
)

// Severity is the wall's incident severity.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
)

// Incident is one classified journal event. ID is a content-derived stable
// hash (kind, boot, raw line); Count aggregates duplicate lines.
type Incident struct {
	ID         string
	Kind       Kind
	Severity   Severity
	OccurredAt time.Time
	Boot       string // boot label ("current", "previous", or the selector)
	Display    string
	Action     string
	Count      int
}

// FailedUnit is one failed systemd unit and what systemd says about it. Known
// is false when `systemctl show` could not say: the unit is still failed.
type FailedUnit struct {
	Name        string
	Known       bool
	Type        string // oneshot, simple, ...
	Result      string // exit-code, timeout, ...
	TriggeredBy string // the timer that fires it ('' = none)
	FailedAt    time.Time
}

// Snapshot is one bounded incident sample.
type Snapshot struct {
	At          time.Time
	Events      []Incident // deduplicated, critical first then newest, bounded
	FailedUnits []FailedUnit
}

// Runner executes a command and returns its stdout. Injectable for tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Collector samples the journal and unit state. Zero value is not usable;
// call New.
type Collector struct {
	// Boot is the journalctl -b selector; default "0" (current boot).
	Boot string
	// JournalLines is the -n bound; default 300 (the old wall's window).
	JournalLines int
	// MaxEvents bounds the incident list; default 32 (old MAX_EVENTS).
	MaxEvents int
	// Timeout bounds one Fetch; default 3s (old journalctl budget).
	Timeout time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
	// Run executes commands; default exec.CommandContext.
	Run Runner
}

// New returns a live collector for the current boot.
func New() *Collector {
	return &Collector{
		Boot:         "0",
		JournalLines: 300,
		MaxEvents:    32,
		Timeout:      3 * time.Second,
		Now:          time.Now,
	}
}

// bootLabel maps a journalctl selector to the display label the way the old
// producer did ("0" -> current, "-1" -> previous).
func bootLabel(selector string) string {
	switch selector {
	case "0":
		return "current"
	case "-1":
		return "previous"
	default:
		return selector
	}
}

// Fetch runs both bounded reads. Failures are typed and joined; a partial
// snapshot is returned alongside them. It never panics.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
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

	boot := c.Boot
	if boot == "" {
		boot = "0"
	}
	lines := c.JournalLines
	if lines <= 0 {
		lines = 300
	}
	maxEvents := c.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 32
	}

	snap := &Snapshot{At: now}

	raw, err := run(ctx, "journalctl", "-k", "-b", boot, "-n", strconv.Itoa(lines), "--no-pager", "-o", "short-unix")
	var errs []error
	if err != nil {
		errs = append(errs, &Error{Kind: commandKind(ctx, err), Op: "run journalctl", Command: "journalctl", Err: err})
	} else {
		label := bootLabel(boot)
		var events []Incident
		for _, line := range strings.Split(string(raw), "\n") {
			if inc := classifyLine(line, label, now); inc != nil {
				events = append(events, *inc)
			}
		}
		snap.Events = finalize(events, maxEvents)
	}

	unitOut, err := run(ctx, "systemctl", "list-units", "--failed", "--no-pager", "--no-legend")
	if err != nil {
		errs = append(errs, &Error{Kind: commandKind(ctx, err), Op: "run systemctl", Command: "systemctl", Err: err})
	} else {
		names := parseFailedUnits(string(unitOut))
		snap.FailedUnits = unitsOf(names)
		if len(names) > 0 {
			args := append([]string{"show", "--no-pager", "--timestamp=unix",
				"-p", "Id,Type,Result,TriggeredBy,StateChangeTimestamp"}, names...)
			showOut, err := run(ctx, "systemctl", args...)
			if err != nil {
				errs = append(errs, &Error{Kind: commandKind(ctx, err), Op: "run systemctl show", Command: "systemctl", Err: err})
			} else {
				applyUnitFacts(snap.FailedUnits, string(showOut))
			}
		}
	}

	if len(errs) > 0 {
		return snap, errors.Join(errs...)
	}
	return snap, nil
}

func commandKind(ctx context.Context, err error) ErrorKind {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return KindTimeout
	}
	return KindCommandFailed
}

// --- classification (mirrors host_incidents.py) ---

var rules = []struct {
	kind     Kind
	severity Severity
	pattern  *regexp.Regexp
	display  string
	action   string
}{
	{KindKernelPanic, SeverityCritical, regexp.MustCompile(`(?i)kernel panic`), "KERNEL PANIC", "CHECK PREVIOUS BOOT JOURNAL"},
	{KindKernelOops, SeverityCritical, regexp.MustCompile(`(?i)\boops:|general protection fault|unable to handle kernel`), "KERNEL OOPS", "CHECK KERNEL JOURNAL"},
	{KindLockup, SeverityCritical, regexp.MustCompile(`(?i)soft lockup|hard lockup|watchdog: bug`), "KERNEL LOCKUP", "CHECK KERNEL JOURNAL"},
	{KindOOM, SeverityWarning, regexp.MustCompile(`(?i)out of memory:|oom-kill:|killed process \d+`), "HOST OOM", "CHECK OOM WATCHER"},
	{KindStorageIO, SeverityCritical, regexp.MustCompile(`(?i)buffer i/o error|blk_update_request.*i/o error|ext4-fs error|xfs.*corruption`), "STORAGE I/O FAILURE", "CHECK DISK AND JOURNAL"},
}

var xidRe = regexp.MustCompile(`(?i)\b(?:nvrm:\s*)?xid\s*\(?[^)]*\)?\s*[:,]?\s*(\d+)`)

// lostGPUXids are Xid codes meaning the GPU fell off the bus.
var lostGPUXids = map[int]bool{79: true, 154: true}

// eventID is the old producer's content-derived id: sha256(kind\0boot\0line).
func eventID(kind Kind, boot, line string) string {
	sum := sha256.Sum256([]byte(string(kind) + "\x00" + boot + "\x00" + line))
	return hex.EncodeToString(sum[:])[:16]
}

// lineTimestamp reads the short-unix epoch prefix ("sec.frac"); unparsable
// lines fall back to the sample time (never an error).
func lineTimestamp(line string, fallback time.Time) time.Time {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return fallback
	}
	whole, frac, _ := strings.Cut(fields[0], ".")
	sec, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return fallback
	}
	var nsec int64
	if frac != "" {
		if len(frac) > 9 {
			frac = frac[:9]
		}
		digits := frac + strings.Repeat("0", 9-len(frac))
		if n, err := strconv.ParseInt(digits, 10, 64); err == nil {
			nsec = n
		}
	}
	return time.Unix(sec, nsec)
}

// classifyLine turns one journal line into an incident, or nil.
func classifyLine(line, boot string, now time.Time) *Incident {
	if strings.TrimSpace(line) == "" {
		return nil
	}
	occurred := lineTimestamp(line, now)

	if m := xidRe.FindStringSubmatch(line); m != nil {
		code, err := strconv.Atoi(m[1])
		if err != nil {
			return nil
		}
		lost := lostGPUXids[code]
		severity := SeverityWarning
		display := "GPU XID " + strconv.Itoa(code)
		action := "CHECK GPU JOURNAL"
		if lost {
			severity = SeverityCritical
			display = "GPU LOST · XID " + strconv.Itoa(code)
			action = "RUN gpu-reboot"
		}
		return &Incident{
			ID:         eventID(KindGPUXid, boot, line),
			Kind:       KindGPUXid,
			Severity:   severity,
			OccurredAt: occurred,
			Boot:       boot,
			Display:    display,
			Action:     action,
			Count:      1,
		}
	}
	for _, rule := range rules {
		if rule.pattern.MatchString(line) {
			display := rule.display
			if boot == "previous" {
				display = "PREV BOOT · " + display
			}
			return &Incident{
				ID:         eventID(rule.kind, boot, line),
				Kind:       rule.kind,
				Severity:   rule.severity,
				OccurredAt: occurred,
				Boot:       boot,
				Display:    display,
				Action:     rule.action,
				Count:      1,
			}
		}
	}
	return nil
}

// finalize deduplicates by (kind, boot, display), keeps the newest occurrence
// per group with a count, sorts critical-first/newest-first and bounds.
func finalize(events []Incident, maxEvents int) []Incident {
	type key struct {
		kind    Kind
		boot    string
		display string
	}
	dedup := map[key]Incident{}
	counts := map[key]int{}
	for _, ev := range events {
		k := key{ev.Kind, ev.Boot, ev.Display}
		counts[k]++
		prior, ok := dedup[k]
		if !ok || ev.OccurredAt.After(prior.OccurredAt) {
			dedup[k] = ev
		}
	}
	merged := make([]Incident, 0, len(dedup))
	for k, ev := range dedup {
		ev.Count = counts[k]
		merged = append(merged, ev)
	}
	sortIncidents(merged)
	if len(merged) > maxEvents {
		merged = merged[:maxEvents]
	}
	return merged
}

func sortIncidents(events []Incident) {
	less := func(a, b Incident) bool {
		ac, bc := a.Severity == SeverityCritical, b.Severity == SeverityCritical
		if ac != bc {
			return ac
		}
		return a.OccurredAt.After(b.OccurredAt)
	}
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && less(events[j], events[j-1]); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

// parseFailedUnits extracts unit names from list-units output (handles the
// systemd "●" bullet).
func parseFailedUnits(out string) []string {
	var units []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if name == "●" {
			if len(fields) < 2 {
				continue
			}
			name = fields[1]
		} else {
			name = strings.TrimPrefix(name, "●")
		}
		if name != "" {
			units = append(units, name)
		}
	}
	return units
}

func unitsOf(names []string) []FailedUnit {
	units := make([]FailedUnit, len(names))
	for i, name := range names {
		units[i].Name = name
	}
	return units
}

// applyUnitFacts folds `systemctl show` blocks (KEY=value lines, a blank line
// between units) onto the units they name. A unit it does not name stays
// unknown.
func applyUnitFacts(units []FailedUnit, out string) {
	for _, block := range strings.Split(out, "\n\n") {
		facts := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				facts[k] = v
			}
		}
		for i := range units {
			if units[i].Name != facts["Id"] {
				continue
			}
			units[i].Known = true
			units[i].Type = facts["Type"]
			units[i].Result = facts["Result"]
			units[i].TriggeredBy = facts["TriggeredBy"]
			if sec, err := strconv.ParseInt(strings.TrimPrefix(facts["StateChangeTimestamp"], "@"), 10, 64); err == nil {
				units[i].FailedAt = time.Unix(sec, 0)
			}
		}
	}
}
