package lifecycle

// The INV-execution-18 demand-preemption default (75s) lives in mirrors:
// lifecycle.DefaultDemandPreemption (this package), core/config's reader
// default (executionknobs.go), and the shared spec schema's default
// (shared/spec/card.json). This test binds them: a drift in any mirror fails
// here (the residual "default 75 lives in mirrors with no cross-mirror equality
// test" — P5 review). The private deployment's own contract mirror is bound by
// the private repo's tests, not here.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// repoRootFor walks up from the checkout's test working directory to the
// module root (paths are derived from the checkout, never hard-coded).
func repoRootFor(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("repo root not found above %s", dir)
		}
		dir = parent
	}
}

// fileInt reads the first integer captured by re in the named repo file.
func fileInt(t *testing.T, root, rel string, re *regexp.Regexp) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s: pattern %s not found", rel, re)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return n
}

// TestDemandPreemptionDefaultMirrorsAgree binds the mirrors of the documented
// default that ship with the kernel to the Go constant.
func TestDemandPreemptionDefaultMirrorsAgree(t *testing.T) {
	want := DefaultDemandPreemption / time.Second // 75
	root := repoRootFor(t)

	goConfig := fileInt(t, root, "core/config/executionknobs.go",
		regexp.MustCompile(`defaultDemandPreemptionSeconds\s*=\s*(\d+)`))

	// The shared spec schema's default for demand_preemption_seconds.
	raw, err := os.ReadFile(filepath.Join(root, "shared/spec/card.json"))
	if err != nil {
		t.Fatalf("read shared/spec/card.json: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse shared/spec/card.json: %v", err)
	}
	defs, ok := schema["$defs"].(map[string]any)
	if !ok {
		t.Fatalf("spec schema: no $defs block")
	}
	execBlock, ok := defs["ExecutionBlock"].(map[string]any)
	if !ok {
		t.Fatalf("spec schema: no ExecutionBlock def")
	}
	props, ok := execBlock["properties"].(map[string]any)
	if !ok {
		t.Fatalf("spec schema: ExecutionBlock has no properties")
	}
	specDefault, ok := props["demand_preemption_seconds"].(map[string]any)["default"].(float64)
	if !ok {
		t.Fatalf("spec schema: no demand_preemption_seconds default")
	}

	for name, got := range map[string]int64{
		"core/config reader default": int64(goConfig),
		"shared spec schema default": int64(specDefault),
	} {
		if got != int64(want) {
			t.Errorf("%s = %d, want %d (lifecycle.DefaultDemandPreemption): the default's mirrors drifted", name, got, want)
		}
	}
	if DefaultDemandPreemption != 75*time.Second {
		t.Errorf("DefaultDemandPreemption = %s, want 75s (the documented INV-execution-18 default)", DefaultDemandPreemption)
	}
}