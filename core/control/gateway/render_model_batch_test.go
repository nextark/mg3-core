package gateway

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

func TestPhotoHandoffRetainsActualModelAndBatchesReadyPhotos(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	add := func(ref, model string, priority string) queue.Job {
		t.Helper()
		j, _, err := f.q.AdmitRender(queue.RenderInput{Executor: "persona-a", ExternalRef: ref,
			Priority: json.Number(priority), Model: model, Media: "image", Cards: []string{laneCardB}})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	first := add("101.0", "flux3", "1")
	a := f.assign("photos", laneCardB)
	if a == nil || a.JobID != first.JobID {
		t.Fatalf("first assignment: %+v", a)
	}
	f.clk.advance(time.Second)
	krea := add("102.0", "krea2", "1")
	f.clk.advance(15*time.Minute - time.Second) // Past the coder window, just short of the render boundary.
	flux := add("103.0", "flux3", "1")
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
		t.Fatalf("first finish: %d", st)
	}
	if rt := f.s.render.RenderRuntime(laneCardB); rt != "render:flux3" {
		t.Fatalf("resident after finish = %q; older queued Krea has not run", rt)
	}
	b := f.assign("photos", laneCardB)
	if b == nil || b.JobID != flux.JobID || b.LeaseID != a.LeaseID {
		t.Fatalf("second assignment: %+v; want the ready FLUX.3 photo on lease %s", b, a.LeaseID)
	}
	if st, _ := f.finish(b, "done", ""); st != http.StatusOK {
		t.Fatalf("second finish: %d", st)
	}
	if rt := f.s.render.RenderRuntime(laneCardB); rt != "render:flux3" {
		t.Fatalf("resident before Krea is assigned = %q, want last actual runtime", rt)
	}
	c := f.assign("photos", laneCardB)
	if c == nil || c.JobID != krea.JobID {
		t.Fatalf("last assignment: %+v, want Krea after FLUX.3 drains", c)
	}
}

func TestPhotoHandoffYieldsToStrongerOrDueWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, first, waiting string
		wait                 time.Duration
	}{
		{"stronger", "2", "1", time.Second},
		{"due", "1", "1", 15 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLaneFixture(t)
			add := func(ref, model, priority string) queue.Job {
				t.Helper()
				j, _, err := f.q.AdmitRender(queue.RenderInput{Executor: "persona-a", ExternalRef: ref,
					Priority: json.Number(priority), Model: model, Media: "image", Cards: []string{laneCardB}})
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			add("201.0", "flux3", tc.first)
			a := f.assign("photos", laneCardB)
			if a == nil {
				t.Fatal("missing first FLUX.3 assignment")
			}
			krea := add("202.0", "krea2", tc.waiting)
			f.clk.advance(tc.wait)
			add("203.0", "flux3", tc.first)
			if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
				t.Fatalf("first finish: %d", st)
			}
			b := f.assign("photos", laneCardB)
			if b == nil || b.JobID != krea.JobID {
				t.Fatalf("second assignment: %+v; want stronger or due Krea", b)
			}
		})
	}
}
