package config

import (
	"encoding/json"
	"fmt"
)

// Model is one physical artifact fact (INV-config-1). Every field is exposed
// only through the exported accessor below; each accessor is the one and only
// reader of its backing field (INV-config-6).
type Model struct {
	id                  string
	path                string
	quantization        string
	context             int
	kvType              string
	mtp                 bool
	vision              bool
	sizeBytes           int64
	hostRAMExclusion    bool
	holdsCards          []string
	holdsCardsSet       bool
	hostRAMBytes        int64
	hostRAMBytesSet     bool
	hostRAMFreeHeadroom int64
	// reasoningEfforts is the closed set of reasoning-effort words this
	// model's backend accepts (models.json `reasoning_efforts`). Empty means
	// the model declares none and the gateway falls back to the model family
	// template vocabulary (low|medium|high; xhigh/max name high).
	reasoningEfforts []string
	// maxConcurrentJobs is the number of independent generation sessions this
	// model's backend admits CONCURRENTLY on one card (models.json
	// `max_concurrent_jobs`). It is a physical artifact fact (the engine's own
	// serving capacity), never a per-model constant in code: absent or 0 reads
	// 1 (the serial floor, INV-execution-1 as amended), and a model that
	// declares more opts into concurrent sessions on its entry. The gateway's
	// dispatch gate and the slot actor's admission read it through
	// MaxConcurrentJobs(); the engine-side proof is the Model-B dual-256K
	// verdict (a model-benchmark verdict).
	maxConcurrentJobs int
	// kvBudgetTokens is the model's TOTAL concurrent-context budget in tokens
	// (models.json `kv_budget_tokens`, operator 2026-12-05): the sum of every
	// live session's committed context the capacity gate admits on one card. It
	// is a DECLARED physical fact (the card's KV ceiling), never derived from
	// context × capacity — those coincide when every occupant charges the full
	// context, and the operator's budget (768K total = 3×256K or 512K+256K) is
	// LOWER than 3×512K. Absent or 0 reads 0 (no budget: the capacity gate is
	// the whole gate, the old behavior). The budget gate charges each occupant
	// its persona's hard ceiling (max_context) and refuses a job whose committed
	// total would exceed this.
	kvBudgetTokens int
	// defaultRouteContext is the context ceiling a route to this runtime gets
	// when the persona declares no max_context of its own (models.json
	// `default_route_context`, operator 2026-12-06). A runtime whose ceiling is
	// reserved for one canonical coder (the 512K Model-Q4 lane) declares it, so
	// every OTHER route — the vision/Persona-A personas and any future persona that
	// omits max_context — is capped at it instead of inheriting the model's full
	// context. The canonical coder keeps its ceiling by DECLARING max_context; it
	// opts in, it does not inherit. Absent or 0 reads 0 (no runtime-level cap:
	// the model's own context is the ceiling, the old behavior). It is a
	// DECLARED routing fact, never derived, and the queue applies it as the
	// effective persona ceiling for context fit and KV reservation alike.
	defaultRouteContext int
	// readyWaitSecs is the model's declared demand-start readiness ceiling
	// in seconds (models.json `ready_wait_secs`, CORE_REQUESTS 2026-12-12):
	// a heavier model (a 36 GiB pack whose measured cold load exceeds the
	// 180 s backendReadyWait constant) names the ceiling its launch needs.
	// 0 = not declared: the plane keeps the backendReadyWait fallback.
	readyWaitSecs int
}

// ID is the model key the registry and other files reference it by.
func (m *Model) ID() string { return m.id }

// Path is the on-disk location of the artifact.
func (m *Model) Path() string { return m.path }

// Quantization is the model's quantization label.
func (m *Model) Quantization() string { return m.quantization }

// Context is the model's context window in tokens.
func (m *Model) Context() int { return m.context }

// KVType is the key/value cache type the artifact runs.
func (m *Model) KVType() string { return m.kvType }

// MTP reports whether the artifact is multi-token-prediction capable.
func (m *Model) MTP() bool { return m.mtp }

// Vision reports whether the artifact is a vision model.
func (m *Model) Vision() bool { return m.vision }

// SizeBytes is the artifact size in bytes.
func (m *Model) SizeBytes() int64 { return m.sizeBytes }

// HostRAMExclusion reports whether the artifact is in the host-RAM exclusion
// class (INV-arbiter-12): a large resident whose RAM footprint must be
// exclusive, so its admission is an arbiter concern, not an execution one.
func (m *Model) HostRAMExclusion() bool { return m.hostRAMExclusion }

// HoldsCards are the OTHER cards a host-RAM-excluded runtime holds while it
// runs (operator 2026-11-14, excluded_runtime-deepseek on both GPUs): each is empty before
// its unit starts and loads nothing until its lease ends and the unit is
// positively stopped (INV-arbiter-12). Empty for every other model.
func (m *Model) HoldsCards() []string { return append([]string(nil), m.holdsCards...) }

// HostRAMBytes is the runtime's declared peak host-RAM need in bytes: anon
// memory, never page cache (INV-arbiter-13, operator 2026-11-14). Required and
// positive for every model with a unit (validateHostRAM); 0 for a model mg3
// never runs on this host. The arbiter's host-RAM ledger admits against it.
func (m *Model) HostRAMBytes() int64 { return m.hostRAMBytes }

// HostRAMFreeHeadroomBytes is the shareable free-memory floor already
// included in HostRAMBytes, never a reduction of the runtime launch floor.
func (m *Model) HostRAMFreeHeadroomBytes() int64 { return m.hostRAMFreeHeadroom }

// ReasoningEfforts is the closed set of reasoning-effort words this model's
// backend accepts (models.json `reasoning_efforts`), e.g. the model-q4 family's
// ["low","high","xhigh"]. Empty means the model declares none and the gateway
// uses its default model-family template vocabulary. The on/off (thinking) switch is
// universal and never listed here.
func (m *Model) ReasoningEfforts() []string { return append([]string(nil), m.reasoningEfforts...) }

// MaxConcurrentJobs is the number of independent generation sessions this
// model's backend admits CONCURRENTLY on one card (models.json
// `max_concurrent_jobs`). It is the engine's own serving capacity — a physical
// artifact fact (INV-config-1), never a per-model constant in code. Absent or
// 0 reads 1 (the serial floor: INV-execution-1 as amended — a card admits one
// generation unless the model declares more). The gateway's dispatch gate and
// the slot actor's admission read it through this one accessor (INV-config-6).
func (m *Model) MaxConcurrentJobs() int {
	if m.maxConcurrentJobs < 1 {
		return 1
	}
	return m.maxConcurrentJobs
}

// KVBudgetTokens is the model's TOTAL concurrent-context budget (models.json
// `kv_budget_tokens`, operator 2026-12-05), or 0 when not set. When set it is
// the sum of every live session's committed context the capacity gate admits on
// one card: the budget gate charges each occupant its persona's hard ceiling
// (max_context) and refuses a job whose committed total would exceed this. 0 =
// no budget (the capacity gate is the whole gate, the old behavior). A declared
// physical fact (the card's KV ceiling), never derived from context × capacity.
func (m *Model) KVBudgetTokens() int { return m.kvBudgetTokens }

// DefaultRouteContext is the context ceiling a route to this runtime gets when
// the persona declares no max_context of its own (models.json
// `default_route_context`, operator 2026-12-06), or 0 when not set. When set it
// caps every non-canonical route (the vision/Persona-A personas and any future
// persona omitting max_context) at it, so a runtime whose 512K ceiling is
// reserved for one canonical coder does not leak that ceiling to short vision
// jobs that would otherwise blow the shared KV budget. The canonical coder
// keeps its ceiling by declaring max_context; it is never capped by this. 0 =
// no runtime-level cap (the model's own context is the ceiling). A declared
// routing fact, never derived from context × capacity.
func (m *Model) DefaultRouteContext() int { return m.defaultRouteContext }

// ReadyWaitSecs is the model's declared demand-start readiness ceiling in
// seconds (models.json `ready_wait_secs`, CORE_REQUESTS 2026-12-12): a
// heavier model (a 36 GiB pack whose measured cold load exceeds the
// 180 s backendReadyWait constant) names the ceiling its launch needs.
// 0 = not declared: the plane keeps the backendReadyWait fallback.
func (m *Model) ReadyWaitSecs() int { return m.readyWaitSecs }

// Holds reports whether card is one of the runtime's held cards.
func (m *Model) Holds(card string) bool {
	for _, c := range m.holdsCards {
		if c == card {
			return true
		}
	}
	return false
}

// decode reads a model entry, filling fields and reading the id from the
// element's own "id" key (array form). In object form the id is supplied by
// setID after decode.
func (m *Model) decode(raw json.RawMessage) error {
	var r rawModel
	if err := json.Unmarshal(raw, &r); err != nil {
		return newConfigError("models", fmt.Sprintf("invalid model: %v", err))
	}
	m.id = r.Id
	m.path = r.Path
	m.quantization = firstNonEmpty(r.Quantization, r.Quant)
	m.context = r.Context
	m.kvType = firstNonEmpty(r.KVType, "")
	m.mtp = r.MTP
	m.vision = r.Vision
	m.sizeBytes = sizeBytes(r.SizeBytes, r.SizeMB)
	m.hostRAMExclusion = r.HostRAMExcl
	if r.HoldsCards != nil {
		m.holdsCards, m.holdsCardsSet = *r.HoldsCards, true
	}
	if r.HostRAMBytes != nil {
		m.hostRAMBytes, m.hostRAMBytesSet = *r.HostRAMBytes, true
	}
	m.hostRAMFreeHeadroom = r.HostRAMFreeHeadroomBytes
	m.reasoningEfforts = r.ReasoningEfforts
	m.maxConcurrentJobs = r.MaxConcurrentJobs
	m.kvBudgetTokens = r.KVBudgetTokens
	m.defaultRouteContext = r.DefaultRouteContext
	m.readyWaitSecs = r.ReadyWaitSecs
	if len(r.Launch) > 0 {
		return newConfigError("launch",
			"launch is retired (CO-14): a model never runs as a child of mg3-execution; a local model names its `unit`")
	}
	return nil
}

func (m *Model) setID(id string) { m.id = id }

func decodeModel(raw json.RawMessage) (Model, error) {
	var m Model
	err := m.decode(raw)
	return m, err
}

// rawModel accepts both the contract field name (quantization, size_bytes) and
// the deployed alias (quant, size_mb).
type rawModel struct {
	Id           string `json:"id"`
	Path         string `json:"path"`
	Quantization string `json:"quantization"`
	Quant        string `json:"quant"`
	Context      int    `json:"context"`
	KVType       string `json:"kv_type"`
	MTP          bool   `json:"mtp"`
	Vision       bool   `json:"vision"`
	SizeBytes    int64  `json:"size_bytes"`
	SizeMB       int64  `json:"size_mb"`
	HostRAMExcl  bool   `json:"host_ram_exclusion"`
	// HoldsCards is nil when absent, so a present empty list fails validation.
	HoldsCards *[]string `json:"holds_cards"`
	// HostRAMBytes is nil when absent, so a unit model without it fails by name.
	HostRAMBytes             *int64 `json:"host_ram_bytes"`
	HostRAMFreeHeadroomBytes int64  `json:"host_ram_free_headroom_bytes"`
	// ReasoningEfforts is nil when absent, so a model that declares none keeps
	// the gateway's default vocabulary; a present list is validated by name.
	ReasoningEfforts []string `json:"reasoning_efforts"`
	// MaxConcurrentJobs is the engine's concurrent-session capacity; absent or
	// 0 reads 1 (the serial floor). Validated >= 1 when present.
	MaxConcurrentJobs int `json:"max_concurrent_jobs"`
	// KVBudgetTokens is the model's TOTAL concurrent-context budget; absent or
	// 0 reads 0 (no budget: the capacity gate is the whole gate). Validated >= 0
	// when present (operator 2026-12-05).
	KVBudgetTokens int `json:"kv_budget_tokens"`
	// DefaultRouteContext is the context ceiling a route to this runtime gets
	// when the persona declares no max_context of its own (operator 2026-12-06);
	// absent or 0 reads 0 (no runtime-level cap). Validated >= 0 when present.
	DefaultRouteContext int `json:"default_route_context"`
	// ReadyWaitSecs is the model's declared demand-start readiness ceiling in
	// seconds (CORE_REQUESTS 2026-12-12); absent or 0 reads the plane's
	// backendReadyWait fallback. Validated >= 0 when present.
	ReadyWaitSecs int `json:"ready_wait_secs"`
	// Launch is read only to refuse the retired child launch spec by name.
	Launch json.RawMessage `json:"launch"`
}
