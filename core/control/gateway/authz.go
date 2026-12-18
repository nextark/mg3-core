package gateway

import (
	"net/http"
)

// Route table (INV-gateway-1; operator ruling 2026-10-28).
//
// There is NO authentication and NO authorization on :9090. This is a
// LAN-trusted, WAN-blocked single-operator deployment (ruling 2026-10-28,
// amended 2026-11-09 R1; the model is stated once in docs/contracts/gateway.md
// "Purpose"): :9090 binds all interfaces by design, the host firewall blocks
// the WAN, and any LAN caller may call any route and read any job or
// generation id (INV-gateway-6's subject scope and the INV-config-7 subject
// registry were deleted by the ruling). An Authorization header, if
// presented, is ignored. Only the D15 control<->execution stream and pprof
// bind loopback.
//
// ONE registration table: every route the gateway serves appears in
// routePolicies below exactly once, and Handler registers the table's handler
// for it. A declared route with no handler denies every caller (default deny,
// never an open door). Nothing else is a door: an unknown path is 404, so no
// consumer can reach a backend/lease/queue port directly (INV-gateway-1).
// The contract test walks the live router and asserts the registration set and
// this table are identical, so a route cannot ship without a declaration.

// routePolicy is one route's declaration: its stable name, methods and pattern.
type routePolicy struct {
	// name is the stable route name (the handler registry key).
	name string
	// methods are the HTTP methods this route serves.
	methods []string
	// pattern is the chi route pattern.
	pattern string
}

// Route names (stable; the handler registry and the contract test key on them).
const (
	routeChat            = "chat_completions"
	routeChatAsync       = "chat_completions_async"
	routeJobStatus       = "job_status"
	routeQueue           = "queue_overview"
	routeQueueRows       = "queue_rows"
	routeQueueMetrics    = "queue_metrics"
	routeQueueDrain      = "queue_drain"
	routeCardLock        = "card_lock"
	routeLease           = "gpu_lease"
	routeLeaseStatus     = "gpu_status"
	routeResume          = "job_resume"
	routeCancel          = "job_cancel"
	routeGeneration      = "generation_replay"
	routeWake            = "runtime_wake"
	routeDeviceStop      = "runtime_device_stop"
	routeDeviceStart     = "runtime_device_start"
	routeDeviceStatus    = "runtime_device_status"
	routeRestart         = "runtime_restart"
	routePreparedPrepare = "prepared_prepare"
	routePreparedReplace = "prepared_replace"
	routePreparedRelease = "prepared_release"
	routePreparedAbandon = "prepared_abandon"
	routePreparedWait    = "prepared_wait"
	routeRenderJobs      = "render_jobs"
	routeRenderNext      = "render_next"
	routeRenderProgress  = "render_progress"
	routeRenderFinish    = "render_finish"
)

// routePolicies is the declared route map (INV-gateway-1). Every route the
// server registers appears here exactly once; the contract test asserts the
// live router matches this table.
var routePolicies = []routePolicy{
	{name: routeChat, methods: []string{http.MethodPost},
		pattern: "/v1/chat/completions"},
	{name: routeChatAsync, methods: []string{http.MethodPost},
		pattern: "/v1/chat/completions/async"},
	{name: routeJobStatus, methods: []string{http.MethodGet},
		pattern: "/v1/jobs/{jobID}"},
	{name: routeQueue, methods: []string{http.MethodGet},
		pattern: "/v1/queue"},
	{name: routeQueueRows, methods: []string{http.MethodGet},
		pattern: "/v1/queue/rows"},
	// The queue metrics read (queuemetrics.go): switches,
	// band waits, idle-with-work spells, the render lane; evidence only.
	{name: routeQueueMetrics, methods: []string{http.MethodGet},
		pattern: "/v1/queue/metrics"},
	// The deploy drain (drain.go, INV-queue-24): `mgctl deploy` holds new
	// P2-P5 work while the running jobs finish; GET reads it (the overview
	// above has strict mirrors, so the drain is not one of its fields).
	{name: routeQueueDrain, methods: []string{http.MethodGet, http.MethodPost, http.MethodDelete},
		pattern: "/v1/queue/drain"},
	// The operator card lock (cardlock.go): the read/set/clear door over the
	// arbiter's standing card locks (arbiter.md D25). The arbiter enforces
	// the lock; this route is the only surface that sets and clears it.
	{name: routeCardLock, methods: []string{http.MethodGet, http.MethodPost, http.MethodDelete},
		pattern: "/v1/card/lock"},
	// The config-driven resident restart (restart.go): the operator's own
	// sanctioned door for a resident restart — drain-then-restore around the stop,
	// never a release of the interactive hold. The body names {entry, unit, epoch};
	// the demand crosses the one control<->execution channel as the disclosed
	// runtime.restart event and the correlated restart.result answers it. Open like
	// every other route (operator ruling — no auth).
	{name: routeRestart, methods: []string{http.MethodPost},
		pattern: "/v1/runtime/restart"},
	{name: routeLease, methods: []string{http.MethodPost},
		pattern: "/api/gpu/lease"},
	{name: routeLeaseStatus, methods: []string{http.MethodGet},
		pattern: "/api/gpu/status"},
	{name: routeResume, methods: []string{http.MethodPost},
		pattern: "/v1/jobs/{jobID}/resume"},
	{name: routeCancel, methods: []string{http.MethodPost},
		pattern: "/v1/jobs/{jobID}/cancel"},
	{name: routeGeneration, methods: []string{http.MethodGet},
		pattern: "/v1/generations/{genID}"},
	// The remote-slot wake route (docs/contracts/gateway.md): `{slot}` names
	// the remote slot's `remote-<name>` registry key by its name segment (the
	// deployed wake URL /v1/runtime/device-a/wake resolves remote-device-a). Open like
	// every other route since the 2026-10-28 ruling.
	{name: routeWake, methods: []string{http.MethodPost},
		pattern: "/v1/runtime/{slot}/wake"},
	// The device-runtime lifecycle route family (S2): stop/start/status for
	// every registered remote device. The slot is resolved from the path (the
	// wake route's precedent): /v1/runtime/device-a/stop resolves remote-device.
	// Open like every other route.
	{name: routeDeviceStop, methods: []string{http.MethodPost},
		pattern: "/v1/runtime/{slot}/stop"},
	{name: routeDeviceStart, methods: []string{http.MethodPost},
		pattern: "/v1/runtime/{slot}/start"},
	{name: routeDeviceStatus, methods: []string{http.MethodPost},
		pattern: "/v1/runtime/{slot}/status"},
	// The prepared-reply surface (docs/contracts/gateway.md "Prepared-reply
	// surface"): five declared verbs over the queue's prepared state machine
	// (INV-queue-2).
	{name: routePreparedPrepare, methods: []string{http.MethodPost},
		pattern: "/v1/prepared/prepare"},
	{name: routePreparedReplace, methods: []string{http.MethodPost},
		pattern: "/v1/prepared/replace"},
	{name: routePreparedRelease, methods: []string{http.MethodPost},
		pattern: "/v1/prepared/release"},
	{name: routePreparedAbandon, methods: []string{http.MethodPost},
		pattern: "/v1/prepared/abandon"},
	{name: routePreparedWait, methods: []string{http.MethodPost},
		pattern: "/v1/prepared/wait"},
	// The render surface (docs/contracts/gateway.md "Render surface"): an executor registers render jobs, its
	// slots pull assignments, report progress and the end (render_routes.go).
	{name: routeRenderJobs, methods: []string{http.MethodPost},
		pattern: "/v1/render/jobs"},
	{name: routeRenderNext, methods: []string{http.MethodPost},
		pattern: "/v1/render/next"},
	{name: routeRenderProgress, methods: []string{http.MethodPost},
		pattern: "/v1/render/jobs/{jobID}/progress"},
	{name: routeRenderFinish, methods: []string{http.MethodPost},
		pattern: "/v1/render/jobs/{jobID}/finish"},
}
