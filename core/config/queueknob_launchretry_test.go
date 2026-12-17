package config

// queueknob_launchretry_test.go — queue.launch_retry_limit (CORE_REQUESTS
// 2026-12-12): the bounded per-job launch re-queue count. Default 3; a declared
// value reads back; an out-of-range value fails the load naming the field.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func launchRetryFixture(t *testing.T, queueBlock string) (*Registry, error) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json":   `{"models":{"r":{"id":"r","path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false},"remote":{"id":"remote","path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false}}}`,
		"cards.json":    `{"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"r","resident_model_key":"r"}],"queue":` + queueBlock + `}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":["A"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Load(dir)
}

func TestLaunchRetryLimitDefaultsToThree(t *testing.T) {
	t.Parallel()
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := reg.LaunchRetryLimit(); got != 3 {
		t.Fatalf("LaunchRetryLimit() = %d, want 3 (the default)", got)
	}
}

func TestALaunchRetryLimitDeclarationReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200},"launch_retry_limit":5}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := reg.LaunchRetryLimit(); got != 5 {
		t.Fatalf("LaunchRetryLimit() = %d, want 5", got)
	}
}

func TestAnOutOfRangeLaunchRetryLimitFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	_, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200},"launch_retry_limit":0}`)
	if err == nil || !strings.Contains(err.Error(), "launch_retry_limit") {
		t.Fatalf("err = %v, want it to name launch_retry_limit", err)
	}
}
