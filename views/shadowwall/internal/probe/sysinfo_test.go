package probe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeProc builds a synthetic /proc fixture set in a temp dir — tests
// never read the live /proc.
func writeProc(t *testing.T, loadavg, meminfo, stat string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"loadavg": loadavg, "meminfo": meminfo, "stat": stat,
	} {
		if body == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const (
	fixMemInfo = "MemTotal:       16326540 kB\n" +
		"MemFree:         1000000 kB\n" +
		"MemAvailable:    8326540 kB\n" +
		"Buffers:          100000 kB\n"
	fixStat1 = "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 50 0 50 400 0 0 0 0 0 0\n"
	fixStat2 = "cpu  150 0 150 850 0 0 0 0 0 0\ncpu0 75 0 75 425 0 0 0 0 0 0\n"
)

func signalValue(t *testing.T, sigs []Signal, name string) (float64, bool) {
	t.Helper()
	for _, s := range sigs {
		if s.Name == name {
			return s.Value, true
		}
	}
	return 0, false
}

func TestCollectParsesFixtures(t *testing.T) {
	dir := writeProc(t, "0.42 0.31 0.22 1/731 12345\n", fixMemInfo, fixStat1)
	s := &SysInfo{ProcRoot: dir, Every: 2 * time.Second, Now: time.Now}

	sigs, err := s.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for name, want := range map[string]float64{
		SignalLoad1:  0.42,
		SignalLoad5:  0.31,
		SignalLoad15: 0.22,
	} {
		got, ok := signalValue(t, sigs, name)
		if !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", name, got, ok, want)
		}
	}
	total, ok := signalValue(t, sigs, SignalMemTotalBytes)
	if !ok || total != 16326540*1024 {
		t.Errorf("mem_total_bytes = %v", total)
	}
	used, ok := signalValue(t, sigs, SignalMemUsedBytes)
	if !ok || used != (16326540-8326540)*1024 {
		t.Errorf("mem_used_bytes = %v", used)
	}
	if _, ok := signalValue(t, sigs, SignalCPUPct); ok {
		t.Error("cpu_pct present on first collect (no delta yet)")
	}
}

func TestCPUPctIsDeltaOverTicks(t *testing.T) {
	dir := writeProc(t, "0.42 0.31 0.22 1/731 12345\n", fixMemInfo, fixStat1)
	s := &SysInfo{ProcRoot: dir, Every: 2 * time.Second, Now: time.Now}
	if _, err := s.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Second sample: busy 200→300 (Δ100) of total 1000→1150 (Δ150) → 66.7%.
	writeProcInto(t, dir, "stat", fixStat2)
	sigs, err := s.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pct, ok := signalValue(t, sigs, SignalCPUPct)
	if !ok {
		t.Fatal("cpu_pct missing on second collect")
	}
	want := 100 * 100.0 / 150.0
	if pct < want-0.01 || pct > want+0.01 {
		t.Errorf("cpu_pct = %v, want %v", pct, want)
	}
}

func TestCollectErrorMarksFailure(t *testing.T) {
	dir := writeProc(t, "0.42 0.31 0.22 1/731 12345\n", fixMemInfo, fixStat1)
	s := &SysInfo{ProcRoot: dir, Every: 2 * time.Second, Now: time.Now}
	os.Remove(filepath.Join(dir, "loadavg"))
	if _, err := s.Collect(context.Background()); err == nil {
		t.Fatal("Collect with missing loadavg: want error, got nil")
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	cases := []struct {
		name, loadavg, meminfo, stat string
	}{
		{"short loadavg", "0.42 0.31\n", fixMemInfo, fixStat1},
		{"bad loadavg float", "x 0.31 0.22 1/1 1\n", fixMemInfo, fixStat1},
		{"no MemTotal", "0.1 0.1 0.1 1/1 1\n", "MemFree: 1 kB\n", fixStat1},
		{"avail over total", "0.1 0.1 0.1 1/1 1\n",
			"MemTotal: 1 kB\nMemAvailable: 2 kB\n", fixStat1},
		{"no cpu line", "0.1 0.1 0.1 1/1 1\n", fixMemInfo, "cpu0 1 0 0 1 0 0 0 0\n"},
		{"short cpu line", "0.1 0.1 0.1 1/1 1\n", fixMemInfo, "cpu 1 0 0\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeProc(t, tc.loadavg, tc.meminfo, tc.stat)
			s := &SysInfo{ProcRoot: dir, Every: time.Second, Now: time.Now}
			if _, err := s.Collect(context.Background()); err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

func writeProcInto(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSysInfoDefaults(t *testing.T) {
	s := NewSysInfo()
	if s.ID() != "sys" {
		t.Errorf("ID = %q", s.ID())
	}
	if s.Interval() != 2*time.Second {
		t.Errorf("Interval = %v", s.Interval())
	}
}
