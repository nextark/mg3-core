package queue

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// The `card@model` pin on the queue side (INV-config-12, 2026-11-11): a
// `current` persona's pinned entry is that entry's runtime for every
// queue-side consumer of "the job's runtime" — the G5 stickiness identity and
// the demand unit — exactly as for a persona bound to that model; a bare
// entry still names no runtime. Chain order and eligibility are untouched.

func pinQueue(t *testing.T) *Queue {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "card.q5": {"id":"card.q5","path":"/m/q5.gguf","quantization":"Q5_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "model-card": {"id":"model-card","path":"/m/q6.gguf","quantization":"Q6_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "big.x": {"id":"big.x","path":"/m/x.gguf","quantization":"Q3","context":4096,"kv_type":"q8_0","size_bytes":1000000,"host_ram_exclusion":true}}}`,
		"cards.json": `{
		  "GPU-A": {"uuid":"GPU-A-0","bdf":"0000:01:00.0","vram_floor_mb":100,"resident_lane":"card.q5",
		    "resident_model_key":"card.q5","swappable_model_keys":["model-card","big.x"]},
		  "GPU-B": {"uuid":"GPU-B-0","bdf":"0000:02:00.0","vram_floor_mb":100,"resident_lane":"card.q5",
		    "resident_model_key":"card.q5"},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"pinned","capabilities":["llm.chat"],"model":"current","card_chain":["GPU-A@big.x","GPU-B@card.q5"],"default_priority":3},
		  {"persona":"bound","capabilities":["llm.chat"],"model":"big.x","card_chain":["GPU-A"],"default_priority":3},
		  {"persona":"bare","capabilities":["llm.chat"],"model":"current","card_chain":["GPU-A","GPU-B"],"default_priority":3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	q := newFromStore(reg, newTempStore(t, "pin"), Options{Clock: NewFakeClock(time.Unix(1_730_000_000, 0))})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func TestChainPinIsTheEntrysRuntimeOnTheQueueSide(t *testing.T) {
	t.Parallel()
	q := pinQueue(t)
	job := func(persona string) Job {
		v := 3
		r := q.Admit(AdmitInput{Subject: "s:" + persona, Persona: persona, Priority: &v})
		if r.Error != nil {
			t.Fatalf("admit %s: %v", persona, r.Error)
		}
		return *r.Job
	}
	pinned, bound, bare := job("pinned"), job("bound"), job("bare")

	for _, tc := range []struct {
		name         string
		j            Job
		entry        string
		unit         string
		excluded     bool
		stickyIdent  string
		chainOrdered []string
	}{
		// the pin on the first entry behaves exactly like the bound persona
		{"pinned first entry", pinned, "GPU-A", "big.x", true, "big.x", []string{"GPU-A", "GPU-B"}},
		{"bound persona", bound, "GPU-A", "big.x", true, "big.x", []string{"GPU-A"}},
		// a later entry's own pin is that entry's demand unit
		{"pinned later entry", pinned, "GPU-B", "card.q5", false, "big.x", []string{"GPU-A", "GPU-B"}},
		// a bare entry of a current persona still names no runtime
		{"bare entry", bare, "GPU-A", "", false, "", []string{"GPU-A", "GPU-B"}},
	} {
		unit, excluded := q.demandUnit(tc.j, tc.entry)
		if unit != tc.unit || excluded != tc.excluded {
			t.Errorf("%s: demandUnit = (%q,%v), want (%q,%v)", tc.name, unit, excluded, tc.unit, tc.excluded)
		}
		if got := q.order.runtimeFor(tc.j); got != tc.stickyIdent {
			t.Errorf("%s: runtimeFor = %q, want %q", tc.name, got, tc.stickyIdent)
		}
		got := q.order.chainFor(tc.j)
		if len(got) != len(tc.chainOrdered) {
			t.Fatalf("%s: chain = %v, want %v", tc.name, got, tc.chainOrdered)
		}
		for i := range got {
			if got[i] != tc.chainOrdered[i] {
				t.Errorf("%s: chain = %v, want %v (INV-config-12: bare targets, declared order)", tc.name, got, tc.chainOrdered)
			}
		}
	}
}
