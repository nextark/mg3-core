package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadCPUTemp(t *testing.T) {
	root := t.TempDir()
	hw := filepath.Join(root, "hwmon0")
	if err := os.MkdirAll(hw, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(hw, "name"), []byte("k10temp\n"), 0o644)
	os.WriteFile(filepath.Join(hw, "temp1_input"), []byte("55250\n"), 0o644)
	os.WriteFile(filepath.Join(hw, "temp1_label"), []byte("Tctl\n"), 0o644)
	v, label, ok := readCPUTemp(root)
	if !ok || v < 55 || v > 56 || label != "TCTL" {
		t.Fatalf("readCPUTemp = %v %q %v", v, label, ok)
	}
	// Nonsense readings are absent, never 0°.
	os.WriteFile(filepath.Join(hw, "temp1_input"), []byte("1000000\n"), 0o644)
	if _, _, ok := readCPUTemp(root); ok {
		t.Fatal("1000°C nonsense reading accepted")
	}
	// Thermal zone fallback.
	os.RemoveAll(hw)
	tz := filepath.Join(root, "thermal_zone0")
	os.MkdirAll(tz, 0o755)
	os.WriteFile(filepath.Join(tz, "type"), []byte("x86_pkg_temp\n"), 0o644)
	os.WriteFile(filepath.Join(tz, "temp"), []byte("47000\n"), 0o644)
	v, label, ok = readCPUTemp(root)
	if !ok || v < 46 || v > 48 || label != "PACKAGE" {
		t.Fatalf("thermal fallback = %v %q %v", v, label, ok)
	}
}
