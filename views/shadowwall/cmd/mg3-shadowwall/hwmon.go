package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// readCPUTemp reads the CPU package temperature from the hwmon/thermal
// sysfs trees (the old wall's _system.py:100-175 vocabulary). Values are
// millidegrees; nonsense readings (outside [-20, 200] °C) are rejected —
// a dead sensor reads as absent, never as 0°. The sensor label tells the
// truth ("TCTL", "PACKAGE", "CPU") and is shown with the value.
func readCPUTemp(root string) (float64, string, bool) {
	// Preferred: hwmon chips whose name identifies the CPU package.
	for _, dir := range sortedDir(root) {
		chip := filepath.Join(root, dir)
		if !strings.HasPrefix(dir, "hwmon") {
			continue
		}
		name := readFileTrim(filepath.Join(chip, "name"))
		if !cpuChip(name) {
			continue
		}
		if v, label, ok := readTemps(chip, tempLabel(name)); ok {
			return v, label, true
		}
	}
	// Fallback: thermal zones.
	for _, dir := range sortedDir(root) {
		if !strings.HasPrefix(dir, "thermal") {
			continue
		}
		zone := filepath.Join(root, dir)
		typ := readFileTrim(filepath.Join(zone, "type"))
		if !cpuZone(typ) {
			continue
		}
		if v, ok := readMilli(filepath.Join(zone, "temp")); ok {
			return v, thermalLabel(typ), true
		}
	}
	return 0, "", false
}

func cpuChip(name string) bool {
	n := strings.ToUpper(name)
	return n == "K10TEMP" || n == "CORETEMP" || n == "ZENPOWER" ||
		strings.Contains(n, "CPU") || strings.Contains(n, "TCTL")
}

func cpuZone(typ string) bool {
	t := strings.ToLower(typ)
	return strings.Contains(t, "cpu") || strings.Contains(t, "x86_pkg") ||
		strings.Contains(t, "soc") || strings.Contains(t, "k10temp")
}

func tempLabel(chip string) string {
	n := strings.ToUpper(chip)
	switch {
	case strings.Contains(n, "K10TEMP"), strings.Contains(n, "ZENPOWER"), strings.Contains(n, "TCTL"):
		return "TCTL"
	case strings.Contains(n, "CORETEMP"):
		return "PACKAGE"
	}
	return "CPU"
}

func thermalLabel(typ string) string {
	t := strings.ToUpper(typ)
	if strings.Contains(t, "PKG") {
		return "PACKAGE"
	}
	return "CPU"
}

// readTemps scans a hwmon chip's temp*_input files, preferring the
// Tctl/Package-labelled one, and returns the first sane reading.
func readTemps(chip, fallback string) (float64, string, bool) {
	files := sortedDir(chip)
	for _, f := range files {
		if !strings.HasPrefix(f, "temp") || !strings.HasSuffix(f, "_input") {
			continue
		}
		label := readFileTrim(filepath.Join(chip, strings.TrimSuffix(f, "_input")+"_label"))
		v, ok := readMilli(filepath.Join(chip, f))
		if !ok {
			continue
		}
		up := strings.ToUpper(label)
		if strings.Contains(up, "TCTL") || strings.Contains(up, "PACKAGE") || label == "" {
			l := fallback
			if label != "" {
				l = up
			}
			return v, l, true
		}
	}
	// No preferred label: first sane reading.
	for _, f := range files {
		if strings.HasPrefix(f, "temp") && strings.HasSuffix(f, "_input") {
			if v, ok := readMilli(filepath.Join(chip, f)); ok {
				return v, fallback, true
			}
		}
	}
	return 0, "", false
}

func readMilli(path string) (float64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return 0, false
	}
	c := n / 1000
	if c < -20 || c > 200 { // nonsense readings are absent, never 0°
		return 0, false
	}
	return c, true
}

func readFileTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func sortedDir(root string) []string {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	// ReadDir is already sorted by name; keep it deterministic.
	return out
}
