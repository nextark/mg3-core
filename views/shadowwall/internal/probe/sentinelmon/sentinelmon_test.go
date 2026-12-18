package sentinelmon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func door(t *testing.T, status int, body string) *Collector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sentinel/incidents" || r.URL.RawQuery != "state=open" {
			t.Errorf("read %s %s?%s: the wall reads the open incidents only", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	// The fixture verifies the request and response, not the latency of the
	// local scheduler. Use the test runner's deadline for its server.
	collector := New()
	collector.Door, collector.Client = srv.URL, srv.Client()
	collector.Now = func() time.Time { return time.Unix(1793800100, 0) }
	if deadline, ok := t.Deadline(); ok {
		collector.Timeout = time.Until(deadline)
	}
	return collector
}

// The frozen contract's own sample parses: the probe speaks the sentinel's shape.
func TestTheSpecSampleParses(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("testdata", "incidents.valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	incidents, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 2 || incidents[0].Class != "decoy_use" || incidents[0].OpenedAt != 1793800000 || incidents[0].ClosedAt != 0 ||
		incidents[1].ClosedBy != "condition_cleared" || incidents[1].ClosedAt == 0 {
		t.Fatalf("incidents %+v", incidents)
	}
}

// The wall asks for the open incidents (the door's handler checks the query);
// a closed one in the answer is the door breaking that, named, never a row.
func TestAClosedIncidentInAnOpenAnswerIsRefused(t *testing.T) {
	t.Parallel()
	open := `{"id":"3f2a91c0d4e5f607","class":"decoy_use","host":"host-c","subject":"s","detail":"","severity":"critical","evidence":"","opened_at":1793800000,"told_at":0,"closed_at":0,"closed_by":""}`
	snap, err := door(t, http.StatusOK, `{"incidents":[`+open+`],"count":1}`).Fetch(context.Background())
	if err != nil || len(snap.Incidents) != 1 {
		t.Fatalf("an open incident is read: %+v %v", snap, err)
	}
	closed := `{"id":"01fe0e0544a02d21","class":"dead_man","host":"x93","subject":"x93","detail":"","severity":"critical","evidence":"","opened_at":1793800000,"told_at":0,"closed_at":1793800100,"closed_by":"acknowledged"}`
	if _, err := door(t, http.StatusOK, `{"incidents":[`+closed+`],"count":1}`).Fetch(context.Background()); err == nil {
		t.Fatal("a closed incident in an open answer was accepted")
	}
}

func TestAQuietEstateIsValidEmpty(t *testing.T) {
	t.Parallel()
	snap, err := door(t, http.StatusOK, `{"incidents":[],"count":0}`).Fetch(context.Background())
	if err != nil || len(snap.Incidents) != 0 {
		t.Fatalf("%+v %v", snap, err)
	}
}

// Anything off the contract is a named failure, never an empty list that
// would read as a quiet estate.
func TestAnOffContractAnswerIsAnError(t *testing.T) {
	t.Parallel()
	inc := `{"id":"3f2a91c0d4e5f607","class":"decoy_use","host":"host-c","subject":"s","detail":"","severity":"critical","evidence":"","opened_at":1793800000,"told_at":0}`
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"store down":   {http.StatusServiceUnavailable, `{"error":{"code":"store_unavailable","message":"x"}}`},
		"not json":     {http.StatusOK, `<html>`},
		"no count":     {http.StatusOK, `{"incidents":[]}`},
		"count off":    {http.StatusOK, `{"incidents":[` + inc + `],"count":2}`},
		"unknown key":  {http.StatusOK, `{"incidents":[],"count":0,"closed":[]}`},
		"bad id":       {http.StatusOK, `{"incidents":[` + `{"id":"x","class":"decoy_use","host":"host-c","subject":"s","detail":"","severity":"critical","evidence":"","opened_at":1,"told_at":0}` + `],"count":1}`},
		"empty object": {http.StatusOK, `{}`},
	} {
		if _, err := door(t, c.status, c.body).Fetch(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	gone := door(t, http.StatusOK, "")
	gone.Door = "http://127.0.0.1:1"
	if _, err := gone.Fetch(context.Background()); err == nil {
		t.Error("an unreachable sentinel read as an answer")
	}
}
