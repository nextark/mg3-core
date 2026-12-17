package oomguard

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"
)

func TestSetLimitInstallsAndRestores(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	old := SetLimit(3 << 30)
	if old != prev {
		t.Fatalf("SetLimit returned previous %d, want %d", old, prev)
	}
	if got := debug.SetMemoryLimit(-1); got != 3<<30 {
		t.Fatalf("limit after SetLimit = %d, want %d", got, int64(3<<30))
	}
}

func TestSetLimitNonPositiveLeavesRuntime(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	SetLimit(1 << 30)
	if got := SetLimit(0); got != 1<<30 {
		t.Fatalf("SetLimit(0) should return current %d, got %d", int64(1<<30), got)
	}
	if got := debug.SetMemoryLimit(-1); got != 1<<30 {
		t.Fatalf("SetLimit(0) must not change the limit, got %d", got)
	}
}

func TestSetScoreWritesAndValidates(t *testing.T) {
	f := filepath.Join(t.TempDir(), "oom_score_adj")
	if err := os.WriteFile(f, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	saved := oomScoreAdjustPath
	oomScoreAdjustPath = f
	t.Cleanup(func() { oomScoreAdjustPath = saved })

	if err := SetScore(600); err != nil {
		t.Fatalf("SetScore(600): %v", err)
	}
	raw, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "600" {
		t.Fatalf("oom_score_adj = %q, want \"600\"", raw)
	}

	for _, bad := range []int{-1001, 1001} {
		if err := SetScore(bad); err == nil {
			t.Fatalf("SetScore(%d) must fail validation", bad)
		}
	}
	if raw, _ = os.ReadFile(f); string(raw) != "600" {
		t.Fatalf("failed SetScore must not write; got %q", raw)
	}
}

func TestSetScoreProcfsErrorIsLoud(t *testing.T) {
	saved := oomScoreAdjustPath
	oomScoreAdjustPath = filepath.Join(t.TempDir(), "missing", "oom_score_adj")
	t.Cleanup(func() { oomScoreAdjustPath = saved })

	err := SetScore(1)
	if err == nil {
		t.Fatal("SetScore against a missing path must return an error")
	}
	if got := strconv.Itoa(1); got != "1" { // sanity: the value we intended
		t.Fatal("unreachable")
	}
}
