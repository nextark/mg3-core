package journalmon

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fixtureRunner answers journalctl and systemctl from canned buffers and
// records the argv of every call.
type fixtureRunner struct {
	journal    string
	units      string
	show       string
	journalErr error
	unitsErr   error
	showErr    error
	seen       [][]string
}

func (f *fixtureRunner) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.seen = append(f.seen, append([]string{name}, args...))
	switch name {
	case "journalctl":
		if f.journalErr != nil {
			return nil, f.journalErr
		}
		return []byte(f.journal), nil
	case "systemctl":
		if len(args) > 0 && args[0] == "show" {
			return []byte(f.show), f.showErr
		}
		if f.unitsErr != nil {
			return nil, f.unitsErr
		}
		return []byte(f.units), nil
	}
	return nil, errors.New("unexpected command " + name)
}

const fixtureJournal = `1761680000.100000 host-c kernel: [0.0] Linux version 6.1
1761680100.500000 host-c kernel: [100.0] Kernel panic - not syncing: Fatal exception
1761680200.000000 host-c kernel: [200.0] Oops: 0000 [#1] PREEMPT SMP
1761680200.000000 host-c kernel: [200.0] Oops: 0000 [#1] PREEMPT SMP
1761680300.250000 host-c kernel: [300.0] Out of memory: Killed process 1234 (llama-server) total-vm:1kB
1761680400.750000 host-c kernel: [400.0] NVRM: Xid (PCI:0000:01:00): 79, pid=999, name=llama-server, GPU has fallen off the bus
1761680500.000000 host-c kernel: [500.0] NVRM: Xid (PCI:0000:72:00): 135, pid=12, name=Xid
1761680600.000000 host-c kernel: [600.0] blk_update_request: I/O error, dev nvme0n1, sector 42
1761680700.000000 host-c kernel: [700.0] soft lockup - CPU#3 stuck for 22s! [worker:123]
1761680800.000000 host-c systemd[1]: Started Something Boring.
`

func TestFetchNormal(t *testing.T) {
	f := &fixtureRunner{
		journal: fixtureJournal,
		units:   "● mg3-worker.service loaded failed failed  worker gone\n● foo.service loaded failed failed  foo\nbar.service loaded failed failed  bar\n",
		show: "Id=mg3-worker.service\nTriggeredBy=\nStateChangeTimestamp=@1761680000\nType=simple\nResult=exit-code\n\n" +
			"Id=foo.service\nTriggeredBy=foo.timer\nStateChangeTimestamp=@1761680500\nType=oneshot\nResult=timeout\n\n" +
			"Id=gone.service\nType=oneshot\n",
	}
	c := New()
	c.Run = f.run
	c.Now = func() time.Time { return time.Unix(1761681000, 0) }
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// journalctl with -b 0 -n 300 --no-pager -o short-unix.
	if len(f.seen) != 3 {
		t.Fatalf("commands = %v", f.seen)
	}
	jc := strings.Join(f.seen[0], " ")
	for _, want := range []string{"journalctl", "-k", "-b 0", "-n 300", "--no-pager", "-o short-unix"} {
		if !strings.Contains(jc, want) {
			t.Errorf("journalctl argv %q missing %q", jc, want)
		}
	}

	// panic, oops (deduped host-b), oom, xid79, xid135, storage, lockup = 7.
	if len(snap.Events) != 7 {
		for _, ev := range snap.Events {
			t.Logf("event: %+v", ev)
		}
		t.Fatalf("events = %d, want 7", len(snap.Events))
	}

	byKind := map[Kind]Incident{}
	for _, ev := range snap.Events {
		byKind[ev.Kind] = ev
		if len(ev.ID) != 16 {
			t.Errorf("id %q not 16 hex chars", ev.ID)
		}
	}
	if p := byKind[KindKernelPanic]; p.Severity != SeverityCritical || p.Display != "KERNEL PANIC" {
		t.Errorf("panic = %+v", p)
	}
	if o := byKind[KindKernelOops]; o.Count != 2 {
		t.Errorf("oops count = %d, want 2", o.Count)
	}
	if m := byKind[KindOOM]; m.Severity != SeverityWarning || m.Display != "HOST OOM" {
		t.Errorf("oom = %+v", m)
	}
	// Xid display/severity distinguishes lost GPUs.
	xids := map[string]Severity{}
	for _, ev := range snap.Events {
		if ev.Kind == KindGPUXid {
			xids[ev.Display] = ev.Severity
		}
	}
	if xids["GPU LOST · XID 79"] != SeverityCritical || xids["GPU XID 135"] != SeverityWarning || len(xids) != 2 {
		t.Errorf("xid displays = %v", xids)
	}
	// Order: critical first, newest first within class.
	if snap.Events[0].Kind != KindLockup {
		t.Errorf("first event = %+v, want the newest critical (lockup)", snap.Events[0])
	}
	last := snap.Events[len(snap.Events)-1]
	if last.Kind != KindOOM {
		t.Errorf("last event = %+v, want the oldest warning (oom)", last)
	}

	if len(snap.FailedUnits) != 3 {
		t.Fatalf("failed units = %+v", snap.FailedUnits)
	}
	worker, foo, bar := snap.FailedUnits[0], snap.FailedUnits[1], snap.FailedUnits[2]
	if worker.Name != "mg3-worker.service" || !worker.Known || worker.Type != "simple" || worker.TriggeredBy != "" {
		t.Errorf("worker = %+v", worker)
	}
	if foo.Type != "oneshot" || foo.TriggeredBy != "foo.timer" || foo.Result != "timeout" || !foo.FailedAt.Equal(time.Unix(1761680500, 0)) {
		t.Errorf("foo = %+v", foo)
	}
	if bar.Name != "bar.service" || bar.Known {
		t.Errorf("a unit show did not name stays unknown: %+v", bar)
	}
}

func TestClassifyXidSeverity(t *testing.T) {
	now := time.Unix(1761681000, 0)
	for code, wantSev := range map[string]Severity{
		"79":  SeverityCritical,
		"154": SeverityCritical,
		"135": SeverityWarning,
		"63":  SeverityWarning,
	} {
		line := "1761680400.000000 host-c kernel: NVRM: Xid (PCI:0000:01:00): " + code + ", pid=9"
		inc := classifyLine(line, "current", now)
		if inc == nil || inc.Kind != KindGPUXid || inc.Severity != wantSev {
			t.Errorf("xid %s = %+v, want %s", code, inc, wantSev)
		}
	}
}

func TestClassifyBootLabels(t *testing.T) {
	now := time.Unix(1761681000, 0)
	line := "1761680100.500000 host-c kernel: Kernel panic - not syncing: boom"
	cur := classifyLine(line, "current", now)
	prev := classifyLine(line, "previous", now)
	if cur == nil || prev == nil {
		t.Fatal("classification failed")
	}
	if cur.Display != "KERNEL PANIC" || prev.Display != "PREV BOOT · KERNEL PANIC" {
		t.Errorf("displays = %q / %q", cur.Display, prev.Display)
	}
	if cur.ID == prev.ID {
		t.Error("ids must differ per boot")
	}
}

func TestFetchEmptyValid(t *testing.T) {
	f := &fixtureRunner{
		journal: "1761680000.000000 host-c kernel: Linux version 6.1\n",
		units:   "",
	}
	c := New()
	c.Run = f.run
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Events) != 0 {
		t.Errorf("events = %d, want 0", len(snap.Events))
	}
	if len(snap.FailedUnits) != 0 {
		t.Errorf("failed units = %v, want empty", snap.FailedUnits)
	}
}

func TestMalformedTimestampsNoPanic(t *testing.T) {
	now := time.Unix(1761681000, 0)
	for _, line := range []string{
		"garbage garbage garbage Kernel panic - not syncing",
		"..::;; Kernel panic - not syncing",
		"999999999999999999999999.99 kernel: Kernel panic - not syncing",
		"\x00\x01\x02 kernel panic",
	} {
		inc := classifyLine(line, "current", now)
		if inc == nil {
			t.Errorf("line %q not classified", line)
			continue
		}
		if !inc.OccurredAt.Equal(now) {
			t.Errorf("line %q timestamp = %v, want fallback %v", line, inc.OccurredAt, now)
		}
	}
	if inc := classifyLine("   ", "current", now); inc != nil {
		t.Errorf("blank line classified: %+v", inc)
	}
}

func TestFetchJournalError(t *testing.T) {
	f := &fixtureRunner{
		journalErr: errors.New("exit status 1"),
		units:      "foo.service loaded failed failed\n",
	}
	c := New()
	c.Run = f.run
	snap, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindCommandFailed) {
		t.Fatalf("Fetch err = %v, want command_failed", err)
	}
	var je *Error
	if !errors.As(err, &je) || je.Command != "journalctl" {
		t.Errorf("error = %v, want journalctl command tag", err)
	}
	if snap == nil || len(snap.FailedUnits) != 1 {
		t.Errorf("partial snapshot = %+v", snap)
	}
}

func TestFetchSystemctlError(t *testing.T) {
	f := &fixtureRunner{
		journal:  "1761680100.5 host-c kernel: Kernel panic - not syncing\n",
		unitsErr: errors.New("exit status 1"),
	}
	c := New()
	c.Run = f.run
	snap, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindCommandFailed) {
		t.Fatalf("Fetch err = %v, want command_failed", err)
	}
	if snap == nil || len(snap.Events) != 1 {
		t.Errorf("partial snapshot = %+v", snap)
	}
}

func TestFetchTimeout(t *testing.T) {
	c := New()
	c.Timeout = 30 * time.Millisecond
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := New()
	c.Run = (&fixtureRunner{}).run
	_, err := c.Fetch(ctx)
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

// `systemctl show` failing keeps every failed unit, named and unknown, and the
// failure reaches the caller.
func TestFetchShowErrorKeepsTheUnits(t *testing.T) {
	f := &fixtureRunner{units: "● a.service loaded failed failed\n", showErr: errors.New("exit status 1")}
	c := New()
	c.Run = f.run
	snap, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindCommandFailed) {
		t.Fatalf("Fetch err = %v, want command_failed", err)
	}
	if len(snap.FailedUnits) != 1 || snap.FailedUnits[0].Name != "a.service" || snap.FailedUnits[0].Known {
		t.Errorf("units = %+v", snap.FailedUnits)
	}
}

// Every failed unit crosses: the band counts them all.
func TestParseFailedUnitsKeepsThemAll(t *testing.T) {
	out := strings.Repeat("● a.service loaded failed failed\n", 40)
	if units := parseFailedUnits(out); len(units) != 40 || units[0] != "a.service" {
		t.Errorf("units = %v", units)
	}
}

func TestFinalizeDedupAndBound(t *testing.T) {
	now := time.Unix(1761681000, 0)
	var events []Incident
	// Distinct Xid codes give distinct displays, i.e. distinct dedup groups.
	for code := 0; code < 50; code++ {
		line := "1761680100.5 host-c kernel: NVRM: Xid (PCI:0000:01:00): " + strconv.Itoa(code) + ", pid=1"
		if inc := classifyLine(line, "current", now); inc != nil {
			events = append(events, *inc)
		}
	}
	if got := len(events); got != 50 {
		t.Fatalf("classified = %d, want 50", got)
	}
	out := finalize(events, 32)
	if len(out) != 32 {
		t.Errorf("bounded events = %d, want 32", len(out))
	}

	// Identical lines collapse into one with a count.
	var dup []Incident
	line := "1761680100.5 host-c kernel: Kernel panic - not syncing: x"
	for i := 0; i < 4; i++ {
		dup = append(dup, *classifyLine(line, "current", now))
	}
	out = finalize(dup, 32)
	if len(out) != 1 || out[0].Count != 4 {
		t.Errorf("dedup = %+v", out)
	}
}
