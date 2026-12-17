package lifecycle

// probe_shape_test.go — the /v1/models decode contract: BOTH deployed shapes
// feed the served-identity list, and a 200 matching neither is never a
// verified backend (the vacuous verified-empty answer masked the 2026-10-31
// warm-resident wedge).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func probeOf(t *testing.T, body string) ProbeResult {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p := &HTTPProbe{ModelsURL: srv.URL + "/v1/models"}
	res, err := p.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	return res
}

func TestProbeParsesBothModelListShapes(t *testing.T) {
	t.Parallel()
	openai := probeOf(t, `{"data":[{"id":"model-a"},{"id":"model-b"}]}`)
	if !openai.Verified || len(openai.Models) != 2 {
		t.Fatalf("openai shape = verified %v models %v, want both", openai.Verified, openai.Models)
	}
	// The deployed llama fork's retired shape advertises the artifact path.
	old := probeOf(t, `{"models":[{"name":"/var/lib/mg3/models/chat.gguf","model":"/var/lib/mg3/models/chat.gguf","capabilities":["completion","multimodal"]}]}`)
	if !old.Verified {
		t.Fatalf("mg3-era shape must verify, got %+v", old)
	}
	if !old.Ready("/var/lib/mg3/models/chat.gguf") {
		t.Fatalf("mg3-era shape must expose its served identity, got %v", old.Models)
	}
}

func TestProbeUnknownShapeIsNeverVerified(t *testing.T) {
	t.Parallel()
	res := probeOf(t, `{"something_else":true}`)
	if res.Verified {
		t.Fatalf("a 200 with no known model list must never verify (vacuous-verified hole), got %+v", res)
	}
	if res.Ready("anything") {
		t.Fatalf("an unverified endpoint must never read ready")
	}
}
