package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// The production VRAMProbe's contract (INV-execution-5): an exact-card free
// VRAM measurement in bytes, and a loud, unprovable error otherwise — never a
// fabricated zero.

// probeRegistry loads a minimal registry carrying one pinned card.
func probeRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":[{"id":"model-coding","path":"/models/model-coding.gguf",
			"quantization":"Q6_K","context":4096,"kv_type":"q8_0","size_bytes":1073741824}]}`,
		"cards.json": `{"cards":[{"id":"GPU-TEST","uuid":"GPU-TEST-UUID-0000",
			"bdf":"0000:01:00.0","vram_floor_mb":64,"resident_lane":"model-coding"}]}`,
		"personas.json": `{"personas":[{"persona":"coder","model":"model-coding",
			"capabilities":["llm.coding"],"card_chain":["GPU-TEST"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load fixture: %v", err)
	}
	return reg
}

func TestVRAMProbeExactCardMeasurement(t *testing.T) {
	// POS: the measurement is the exact card's free VRAM in bytes, queried by
	// the card's pinned GPU UUID — and the query itself proves the exact-card
	// addressing (never "the first GPU").
	reg := probeRegistry(t)
	var gotName string
	var gotArgs []string
	p := &nvidiaSMIProbe{reg: reg, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte("23456\n"), nil
	}}

	free, err := p.FreeBytes(context.Background(), "GPU-TEST")
	if err != nil {
		t.Fatalf("FreeBytes: %v", err)
	}
	if free != 23456<<20 {
		t.Errorf("free bytes = %d, want %d (23456 MiB)", free, 23456<<20)
	}
	if gotName != "nvidia-smi" {
		t.Errorf("probe ran %q, want nvidia-smi", gotName)
	}
	wantArg := "--id=GPU-TEST-UUID-0000"
	if !containsArg(gotArgs, wantArg) {
		t.Errorf("probe args %q missing %s (the measurement must address the exact card)", gotArgs, wantArg)
	}
}

func TestVRAMProbeUnprovableMeasurementsError(t *testing.T) {
	// NEG: every unprovable measurement is an error, never a fabricated zero
	// (an unproven drain keeps the job boundary fail-closed).
	reg := probeRegistry(t)
	cases := []struct {
		name string
		card string
		out  []byte
		err  error
	}{
		{"unknown card", "GPU-NOPE", []byte("100\n"), nil},
		{"command failure", "GPU-TEST", nil, errors.New("nvidia-smi: no devices found")},
		{"garbage answer", "GPU-TEST", []byte("N/A\n"), nil},
		{"empty answer", "GPU-TEST", []byte("\n"), nil},
		{"negative answer", "GPU-TEST", []byte("-5\n"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &nvidiaSMIProbe{reg: reg, run: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return tc.out, tc.err
			}}
			free, err := p.FreeBytes(context.Background(), tc.card)
			if err == nil {
				t.Fatalf("FreeBytes = %d, want an error (an unprovable measurement must never read as a number)", free)
			}
			if free != 0 {
				t.Errorf("FreeBytes returned %d alongside the error, want 0", free)
			}
		})
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
