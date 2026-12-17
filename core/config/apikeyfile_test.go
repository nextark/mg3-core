package config_test

// The api_key_file timing contract (INV-config-9's rule, shape-when-present,
// timing ruling 2026-10-27): the parse validates the key file's shape when
// the file is PRESENT (a mis-provisioned file fails the load NAMED), but an
// ABSENT file never fails the config load — its named failure comes at the
// client read (ReadAPIKey fails named at start). The deployed
// spec therefore parses on hosts without the site secret provisioned (the
// deployed path is /var/lib/mg3/secrets/backend_api.key).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// unitRaw renders one models.json entry container whose unit names one key file.
func unitRaw(port int, keyFile string) string {
	return fmt.Sprintf(`{"m": {"host_ram_bytes":1,"unit": {"name": "mg3-llm-m.service", "host": "127.0.0.1", "port": %d, "advertised": "m", "api_key_file": %q}}}`, port, keyFile)
}

func writeKey(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backend_api.key")
	if err := os.WriteFile(path, []byte("fixture-key\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// POS: an absent key file is deferred, never a parse failure — and the named
// failure is still there when the credential is actually used.
func TestAPIKeyFileAbsentDefersToUseNamed(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "no-such.key")
	units, err := config.ParseManagedUnits([]byte(unitRaw(18500, absent)))
	if err != nil {
		t.Fatalf("ParseManagedUnits must not fail on an absent key file (shape-when-present): %v", err)
	}
	if units["m"] == nil || units["m"].APIKeyFile != absent {
		t.Fatalf("unit must carry the declared path, got %+v", units["m"])
	}
	if _, err := config.ReadAPIKey(absent); err == nil {
		t.Fatal("ReadAPIKey on an absent file must fail named")
	} else if !strings.Contains(err.Error(), absent) {
		t.Fatalf("named read failure %q must name the path", err)
	}
	t.Logf("deferred named failure at use: %v", err)
}

// NEG: a PRESENT but mis-provisioned key file still fails the parse NAMED
// (INV-config-9) — shape-when-present is not shape-never.
func TestAPIKeyFilePresentBadShapeFailsParseNamed(t *testing.T) {
	dir := t.TempDir()
	world := filepath.Join(dir, "world.key")
	if err := os.WriteFile(world, []byte("fixture-key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := config.ParseManagedUnits([]byte(unitRaw(18501, world)))
	if err == nil {
		t.Fatal("a world-accessible key file must fail the parse named")
	}
	for _, want := range []string{"unit.api_key_file", world, "accessible to others"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("parse failure %q must name %q", err, want)
		}
	}
	t.Logf("named parse failure: %v", err)

	_, err = config.ParseManagedUnits([]byte(unitRaw(18502, dir)))
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a directory as key file must fail named, got %v", err)
	}
}

// POS contrast: a correctly provisioned file parses.
func TestAPIKeyFilePresentGoodShapeParses(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o660} {
		key := writeKey(t, mode)
		units, err := config.ParseManagedUnits([]byte(unitRaw(18503, key)))
		if err != nil {
			t.Fatalf("mode %04o key file must parse: %v", mode, err)
		}
		if units["m"].APIKeyFile != key {
			t.Fatalf("unit carries %q, want %q", units["m"].APIKeyFile, key)
		}
	}
}
