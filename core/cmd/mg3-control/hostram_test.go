package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The ledger's probe reads MemAvailable and a unit's cgroup anon; an unreadable
// fact is an error, never a fabricated zero (INV-arbiter-13: unknown never fits).
func TestHostRAMProbeReadsMemAvailableAndAnon(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(meminfo, "MemTotal:       65536000 kB\nMemFree:  100 kB\nMemAvailable:   50000000 kB\n")
	write(filepath.Join(dir, "cg", "aigpu.slice", "u.service", "memory.stat"), "anon 4096\nfile 999999\n")
	write(filepath.Join(dir, "cg", "c.slice", "memory.stat"), "file 1\nanon 8192\n")
	write(filepath.Join(dir, "cg", "bad.service", "memory.stat"), "file 1\n")
	show := func(unit string) (string, error) {
		switch unit {
		case "u.service":
			return "ControlGroup=/aigpu.slice/u.service\n", nil
		case comfySlice:
			return "ControlGroup=/c.slice\n", nil
		case "stopped.service":
			return "ControlGroup=\n", nil
		case "gone.service":
			return "ControlGroup=/gone.service\n", nil
		case "bad.service":
			return "ControlGroup=/bad.service\n", nil
		}
		return "", errors.New("systemctl failed")
	}
	p := hostRAMProbe(show, filepath.Join(dir, "cg"), meminfo)
	if n, err := p.Available(); err != nil || n != 50000000<<10 {
		t.Fatalf("Available = %d, %v", n, err)
	}
	for unit, want := range map[string]int64{"u.service": 4096, "stopped.service": 0, "gone.service": 0} {
		if n, err := p.Anon(unit); err != nil || n != want {
			t.Errorf("Anon(%s) = %d, %v; want %d", unit, n, err, want)
		}
	}
	if n, err := p.ExternalAnon(); err != nil || n != 8192 {
		t.Fatalf("ExternalAnon = %d, %v", n, err)
	}
	for _, unit := range []string{"bad.service", "unknown.service"} {
		if _, err := p.Anon(unit); err == nil {
			t.Errorf("Anon(%s) must be an error", unit)
		}
	}
	write(meminfo, "MemTotal: 1 kB\n")
	if _, err := p.Available(); err == nil {
		t.Fatal("a meminfo without MemAvailable must be an error")
	}
	if _, err := hostRAMProbe(show, dir, filepath.Join(dir, "none")).Available(); err == nil {
		t.Fatal("an unreadable meminfo must be an error")
	}
}
