package lifecycle

// The PROFILED slot's probe identity (INV-config-8's documented rule): the
// loaded profile's `model` — the served ARTIFACT PATH the endpoint's
// /v1/models serves — never the runtime binding key (the live defect: the
// offer gate matched the binding key against artifact paths and answered
// busy forever). ONE shared matcher (ProfileIdentity) serves both ReadySlot
// (offer admission) and the plane's profile tracker (identity truth) — the
// two can never drift. Profile-free slots keep the documented advertised
// identity unchanged.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	piBindingKey = "model-o-chat" // the runtime binding key / anchor profile NAME (the id the buggy matcher demanded)
	piPin        = "/data/device-a/models/model-alt.gguf"
	piChatPin    = "/data/device-a/models/model-small.gguf"
	piProfile    = "device-a-model-o"
)

// piProfileJSON renders one profile pin (INV-config-14's shape).
func piProfileJSON(model string) string {
	return `{"model":` + strconv.Quote(model) +
		`,"context_tokens":65536,"gpu_kv":true,"sha256":"` + strings.Repeat("a", 64) + `"}`
}

// piModelsServer serves one /v1/models list (the endpoint truth the probe
// reads).
func piModelsServer(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	items := make([]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, `{"id":`+strconv.Quote(id)+`}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(items, ",") + `]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// piSlot builds a registry remote slot aimed at the test server. profiled
// selects the INV-config-8 shape under test: with `profiles` the probe
// identity is the loaded profile's model; without, `advertised`/its identity
// default governs (as before).
func piSlot(t *testing.T, srv *httptest.Server, profiled bool) *config.Slot {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port := u.Hostname(), u.Port()
	portN, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	models := `{"models":[{"id":"model-o-chat","path":"/models/model-o-chat.gguf","quantization":"Q6_K","context":4096,"kv_type":"q8_0","size_bytes":1073741824}]}`
	cards := `{"cards":[{"id":"GPU-TEST","uuid":"GPU-TEST-0000","bdf":"0000:01:00.0","vram_floor_mb":64,"resident_lane":"model-o-chat"}],`
	slotJSON := `"slots":{"remote-device-a":{"host":` + strconv.Quote(host) + `,"port":` + strconv.Itoa(portN) +
		`,"endpoint":` + strconv.Quote(fmt.Sprintf("http://%s:%s/v1/chat/completions", host, port)) +
		`,"enabled":true,"model":"model-o-chat"`
	if profiled {
		// `advertised` is rejected alongside `profiles` (one probe-identity
		// source per slot) — the pins ARE the identity. `model` names the
		// anchor PROFILE (the live shape: model = the anchor profile name,
		// the endpoints serve artifact paths).
		slotJSON += `,"profiles":{"model-o-chat":` + piProfileJSON(piChatPin) +
			`,"device-a-model-o":` + piProfileJSON(piPin) + `}`
	}
	cards += slotJSON + `}}}`
	personas := `{"personas":[{"persona":"coder","model":"model-o-chat","capabilities":["llm.coding"],"card_chain":["GPU-TEST"]}]}`

	dir := t.TempDir()
	for name, body := range map[string]string{
		"models.json": models, "cards.json": cards, "personas.json": personas,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load fixture: %v", err)
	}
	s, ok := reg.Slot("remote-device-a")
	if !ok {
		t.Fatal("fixture remote-device-a slot must load")
	}
	return s
}

// TestProfileIdentityMatchesByLowestNameAndReportsNoMatch pins the shared
// matcher: the served list matches the pin by artifact path, the lowest name
// wins deterministically when a registry pins one model twice, and no served
// pin reports "" (never a guessed name).
func TestProfileIdentityMatchesByLowestNameAndReportsNoMatch(t *testing.T) {
	t.Parallel()
	pins := map[string]string{"beta": piPin, "alpha": piPin, "other": "/elsewhere.gguf"}
	if got := ProfileIdentity([]string{"noise", piPin}, pins); got != "alpha" {
		t.Errorf("duplicate pin: match = %q, want the lowest name %q", got, "alpha")
	}
	if got := ProfileIdentity([]string{"/elsewhere.gguf"}, pins); got != "other" {
		t.Errorf("single pin: match = %q, want %q", got, "other")
	}
	if got := ProfileIdentity([]string{piBindingKey, "/models/model-o-chat.gguf"}, pins); got != "" {
		t.Errorf("binding key / unregistered paths must never match, got %q", got)
	}
	if got := ProfileIdentity(nil, pins); got != "" {
		t.Errorf("empty served list must never match, got %q", got)
	}
}

// TestReadySlotProfiledMatchesTheServedPinnedModel pins ReadySlot against the
// documented identity split: a PROFILED slot is ready when the endpoint
// serves ANY registered profile's pinned artifact path (the live defect:
// Advertised() falls back to the binding key, which artifact-path endpoints
// never serve); a profile-free slot keeps the advertised identity unchanged.
func TestReadySlotProfiledMatchesTheServedPinnedModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("profiled slot: pinned artifact path is ready", func(t *testing.T) {
		t.Parallel()
		s := piSlot(t, piModelsServer(t, piPin), true)
		res := ProbeResult{Reachable: true, Verified: true, Models: []string{piBindingKey, piPin}}
		if !res.ReadySlot(s) {
			t.Fatalf("serving the registered profile's pinned model %q must read ready", piPin)
		}
		// The ready seam end to end (RemoteSlot.Readiness, the actor's gate).
		if !NewRemoteSlot("remote-device-a", s).Readiness(ctx) {
			t.Fatal("RemoteSlot.Readiness over a pinned-model endpoint must read ready")
		}
	})

	t.Run("profiled slot: the binding key alone is never ready", func(t *testing.T) {
		t.Parallel()
		s := piSlot(t, piModelsServer(t, piBindingKey), true)
		res := ProbeResult{Reachable: true, Verified: true, Models: []string{piBindingKey}}
		if res.ReadySlot(s) {
			t.Fatal("an endpoint serving only the binding key must NOT read ready on a profiled slot")
		}
		if NewRemoteSlot("remote-device-a", s).Readiness(ctx) {
			t.Fatal("RemoteSlot.Readiness over a binding-key-only endpoint must read not-ready")
		}
	})

	t.Run("profile-free slot keeps the advertised identity", func(t *testing.T) {
		t.Parallel()
		// Identity default (no advertised): the probe demands `model`.
		s := piSlot(t, piModelsServer(t, piBindingKey), false)
		if res := (ProbeResult{Reachable: true, Verified: true, Models: []string{piBindingKey}}); !res.ReadySlot(s) {
			t.Fatal("profile-free identity default: serving `model` must read ready")
		}
		if res := (ProbeResult{Reachable: true, Verified: true, Models: []string{piPin}}); res.ReadySlot(s) {
			t.Fatal("profile-free identity default: a foreign artifact path must NOT read ready")
		}
		// Unreachable/unverified is never ready regardless of the list.
		if res := (ProbeResult{Reachable: true, Verified: false, Models: []string{piBindingKey}}); res.ReadySlot(s) {
			t.Fatal("an unverified model list is never ready")
		}
	})
}

// piActorSelector is the entry's declared-runtime selector (the chain-entry
// clause): the entry declares its own registered runtime key.
type piActorSelector struct{ key string }

func (s piActorSelector) Select(string, string) (string, bool) { return s.key, true }

func (s piActorSelector) EntryServedRuntime(string) (string, bool, bool) { return s.key, true, true }

// TestOfferOnProfiledRemoteSlotAcceptsWhenThePinnedModelServed is the exact
// Defect-1 regression at the OFFER gate: a dispatched offer on a profiled
// remote slot whose endpoint serves a registered profile's pinned model is
// ACCEPTED (never busy) — the positive readiness observation must see the
// artifact path. The paired NEG (endpoint serving only the binding key)
// stays busy. The fixture persona binds the anchor profile, so the
// served-identity clause (CORE_REQUESTS 2026-11-24 R5) also holds it to that
// profile: the other registered profile served answers busy, never a run.
func TestOfferOnProfiledRemoteSlotAcceptsWhenThePinnedModelServed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		served  string
		wantAck string
	}{
		{"pinned model served -> accepted", piChatPin, wire.OfferOutcomeAccepted},
		{"binding key only -> busy", piBindingKey, wire.OfferOutcomeBusy},
		{"another registered profile served -> busy", piPin, wire.OfferOutcomeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := piSlot(t, piModelsServer(t, tc.served), true)
			rs := NewRemoteSlot("remote-device-a", s)
			acks := make(chan wire.OfferAck, 4)
			a, err := slot.New("remote-device-a", "", rs, slot.Options{
				Entry:      "remote-device-a",
				Heartbeat:  50 * time.Millisecond,
				Now:        time.Now,
				Log:        func(slot.DeadlineNotice) {},
				Activity:   func(slot.ActivityNotice) {},
				AbortLog:   func(slot.AbortNotice) {},
				OfferAck:   func(ack wire.OfferAck) { acks <- ack },
				CancelAck:  func(wire.CancelAck) {},
				StateOut:   func(string) {},
				Select:     piActorSelector{key: rs.Key()},
				Quiescence: func(string) (slot.QuiescenceProof, error) { return slot.QuiescenceProof{}, fmt.Errorf("unused") },
				Completing: func(string, slot.CompletionSignal) error { return nil },
				Failing:    func(string, string, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go a.Run(ctx)
			defer a.Stop()
			if err := a.Offer(wire.Dispatched{
				JobID: "j1", Persona: "coder", Capability: "llm.coding",
				Entry: "remote-device-a", Priority: 3, Payload: json.RawMessage(`{}`),
			}); err != nil {
				t.Fatalf("Offer: %v", err)
			}
			select {
			case ack := <-acks:
				if ack.JobID != "j1" || ack.Outcome != tc.wantAck {
					t.Fatalf("ack = %+v, want outcome %q", ack, tc.wantAck)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the offer was never acked")
			}
		})
	}
}
