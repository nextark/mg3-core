package gateway

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// core/control/store-schemas.txt is what mg3-revert reads to refuse a revert
// that would take a store's schema back below the live store's. This pin
// keeps the package's line there equal to the schema the code reads.
func TestSchemaVersionIsTheManifestsLine(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../store-schemas.txt")
	if err != nil {
		t.Fatalf("read the store-schema manifest: %v", err)
	}
	want := fmt.Sprintf("\ngenerations.sqlite3 %d\n", genSchemaVersion)
	if !strings.Contains("\n"+string(raw), want) {
		t.Fatalf("core/control/store-schemas.txt lacks the line %q: a schema step moves the code and the manifest in one commit", strings.TrimSpace(want))
	}
}
