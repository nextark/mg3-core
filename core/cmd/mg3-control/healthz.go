package main

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// GET /healthz (INV-installer-6: "a healthy control process … and a passing
// healthz exist from config files alone"; the contract's `?deep=1` additionally
// requires the execution process to be ready).
//
// The endpoint is composed beside the gateway's routes (the gateway's router
// is its own surface; this wrapper answers /healthz and hands everything else
// through untouched). Its state is data, never a vibe:
//
//	config_loaded    — the registry validated at startup (this process could
//	                   not be serving without it)
//	stream_listening — the control-side D15 stream listener is bound
//	store_open       — the durable queue store answers a read
//	execution_ready  — the execution plane reported ready over the stream
//	                   (wire.ProfileState; cleared when its peer dies)
//
// A plain GET passes on config + stream + store alone (fresh-host acceptance
// needs nothing else: zero children on the execution side is HEALTHY).
// ?deep=1 requires the execution plane's positive readiness report.

// healthzState is the healthz endpoint's state surface.
type healthzState struct {
	ConfigLoaded    bool `json:"config_loaded"`
	StreamListening bool `json:"stream_listening"`
	StoreOpen       bool `json:"store_open"`
	ExecutionReady  bool `json:"execution_ready"`
	// Draining: Server.Drain ran — the process is shutting down and answers
	// every wait with gateway_restarting. It is NOT ready, shallow or deep:
	// a resuming caller must wait for the successor process, not re-attach
	// to this one.
	Draining bool `json:"draining"`
	// ConfigError: the live config failed to load at boot and this process
	// runs on the last-good snapshot (INV-config-16). Healthy, but the
	// operator must see why his edit is not in effect; empty when live.
	ConfigError string `json:"config_error,omitempty"`
}

// bootConfigError is the live config's load failure when main fell back to
// the last-good snapshot; set once by main before the gateway is wired.
var bootConfigError string

// withHealthz serves GET /healthz beside inner.
func withHealthz(inner http.Handler, state func() healthzState) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			inner.ServeHTTP(w, r)
			return
		}
		st := state()
		if st.Draining {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "draining", "gateway": "draining", "reason": "gateway_restarting",
				"worker":        map[string]any{"status": "unreachable", "reason": "gateway_restarting"},
				"config_loaded": st.ConfigLoaded, "stream_listening": st.StreamListening,
				"store_open": st.StoreOpen, "execution_ready": st.ExecutionReady, "draining": true,
			})
			return
		}
		// The RETIRED mg3 health contract (runtime_plane
		// health_contract.py) — the exact shapes the deployed recovery
		// checker (the agent plane/opencode/recovery.js) reads. Shallow is
		// liveness only; ?deep=1 projects the worker's readiness (here: the
		// execution plane over the D15 stream) into the old worker shape.
		// The fact fields ride the deep body alongside (additive).
		if r.URL.Query().Get("deep") != "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			body := map[string]any{"status": "ok"}
			if st.ConfigError != "" {
				body["config_source"], body["config_error"] = "last-good", st.ConfigError
			}
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		status := http.StatusOK
		workerStatus := "ok"
		reason := ""
		switch {
		case !st.ConfigLoaded || !st.StoreOpen:
			workerStatus, reason = "unreachable", "probe_failed"
		case !st.StreamListening:
			workerStatus, reason = "unreachable", "probe_failed"
		case !st.ExecutionReady:
			workerStatus, reason = "degraded", "worker_unhealthy"
		}
		if workerStatus != "ok" {
			status = http.StatusServiceUnavailable
		}
		overall := "ok"
		if workerStatus != "ok" {
			overall = "degraded"
		}
		body := map[string]any{
			"status":  overall,
			"gateway": "ok",
			"worker":  map[string]any{"status": workerStatus},
		}
		if reason != "" {
			body["worker"].(map[string]any)["reason"] = reason
		}
		body["config_loaded"] = st.ConfigLoaded
		body["stream_listening"] = st.StreamListening
		body["store_open"] = st.StoreOpen
		body["execution_ready"] = st.ExecutionReady
		if st.ConfigError != "" {
			body["config_source"], body["config_error"] = "last-good", st.ConfigError
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
}

// healthzProbeID is the durable-row identity the store check reads: a row
// that is never present. "Not found" proves the store answers; any other
// error is the store failing (fail-closed healthz).
const healthzProbeID = "__mg3_healthz_probe__"

// queueStoreCheck proves the durable queue store is open (a read that cannot
// be satisfied from memory). The read is bounded: a hung store reports
// unhealthy rather than hanging the probe.
func queueStoreCheck(q *queue.Queue) func() bool {
	return func() bool {
		ch := make(chan error, 1)
		go func() {
			_, err := q.Get(healthzProbeID)
			ch <- err
		}()
		select {
		case err := <-ch:
			return err == nil || err == queue.ErrNotFound
		case <-time.After(healthzTimeout):
			return false
		}
	}
}

// healthzTimeout bounds the store read behind healthz (a hung store must not
// hang the probe).
const healthzTimeout = 2 * time.Second
