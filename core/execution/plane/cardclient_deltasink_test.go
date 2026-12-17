package plane

// cardclient_deltasink_test.go — the concurrent delta routing of the local
// card entry (INV-execution-1 as amended). Reviewer's 2026-12-05 review found the
// production client implemented only the card-wide slot.DeltaSink: two
// concurrent generations on one card could each read the OTHER's sink after the
// readiness wait, so one caller received another caller's tokens (the
// cross-job bleed). The fix gives cardClient the per-job slot.JobDeltaSink
// seam and resolves Complete's delta callback by job id. This test overlaps
// two real card-client requests against one fake SSE backend and asserts each
// job's deltas reach only its own sink.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// sseFor streams one job's own content chunks, labelled so a cross-job bleed
// is visible: every delta a job receives must carry its OWN label.
func sseFor(label string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "data: {\"id\":\"c-%s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"%s-1\"},\"finish_reason\":null}]}\n\n", label, label)
	fmt.Fprintf(&b, "data: {\"id\":\"c-%s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s-2\"},\"finish_reason\":\"stop\"}]}\n\n", label, label)
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// TestCardClientConcurrentDeltasNeverCrossJobs is the acceptance for the
// cross-job bleed: two Complete calls in flight at once, each with its own
// per-job sink installed through SetJobDeltaSink, overlapping readiness and
// completion. Every delta jobA receives carries jobA's label and every delta
// jobB receives carries jobB's — no caller ever sees the other's tokens.
func TestCardClientConcurrentDeltasNeverCrossJobs(t *testing.T) {
	// The fake backend answers each job with ITS OWN labelled SSE stream (the
	// label is the first content chunk; the backend sees which job is asking
	// from the stream the actor asked for — here we route by a per-job marker
	// the test controls: jobA's request and jobB's request are told apart by
	// the content of the payload the test sends).
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		label := "jobA"
		if strings.Contains(string(raw), "jobB-marker") {
			label = "jobB"
		}
		mu.Lock()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFor(label))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	models := `{"models": {"model-coding": {"id": "model-coding",
      "path": "/var/lib/mg3/models/model-coding.gguf",
      "host_ram_bytes":1,"unit": {"name": "` + ccUnitName + `", "host": "127.0.0.1", "port": ` + u.Port() + `, "advertised": "model-coding"}}}}`
	reg := wPRegistry(t, "http://127.0.0.1:59993", 300)
	sp := newCCUnits()
	probe := &dsProbe{}
	probe.set(true) // ready: both runs forward immediately and overlap
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion: lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:  func(lifecycle.StartSpec) lifecycle.Probe { return probe },
		VRAM:      dsVRAM{},
		StateOut:  func(string) {},
		UnitControl: sp,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	card := "GPU-11111111-2222-3333-4444-555555555555"
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}

	// Install each job's OWN sink (the actor's installRunDelta path): the sink
	// records the deltas that reach it.
	var gotA, gotB []string
	var recMu sync.Mutex
	cc.SetJobDeltaSink("jobA", func(delta string) {
		recMu.Lock()
		gotA = append(gotA, delta)
		recMu.Unlock()
	})
	cc.SetJobDeltaSink("jobB", func(delta string) {
		recMu.Lock()
		gotB = append(gotB, delta)
		recMu.Unlock()
	})

	// Overlap two real completions: jobA and jobB in flight at once.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	run := func(jobID, payload string) {
		defer wg.Done()
		res, err := cc.Complete(context.Background(), jobID, json.RawMessage(payload), "card-A")
		if err == nil && len(res.Payload) == 0 {
			err = fmt.Errorf("job %s: empty result", jobID)
		}
		errs <- err
	}
	wg.Add(2)
	go run("jobA", `{"messages":[],"content":"jobA-marker"}`)
	go run("jobB", `{"messages":[],"content":"jobB-marker"}`)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent completion: %v", err)
		}
	}

	recMu.Lock()
	defer recMu.Unlock()
	// Each job's deltas reached its own sink and ONLY its own sink.
	if len(gotA) == 0 {
		t.Fatalf("jobA received no deltas")
	}
	if len(gotB) == 0 {
		t.Fatalf("jobB received no deltas")
	}
	for _, d := range gotA {
		if !strings.Contains(d, "jobA") {
			t.Errorf("jobA's sink received a delta that is not jobA's (cross-job bleed): %q", d)
		}
	}
	for _, d := range gotB {
		if !strings.Contains(d, "jobB") {
			t.Errorf("jobB's sink received a delta that is not jobB's (cross-job bleed): %q", d)
		}
	}
}
