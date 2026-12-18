package lifecycle

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// UnitControl is the resident-unit control seam (the flip's stop executor for
// a configured resident that is a legacy mg3-* systemd unit rather than an
// mg3-spawned child — "stop the configured resident however it was started").
// It is the port of the retired arbiter's `_stop_resident` / `start_unit`
// wrapper path (mg3-q4ctl / mg3-q6ctl → the appctl helper). The
// production implementation is appctlControl; tests inject a fake.
//
// The command surface is exactly the sanctioned one (the installer contract):
// sudo -n /usr/local/libexec/mg3-appctl ACTION UNIT — never raw systemctl, never a
// password prompt. The unit grammar is the helper's own closed one
// (mg3-*.service), re-checked here so a bad config name fails named.
type UnitControl interface {
	// Stop stops the unit and returns when it is no longer active (bounded
	// by the caller's ctx).
	Stop(ctx context.Context, unit string) error
	// Start starts the unit and returns when it reports active.
	Start(ctx context.Context, unit string) error
	// IsActive reports the unit's own is-active answer.
	IsActive(ctx context.Context, unit string) (bool, error)
}

// UnitState is the UnitControl extension that names the unit's own state
// word (systemd's is-active answer: active, activating, inactive, failed, …).
// A unit that reads activating is coming up, or back, by itself; one that
// reads inactive or failed is restarted by nobody.
type UnitState interface {
	State(ctx context.Context, unit string) (string, error)
}

// appctlPath is the default sanctioned service-control helper (root-owned,
// NOPASSWD for the service users). A deployment overrides it through
// NewAppctlControlWithHelper when its helper lives elsewhere.
const appctlPath = "/usr/local/libexec/mg3-appctl"

// unitNamePrefix is the default resident-unit name prefix the service-control
// helper's grammar accepts. A deployment overrides it through
// NewAppctlControlWithHelper when its units carry a different prefix.
const unitNamePrefix = "mg3-"

// unitPollInterval / unitPollBound bound the is-active polling after a unit
// stop/start (the original's wrapper-poll half, `_stop_resident`).
const (
	unitPollInterval = 500 * time.Millisecond
	unitPollBound    = 60 * time.Second
)

// appctlControl is the production UnitControl: the sanctioned service-control
// helper. The helper path and the resident-unit name prefix are deployment
// parameters (NewAppctlControlWithHelper), never compiled-in personal names.
type appctlControl struct {
	// helperPath is the service-control helper the kernel invokes.
	helperPath string
	// unitPrefix is the resident-unit name prefix the helper's grammar accepts.
	unitPrefix string
	// run executes the helper and returns its combined output and exit error
	// (a seam for tests; production is exec.Command).
	run func(ctx context.Context, args ...string) ([]byte, error)
}

// NewAppctlControl is the production UnitControl over the default sanctioned
// helper; the production wiring passes it to NewManager explicitly.
func NewAppctlControl() UnitControl { return NewAppctlControlWithHelper(appctlPath, unitNamePrefix) }

// NewAppctlControlWithHelper builds the production UnitControl over a
// deployment's own service-control helper and resident-unit name prefix. The
// kernel ships no personal helper path or unit prefix: a deployment supplies
// them (its helper, its unit grammar).
func NewAppctlControlWithHelper(helperPath, unitPrefix string) UnitControl {
	return &appctlControl{
		helperPath: helperPath,
		unitPrefix: unitPrefix,
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "sudo", append([]string{"-n", helperPath}, args...)...).CombinedOutput()
		},
	}
}

// checkUnitGrammar re-checks the helper's closed unit grammar: a plain
// <prefix><name>.service with no shell metacharacters.
func (c *appctlControl) checkUnitGrammar(unit string) error {
	if !strings.HasPrefix(unit, c.unitPrefix) || !strings.HasSuffix(unit, ".service") ||
		strings.ContainsAny(unit, " \t\n\r/;|&$`\\\"'") {
		return refuse(CodeNoLaunchSpec, "resident unit %q is not a plain %s*.service name", unit, c.unitPrefix)
	}
	return nil
}

func (c *appctlControl) Stop(ctx context.Context, unit string) error {
	if err := c.checkUnitGrammar(unit); err != nil {
		return err
	}
	if _, err := c.run(ctx, "stop", unit); err != nil {
		return refuse(CodeGateNotPositive, "appctl stop %s: %v", unit, err)
	}
	return c.waitState(ctx, unit, false)
}

func (c *appctlControl) Start(ctx context.Context, unit string) error {
	if err := c.checkUnitGrammar(unit); err != nil {
		return err
	}
	if _, err := c.run(ctx, "start", unit); err != nil {
		return refuse(CodeGateNotPositive, "appctl start %s: %v", unit, err)
	}
	return c.waitState(ctx, unit, true)
}

func (c *appctlControl) IsActive(ctx context.Context, unit string) (bool, error) {
	if err := c.checkUnitGrammar(unit); err != nil {
		return false, err
	}
	// systemctl is-active exits 0 only for "active"; the helper forwards it.
	_, err := c.run(ctx, "is-active", unit)
	return err == nil, nil
}

// State implements UnitState: the helper forwards systemctl is-active's own
// word (and its non-zero exit for every word but "active").
func (c *appctlControl) State(ctx context.Context, unit string) (string, error) {
	if err := c.checkUnitGrammar(unit); err != nil {
		return "", err
	}
	out, _ := c.run(ctx, "is-active", unit)
	word, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if word == "" {
		return "", refuse(CodeGateNotPositive, "unit %s: the helper named no state", unit)
	}
	return word, nil
}

// waitState polls is-active until the unit reaches want (bounded).
func (c *appctlControl) waitState(ctx context.Context, unit string, want bool) error {
	bound := time.Now().Add(unitPollBound)
	for {
		active, err := c.IsActive(ctx, unit)
		if err == nil && active == want {
			return nil
		}
		if time.Now().After(bound) || ctx.Err() != nil {
			return refuse(CodeGateNotPositive,
				"unit %s did not reach active=%v within %s (is-active err=%v)", unit, want, unitPollBound, err)
		}
		time.Sleep(unitPollInterval)
	}
}
