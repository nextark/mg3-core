package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gpumon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Interval behavior: one fetch immediately, then one per tick.
func TestCollectorInterval(t *testing.T) {
	var calls int32
	task := collectTask{
		name: "fake", domain: state.DomainSystem, interval: 15 * time.Millisecond,
		fetch: func(ctx context.Context) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	store := state.NewStore(nil)
	go runCollector(ctx, store, task)
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt32(&calls) < 3 {
		select {
		case <-deadline:
			t.Fatalf("only %d fetches in 2s (interval broken)", atomic.LoadInt32(&calls))
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
}

// A failing fetch marks the domain stale (Fail) without stopping the loop.
func TestCollectorErrorFailsDomain(t *testing.T) {
	var calls int32
	task := collectTask{
		name: "fake", domain: state.DomainDesk, interval: 10 * time.Millisecond,
		fetch: func(ctx context.Context) error {
			atomic.AddInt32(&calls, 1)
			return errors.New("feed unreachable")
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := state.NewStore(nil)
	go runCollector(ctx, store, task)

	deadline := time.After(2 * time.Second)
	for {
		v := store.View()
		if st := v.Status(v.Now, state.DomainDesk); st.LastError != "" {
			if st.Level == state.LevelFresh {
				t.Fatalf("failed fetch left domain fresh: %+v", st)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("Fail never recorded")
		case <-time.After(5 * time.Millisecond):
		}
	}
	// The loop must survive the failure and keep fetching.
	deadline = time.After(2 * time.Second)
	for atomic.LoadInt32(&calls) < 2 {
		select {
		case <-deadline:
			t.Fatal("loop stopped after a failed fetch")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A panicking collector is contained (recover → Fail) and the loop lives.
func TestCollectorPanicContained(t *testing.T) {
	var calls int32
	task := collectTask{
		name: "fake", domain: state.DomainField, interval: 10 * time.Millisecond,
		fetch: func(ctx context.Context) error {
			if atomic.AddInt32(&calls, 1) == 1 {
				panic("collector exploded")
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := state.NewStore(nil)
	go runCollector(ctx, store, task)

	// Survival: the loop keeps fetching after the panic.
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt32(&calls) < 3 {
		select {
		case <-deadline:
			t.Fatalf("loop died after panic; calls=%d", atomic.LoadInt32(&calls))
		case <-time.After(5 * time.Millisecond):
		}
	}
	// Containment: the panic was recorded as the domain's failure.
	v := store.View()
	st := v.Status(v.Now, state.DomainField)
	if !strings.Contains(st.LastError, "panicked") {
		t.Fatalf("panic not recorded as domain failure: %+v", st)
	}
}

// A source's health reaches the journal once per transition: the first
// failure, a changed failure and the recovery, never one line per tick.
func TestCollectorLogsTransitions(t *testing.T) {
	t.Parallel()
	var lines []string
	l := failLog{name: "fake", logf: func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }}
	for _, err := range []error{nil, errors.New("refused"), errors.New("refused"), errors.New("timeout"), nil, nil} {
		l.observe(err)
	}
	want := []string{"collector fake: refused", "collector fake: timeout", "collector fake: recovered"}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
}

// The section check names the dead collector, shows what the live one
// published, and fails the process.
func TestProbeOnceReport(t *testing.T) {
	t.Parallel()
	store := state.NewStore(nil)
	tasks := []collectTask{
		{name: "good", domain: state.DomainField, fetch: func(context.Context) error {
			store.SetField(state.Field{Hero: state.FieldIdle})
			return nil
		}},
		{name: "dead", domain: state.DomainDesk, fetch: func(context.Context) error {
			return errors.New("no such file")
		}},
		{name: "boom", domain: state.DomainRoster, fetch: func(context.Context) error { panic("exploded") }},
	}
	var out bytes.Buffer
	err := reportTasks(context.Background(), &out, store, tasks)
	if err == nil || !strings.Contains(err.Error(), "2 of 3") {
		t.Fatalf("err = %v, want 2 of 3 failed", err)
	}
	for _, want := range []string{`"hero":"idle"`, "FAIL dead", "no such file", "FAIL boom", "panicked"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report misses %q:\n%s", want, out.String())
		}
	}
	// All healthy: the same report with a clean exit.
	if err := reportTasks(context.Background(), &out, store, tasks[:1]); err != nil {
		t.Fatalf("healthy pass failed: %v", err)
	}
}

// Collectors declare their cadence for every domain they publish, and one
// failing fetch marks them all.
func TestCollectorDeclaresCadenceAndFailsEveryDomain(t *testing.T) {
	t.Parallel()
	store := state.NewStore(nil)
	ctx, cancel := context.WithCancel(context.Background())
	task := collectTask{
		name: "fake", domain: state.DomainCommand, also: []state.Domain{state.DomainQueue},
		interval: time.Hour,
		fetch:    func(context.Context) error { return errors.New("gone") },
	}
	wg := startCollectors(ctx, store, []collectTask{task})
	defer func() { cancel(); wg.Wait() }()
	deadline := time.After(2 * time.Second)
	for {
		v := store.View()
		cmd, q := v.Fresh.For(state.DomainCommand), v.Fresh.For(state.DomainQueue)
		if cmd.LastError != "" && q.LastError != "" {
			if cmd.Every != time.Hour || q.Every != time.Hour {
				t.Fatalf("cadence not declared: %+v %+v", cmd, q)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("failure did not reach every domain: %+v %+v", cmd, q)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Shutdown drains: cancel stops the loop promptly.
func TestCollectorShutdownDrains(t *testing.T) {
	task := collectTask{
		name: "fake", domain: state.DomainWeb, interval: time.Hour,
		fetch: func(ctx context.Context) error { return nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	store := state.NewStore(nil)
	wg := startCollectors(ctx, store, []collectTask{task})
	cancel()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("collector goroutine did not drain after cancel")
	}
}

// Alerts merge (wire-layer job): journal + fulfill + inquiries into ONE
// Alerts, worst-first, Anomalies = total item count.
func TestAlertMerger(t *testing.T) {
	store := state.NewStore(nil)
	m := newAlertMerger(store)
	m.setFulfill([]state.Alert{
		{Severity: state.SeverityWarn, Headline: "ORDER INBOX STALE"},
		{Severity: state.SeverityBad, Headline: "SITE INBOX WATCHER DOWN"},
	})
	m.setJournal([]state.Alert{
		{Severity: state.SeverityWarn, Headline: "backup delayed"},
	})
	m.setInquiries([]state.Alert{
		{Severity: state.SeverityWarn, Headline: "SITE-B INQUIRIES UNAVAILABLE"},
	})
	v := store.View()
	if v.Alerts.Anomalies != 4 {
		t.Fatalf("Anomalies = %d, want 4", v.Alerts.Anomalies)
	}
	if got := v.Alerts.Items[0].Severity; got != state.SeverityBad {
		t.Fatalf("items[0] = %s, want bad first", got)
	}
	// An update from any source republishes the full merge.
	m.setFulfill(nil)
	v = store.View()
	if v.Alerts.Anomalies != 2 {
		t.Fatalf("after fulfill clear: Anomalies = %d, want 2", v.Alerts.Anomalies)
	}
	m.setInquiries(nil)
	v = store.View()
	if v.Alerts.Anomalies != 1 {
		t.Fatalf("after inquiries clear: Anomalies = %d, want 1", v.Alerts.Anomalies)
	}
}

// Guard's tripwire heads the band among the bad rows: a decoy used is the
// first thing the wall says, whatever else stands red.
func TestATripwireHeadsTheAlertBand(t *testing.T) {
	t.Parallel()
	store := state.NewStore(nil)
	m := newAlertMerger(store)
	m.setJournal([]state.Alert{{Severity: state.SeverityBad, Headline: "FAIL converse-matrix"}})
	m.setWatch([]state.Alert{{Severity: state.SeverityBad, Headline: "WATCH DECOY USE"}})
	if got := store.View().Alerts.Items[0].Headline; got != "WATCH DECOY USE" {
		t.Fatalf("the band heads with %q", got)
	}
}

// Occupant upgrade: the heaviest process's classified label wins over the
// raw process name (I/O belongs to this wire layer).
func TestOverrideOccupants(t *testing.T) {
	proc := t.TempDir()
	writeCmdline := func(pid int, argv ...string) {
		p := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		body := strings.Join(argv, "\x00")
		if err := os.WriteFile(filepath.Join(p, "cmdline"), []byte(body+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCmdline(101, "llama-server", "-m", "/models/demo-27b-q6.gguf")
	writeCmdline(102, "worker-worker", "--slot", "3")

	heavy, light := int64(9000), int64(400)
	stats := state.GPUStats{Cards: []state.GPUCard{
		{ID: "card-a", Occupant: "llama-server"},
		{ID: "card-b", Occupant: "worker-worker"},
	}}
	snap := &gpumon.Snapshot{GPUs: []gpumon.GPU{
		{
			Index: 0, ProcessesKnown: true,
			Processes: []gpumon.Process{
				{PID: 102, Name: "worker-worker", UsedMemMiB: &light},
				{PID: 101, Name: "llama-server", UsedMemMiB: &heavy},
			},
		},
		{
			Index: 1, ProcessesKnown: true,
			Processes: []gpumon.Process{
				{PID: 102, Name: "worker-worker", UsedMemMiB: &light},
			},
		},
	}}
	cls := &gpumon.Classifier{ProcRoot: proc}
	overrideOccupants(&stats, snap, cls)

	heavyLabel := cls.Label(101)
	lightLabel := cls.Label(102)
	if heavyLabel == "" || heavyLabel == "UNKNOWN" {
		t.Fatalf("classifier unresolved for pid 101: %q", heavyLabel)
	}
	if stats.Cards[0].Occupant != heavyLabel {
		t.Fatalf("card card-a occupant = %q, want heaviest label %q",
			stats.Cards[0].Occupant, heavyLabel)
	}
	if stats.Cards[1].Occupant != lightLabel && lightLabel != "UNKNOWN" {
		t.Fatalf("card card-b occupant = %q, want %q", stats.Cards[1].Occupant, lightLabel)
	}
}
