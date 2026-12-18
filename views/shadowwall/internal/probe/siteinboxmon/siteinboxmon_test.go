package siteinboxmon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fixtureRunner answers `systemctl show` per unit from canned buffers.
type fixtureRunner struct {
	primary    string
	primaryErr error
	legacy     string
	legacyErr  error
	seen       [][]string
}

func (f *fixtureRunner) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.seen = append(f.seen, append([]string{name}, args...))
	if name != "systemctl" || len(args) < 2 || args[0] != "show" {
		return nil, errors.New("unexpected command " + name + " " + strings.Join(args, " "))
	}
	switch args[1] {
	case PrimaryUnit:
		return []byte(f.primary), f.primaryErr
	case LegacyUnit:
		return []byte(f.legacy), f.legacyErr
	}
	return nil, errors.New("unexpected unit " + args[1])
}

func collectorWith(f *fixtureRunner) *Collector {
	c := New()
	c.Run = f.run
	c.Now = func() time.Time { return time.Unix(1761681000, 0) }
	return c
}

const loadedActive = `LoadState=loaded
ActiveState=active
SubState=running
UnitFileState=enabled
Result=success
`

const primaryNotFound = `LoadState=not-found
ActiveState=inactive
SubState=dead
UnitFileState=
Result=success
`

func TestFetchNormal(t *testing.T) {
	f := &fixtureRunner{primary: loadedActive}
	snap, err := collectorWith(f).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.At.Unix() != 1761681000 {
		t.Errorf("At = %v", snap.At)
	}
	if len(snap.Lanes) != 2 {
		t.Fatalf("lanes = %d, want 2", len(snap.Lanes))
	}
	for i, want := range []string{LaneSiteB, LaneSiteC} {
		l := snap.Lanes[i]
		if l.Name != want {
			t.Errorf("lane %d name = %q, want %q", i, l.Name, want)
		}
		if l.Unit != PrimaryUnit || !l.Found {
			t.Errorf("lane %d unit/found = %q/%v", i, l.Unit, l.Found)
		}
		if l.State != "active" || l.SubState != "running" || l.Result != "success" || !l.Enabled {
			t.Errorf("lane %d raw = %+v", i, l)
		}
		if got := l.DisplayState(); got != "WATCHING" {
			t.Errorf("lane %d display = %q, want WATCHING", i, got)
		}
	}
	// Primary answered; the legacy fallback must not run. Pin the exact
	// command shape the brief specifies.
	if len(f.seen) != 1 {
		t.Fatalf("commands = %d, want 1: %v", len(f.seen), f.seen)
	}
	wantCmd := []string{"systemctl", "show", PrimaryUnit,
		"-p", "LoadState", "-p", "ActiveState", "-p", "SubState", "-p", "UnitFileState", "-p", "Result"}
	if strings.Join(f.seen[0], " ") != strings.Join(wantCmd, " ") {
		t.Errorf("command = %v, want %v", f.seen[0], wantCmd)
	}
}

func TestFetchLegacyFallback(t *testing.T) {
	// Rename window: primary not-found, legacy installed and watching.
	f := &fixtureRunner{primary: primaryNotFound, legacy: loadedActive}
	snap, err := collectorWith(f).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(f.seen) != 2 {
		t.Fatalf("commands = %d, want 2", len(f.seen))
	}
	for _, l := range snap.Lanes {
		if l.Unit != LegacyUnit {
			t.Errorf("lane %q unit = %q, want %q", l.Name, l.Unit, LegacyUnit)
		}
		if !l.Found || l.State != "active" {
			t.Errorf("lane %q raw = %+v", l.Name, l)
		}
		if got := l.DisplayState(); got != "WATCHING" {
			t.Errorf("lane %q display = %q, want WATCHING", l.Name, got)
		}
	}
}

func TestFetchUnitMissing(t *testing.T) {
	// Both units not-found: a valid reading, not an error.
	f := &fixtureRunner{primary: primaryNotFound, legacy: primaryNotFound}
	snap, err := collectorWith(f).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(f.seen) != 2 {
		t.Fatalf("commands = %d, want 2", len(f.seen))
	}
	for _, l := range snap.Lanes {
		if l.Found || l.State != "not-found" {
			t.Errorf("lane %q raw = %+v", l.Name, l)
		}
		if l.Unit != PrimaryUnit {
			t.Errorf("lane %q unit = %q, want %q", l.Name, l.Unit, PrimaryUnit)
		}
		if got := l.DisplayState(); got != "NOT INSTALLED" {
			t.Errorf("lane %q display = %q, want NOT INSTALLED", l.Name, got)
		}
	}
}

func TestFetchCommandFailure(t *testing.T) {
	f := &fixtureRunner{primaryErr: errors.New("exit status 1")}
	snap, err := collectorWith(f).Fetch(context.Background())
	if err == nil {
		t.Fatal("Fetch: want error")
	}
	if !IsKind(err, KindCommandFailed) {
		t.Errorf("kind = %v, want command_failed", err)
	}
	if snap == nil || len(snap.Lanes) != 2 {
		t.Fatalf("snapshot = %+v, want 2 lanes", snap)
	}
	for _, l := range snap.Lanes {
		if got := l.DisplayState(); got != "UNKNOWN" {
			t.Errorf("lane %q display = %q, want UNKNOWN", l.Name, got)
		}
	}
}

func TestFetchTimeout(t *testing.T) {
	// A run killed by the bounded deadline classifies as timeout, and a
	// pre-canceled fetch fails fast the same way.
	f := &fixtureRunner{primaryErr: context.DeadlineExceeded}
	_, err := collectorWith(f).Fetch(context.Background())
	if !IsKind(err, KindTimeout) {
		t.Errorf("run deadline: kind = %v, want timeout", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := collectorWith(&fixtureRunner{}).Fetch(ctx); !IsKind(err, KindTimeout) {
		t.Errorf("canceled ctx: kind = %v, want timeout", err)
	}
}

func TestFetchGarbageOutput(t *testing.T) {
	// Wholly unparseable primary output: typed malformed error, lanes
	// degrade to the old wall's UNKNOWN label. No fallback runs (only
	// LoadState=not-found triggers it).
	f := &fixtureRunner{primary: "systemctl: not a unit report\ngarbage without separator\n"}
	snap, err := collectorWith(f).Fetch(context.Background())
	if !IsKind(err, KindMalformed) {
		t.Errorf("kind = %v, want malformed", err)
	}
	if len(f.seen) != 1 {
		t.Errorf("commands = %d, want 1", len(f.seen))
	}
	for _, l := range snap.Lanes {
		if l.Found || l.State != "" {
			t.Errorf("lane %q raw = %+v", l.Name, l)
		}
		if got := l.DisplayState(); got != "UNKNOWN" {
			t.Errorf("lane %q display = %q, want UNKNOWN", l.Name, got)
		}
	}
}

func TestFetchGarbageIsLenientWhenPropertiesAnswered(t *testing.T) {
	// _systemd_show skipped non-k=v lines: noise around real properties is
	// not garbage. (Loaded + empty ActiveState is a real reading.)
	f := &fixtureRunner{primary: "noise line\nLoadState=loaded\nUnrelated=1\nActiveState=\nResult=failed\n"}
	snap, err := collectorWith(f).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	l := snap.Lanes[0]
	if !l.Found || l.State != "" || l.Result != "failed" {
		t.Errorf("lane raw = %+v", l)
	}
	// Old precedence: LoadState present -> not UNKNOWN; empty ActiveState is
	// not active/failed but Result=failed -> FAILED.
	if got := l.DisplayState(); got != "FAILED" {
		t.Errorf("display = %q, want FAILED", got)
	}
}

func TestFetchGarbageLegacy(t *testing.T) {
	// Primary not-found but the legacy read is garbage: the typed failure
	// surfaces while the lanes keep the primary's NOT INSTALLED reading,
	// matching the old fallback's using_legacy gate.
	f := &fixtureRunner{primary: primaryNotFound, legacy: "\x00\xff not properties"}
	snap, err := collectorWith(f).Fetch(context.Background())
	if !IsKind(err, KindMalformed) {
		t.Errorf("kind = %v, want malformed", err)
	}
	for _, l := range snap.Lanes {
		if l.Unit != PrimaryUnit || l.State != "not-found" {
			t.Errorf("lane %q raw = %+v", l.Name, l)
		}
		if got := l.DisplayState(); got != "NOT INSTALLED" {
			t.Errorf("lane %q display = %q, want NOT INSTALLED", l.Name, got)
		}
	}
}

func TestDisplayStatePrecedence(t *testing.T) {
	// Pins the old wall's label chain (_site_inbox.py:56-67 +
	// v2_model._mail_lane_style).
	cases := []struct {
		name string
		lane Lane
		want string
	}{
		{"not-found wins over everything", Lane{State: "not-found", Result: "failed"}, "NOT INSTALLED"},
		{"no load state is unknown even if active says active", Lane{Found: false, State: "active"}, "UNKNOWN"},
		{"zero lane is unknown", Lane{}, "UNKNOWN"},
		{"active beats result=failed", Lane{Found: true, State: "active", Result: "failed"}, "WATCHING"},
		{"active", Lane{Found: true, State: "active", Result: "success"}, "WATCHING"},
		{"failed active state", Lane{Found: true, State: "failed"}, "FAILED"},
		{"failed result", Lane{Found: true, State: "inactive", Result: "failed"}, "FAILED"},
		{"inactive is offline", Lane{Found: true, State: "inactive", Result: "success"}, "OFFLINE"},
		{"empty active state with known unit is offline", Lane{Found: true, State: "", Result: "success"}, "OFFLINE"},
		{"unrecognized active state is offline", Lane{Found: true, State: "activating"}, "OFFLINE"},
	}
	for _, tc := range cases {
		if got := tc.lane.DisplayState(); got != tc.want {
			t.Errorf("%s: DisplayState = %q, want %q", tc.name, got, tc.want)
		}
	}
}
