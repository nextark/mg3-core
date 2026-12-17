// Package units holds the one unit table of the system
// (installer/units/manifest.json) and this host's site declarations
// (installer/site.toml), and validates the two against each other.
//
// The table is data, not code: every installed service and every timer is
// rendered from a row here and from no other source (docs/contracts/installer.md
// INV-installer-2, INV-installer-4). Rows of kind "external" are declared, not
// owned — they are recorded and health-probed but never rendered, started,
// stopped or written. A timer-backed job is one pair of rows: a kind "timer"
// row (the schedule) and its oneshot service row (restart "no", carrying the
// submit entry the timer fires). Validation fails with the exact gap named: an
// undeclared external dep, an unknown owner, a duplicate unit, a second
// renderer, an unpaired timer, an unprovisioned ExecStart target — each names
// its row.
package units

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// TableSchema is the only manifest schema this validator accepts. Bumping the
// row shape is a deliberate change here, not silent drift: the timer rows and
// the provisioned-entry registry below moved the row shape, so the schema
// moved with them (1 -> 2) rather than drifting under one name.
const TableSchema = "mg3.installer.units/2"

// RendererInstaller is the single renderer in the system. A unit row naming
// anything else is a gap: one installer, one renderer, one unit table.
const RendererInstaller = "installer/render"

// Restart policies a rendered service row may declare. RestartNo marks the
// timer-backed oneshot shape: the row is fired by its paired timer and never
// restarted on its own.
const (
	RestartAlways    = "always"
	RestartOnFailure = "on-failure"
	RestartNo        = "no"
)

// External rows are not ours: their restart policy is whatever the operator
// runs. That state has exactly one spelling.
const RestartOperatorManaged = "operator-managed"

// Row kinds.
const (
	KindService  = "service"
	KindTimer    = "timer"
	KindExternal = "external"
)

// OwnerOperator is the only owner an external row may carry: an external dep
// is declared, never owned by an mg3 plane.
const OwnerOperator = "operator"

// ExecPrefix is where a row's executable lives on the target host, named
// after the unit stem (/opt/mg3/bin/<stem>): service stems live under the
// checkout's own the kernel tree/bin, owned by the normal user and read by the
// service account. No root build, no root pip, no root-owned service code. It
// is declared here, beside the `provisioned` registry every ExecStart target
// resolves through, and render/exec-resolve consume it (render.ExecPrefix is
// the same constant): one convention, one owner.
const ExecPrefix = "/opt/mg3/bin/"

// RootHelperPrefix is where a root-helper stem runs from: the root-owned copy
// the operator's root step installs (root:root 0755), beside the service-
// control helper. Root never executes a file another account can rewrite; the
// normal user's build at ExecPrefix is only the copy's source.
const RootHelperPrefix = "/usr/local/libexec/"

// SystemctlPath is the one systemctl binary the root-owned helper executes
// behind its own fence. The sudoers profile never grants this path: the
// helper runs it as root, and root needs no grant.
const SystemctlPath = "/usr/bin/systemctl"

// MGctlHelperPath is the one root-owned artifact of the system: the
// service-control helper, installed at /usr/local/libexec/mg3-mgctl — a
// sudoers-fronting, self-fencing control helper. The generated sudoers profile
// references THIS path in every grant. It is root-owned PRECISELY because it
// fronts root powers via sudoers: a user-writable binary must never be the
// sudoers target. The helper defends itself (fixed verb set, enumerated units
// only — the inner fence); installed by the one root step from the staged tree,
// never built or written as root.
const MGctlHelperPath = "/usr/local/libexec/mg3-mgctl"

// ControlVerbs is the fixed, permissioned action set in the order the profile
// enumerates it. It is a closed list on purpose: service control and nothing
// else. Install/uninstall/verify/render belong to mg3-install and are never
// granted here.
var ControlVerbs = []string{"status", "start", "stop", "restart"}

// RequiredUnits are the two mg3 processes every table must carry
// (INV-installer-2: "the two mg3 processes").
var RequiredUnits = []string{"mg3-control.service", "mg3-execution.service"}

// Table is the one unit table. Besides the unit rows it carries the
// provisioned-entry registry (every ExecStart target a rendered unit names)
// and the named gap list (the old timer-backed jobs this table does not bind —
// a rendered home or a named refusal, never a silent drop).
type Table struct {
	Schema      string        `json:"schema"`
	Comment     string        `json:"_comment"`
	Owners      []Owner       `json:"owners"`
	Entries     []Entry       `json:"entries"`
	Provisioned []Provisioned `json:"provisioned"`
	Declined    []Declined    `json:"_declined"`
	OutOfScope  []OutOfScope  `json:"_out_of_scope"`
}

// Owner is one declared owner of long-lived processes. The registry is what a
// row's owner field is checked against; an owner outside the five homes plus
// mg3 core cannot appear here.
type Owner struct {
	ID    string `json:"id"`
	Plane string `json:"plane"`
	Role  string `json:"role"`
}

// Entry is one row of the fixed unit set: name, what renders it, who owns it,
// its restart policy, and any external deps it needs declared.
//
// Two row shapes ride on it. A long-lived service row derives its ExecStart
// from its unit stem (ExecPrefix + <stem>) and carries no exec. A
// timer-backed oneshot row (restart "no") carries exec: the submit entry's
// argv — argv[0] a provisioned stem, the rest its arguments. A timer row
// (kind "timer") carries the schedule its paired oneshot fires on and no
// restart policy at all.
type Entry struct {
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`
	RenderedBy   string    `json:"rendered_by"`
	Owner        string    `json:"owner"`
	Restart      string    `json:"restart"`
	Exec         []string  `json:"exec,omitempty"`
	Schedule     *Schedule `json:"schedule,omitempty"`
	ExternalDeps []string  `json:"external_deps"`
	// Scope is the unit's instance: "" (default) is the system instance
	// (User=/Group= in the skeleton, /etc/systemd/system); ScopeUser is the
	// named account's `systemd --user` session (no User=/Group= — a user unit
	// runs as its owner, placed under the account's user-unit dir). A
	// deployment that runs a unit as one account's own session (rather than the
	// system instance) marks it ScopeUser.
	Scope string `json:"scope,omitempty"`
	// User names the account a ScopeUser row belongs to (all user rows name
	// one account; empty on system rows).
	User string `json:"user,omitempty"`
	// Privileged marks a timer-fired oneshot that runs AS ROOT inside its
	// own unit (User=root/Group=root in the skeleton): a maintenance job that
	// opens, mounts and releases a disk per run. It is the ONE declared
	// exception to the one-runtime-account law — the service account owns every
	// provisioned path and every long-lived service; a privileged row owns
	// nothing provisioned and is never a service-control target (it is a
	// oneshot). A privileged row whose skeleton names any other account, or
	// that is not a oneshot, is refused by name. Its timer is never in the
	// install's enable roster: the operator arms it after the supervised first
	// run.
	Privileged bool `json:"privileged,omitempty"`
}

// The unit-instance scope vocabulary (Entry.Scope).
const (
	// ScopeSystem is the default: the system instance.
	ScopeSystem = ""
	// ScopeUser is the named account's systemd --user session (Entry.User).
	ScopeUser = "user"
)

// Privileged returns the set of rows declared Privileged (root oneshots).
func (t *Table) Privileged() map[string]bool {
	out := map[string]bool{}
	for _, e := range t.Entries {
		if e.Privileged {
			out[e.Name] = true
		}
	}
	return out
}

// UserScoped returns the name -> account map of the table's ScopeUser rows:
// the units of an account's systemd --user session, never the system
// instance. Every consumer routes these to the account's user-unit dir and
// its own systemctl --user (staging, placement, verify, removal).
func (t *Table) UserScoped() map[string]string {
	out := map[string]string{}
	for _, e := range t.Entries {
		if e.Scope == ScopeUser {
			out[e.Name] = e.User
		}
	}
	return out
}

// Schedule is one timer row's firing schedule, carried verbatim from the old
// unit file it migrates (systemctl cat, read-only): at least one firing
// directive, the rest optional jitter/accuracy/persistence settings. Empty
// fields render no line; a timer with no firing directive is a gap — a timer
// that can never fire is a silent death.
type Schedule struct {
	OnCalendar         string `json:"on_calendar,omitempty"`
	OnBootSec          string `json:"on_boot_sec,omitempty"`
	OnActiveSec        string `json:"on_active_sec,omitempty"`
	OnUnitActiveSec    string `json:"on_unit_active_sec,omitempty"`
	OnUnitInactiveSec  string `json:"on_unit_inactive_sec,omitempty"`
	RandomizedDelaySec string `json:"randomized_delay_sec,omitempty"`
	AccuracySec        string `json:"accuracy_sec,omitempty"`
	Persistent         *bool  `json:"persistent,omitempty"`
}

// Provisioned is one entry a rendered ExecStart may name: the stem provisioned
// at ExecPrefix + <stem> on the target host and where that stem really comes
// from. provisioned_by "go-cmd" names a Go main package in this checkout
// (cmd/<stem> or a plane-owned cmd/ tree) the normal user builds to
// ExecPrefix + <stem>; "console-script" names the Python entry point
// pyproject.toml [project.scripts] registers under that stem — mg3-install
// generates that stem's thin wrapper at ExecPrefix + <stem> (no pip: the
// checkout's import roots go on PYTHONPATH, mg3_shared mapping from
// shared/py). Every ExecStart target must resolve to one of these rows —
// validate-time — and the shipped registry is cross-checked against the real
// provisioning sources in the tests.
type Provisioned struct {
	Stem          string `json:"stem"`
	ProvisionedBy string `json:"provisioned_by"`
	Source        string `json:"source"`
}

// Provisioning sources a registry row may name.
const (
	ProvisionedByGoCmd         = "go-cmd"
	ProvisionedByConsoleScript = "console-script"
	ProvisionedByShellScript   = "shell-script"
	// ProvisionedByRootHelper names a Go main package built like go-cmd, or a
	// shell script (source ending ".sh") copied like shell-script, then staged
	// by the install and copied root-owned to RootHelperPrefix by the root
	// step; a privileged row's ExecStart runs that copy, and only a root
	// helper may be the exec of a privileged row.
	ProvisionedByRootHelper = "root-helper"
)

// ScriptSource reports whether a root helper's source is a shell script (the
// install copies it to ExecPrefix like a shell-script stem) rather than a Go
// main package the normal user builds there.
func (p Provisioned) ScriptSource() bool {
	return p.ProvisionedBy == ProvisionedByRootHelper && strings.HasSuffix(p.Source, ".sh")
}

// RootHelpers answers the stems provisioned as root helpers.
func (t *Table) RootHelpers() map[string]bool {
	out := map[string]bool{}
	for _, p := range t.Provisioned {
		if p.ProvisionedBy == ProvisionedByRootHelper {
			out[p.Stem] = true
		}
	}
	return out
}

// ExecPath answers where a stem runs from on the target host: the root-owned
// copy for a root helper, ExecPrefix for every other stem.
func (t *Table) ExecPath(stem string) string {
	if t.RootHelpers()[stem] {
		return RootHelperPrefix + stem
	}
	return ExecPrefix + stem
}

// Declined is one old timer-backed job this table deliberately does NOT bind:
// it is named here with the reason and the operator decision needed, so no job
// ever dies silently at the old stack's retirement. A declined job has no unit
// row and needs a keep/drop call from the operator.
type Declined struct {
	Job      string `json:"job"`
	Why      string `json:"why"`
	Decision string `json:"decision"`
}

// OutOfScope is one old timer that belongs to another system entirely (a
// neighbouring stack on the same host): recorded as out of scope, never
// declined — it is not an mg3 job to keep or drop.
type OutOfScope struct {
	Job   string `json:"job"`
	Owner string `json:"owner"`
	Note  string `json:"note"`
}

// LoadTable reads and strictly decodes the unit table. Every malformed shape
// comes back as a Gap naming the file and the exact problem; a strict decoder
// is deliberate — an unknown row field is a typo or drift, never ignored.
func LoadTable(path string) (*Table, []Gap) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, []Gap{{File: path, Gap: err.Error()}}
	}
	return decodeTable(data, path)
}

// decodeTable strictly decodes one unit table from memory.
func decodeTable(data []byte, path string) (*Table, []Gap) {
	var t Table
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, []Gap{{File: path, Gap: fmt.Sprintf("manifest does not decode: %v", err)}}
	}
	return &t, nil
}

// IsOneshot reports whether the row is a timer-backed oneshot service row: the
// one service shape a timer may pair with. Long-lived rows (restart always /
// on-failure) are controlled processes, never timer-fired.
func (e Entry) IsOneshot() bool { return e.Kind == KindService && e.Restart == RestartNo }

// IsControlTarget reports a row mgctl and the sudoers profile may act on: a
// long-lived service of the system instance. A timer's oneshot is fired by its
// timer, and a user-scope unit answers to its account's own systemctl --user,
// not to a system-instance verb.
func (e Entry) IsControlTarget() bool {
	return e.Kind == KindService && !e.IsOneshot() && e.Scope == ScopeSystem
}

// IsHelperTarget reports a row the helper and the sudoers profile may act on,
// by exact name: every system-instance service and timer, the timer-backed
// oneshots and their timers included (operator, 2026-11-04: the wildcard
// systemctl grant is gone and anything that needed it goes through the helper).
// The timer still owns its schedule: this is the coder's hand on a pass, a pause
// and a resume. External deps and user-scope units stay out.
func (e Entry) IsHelperTarget() bool {
	return (e.Kind == KindService || e.Kind == KindTimer) && e.Scope == ScopeSystem
}

// UnitStem is the pairing key of a unit name: X.timer pairs with X.service.
func UnitStem(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(name, ".service"), ".timer")
}
