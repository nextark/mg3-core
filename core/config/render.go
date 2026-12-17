package config

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
)

// The render executors (docs/QUEUE_PLAN.md R8, C.1).
//
// cards.json's top-level `render` block names who may register render jobs
// (Persona-A's the render backend work) with the queue and on which cards each executor may
// run them. A render job is a queue row like an LLM job: mg3 decides when and
// on which of the executor's cards it runs; the executor's slots pull their
// assignments (POST /v1/render/next). The block has one named reader
// (Registry.RenderExecutor, INV-config-6). Absent: no executor is registered
// and every render registration is refused `render_executor_unknown`.
// Owner: core/config.

// renderExecutorName is an executor's key grammar (QUEUE_PLAN C.1).
var renderExecutorName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// The accepted range of an executor's capacity: its render rows that are not
// terminal (QUEUE_PLAN C.1). The LLM queue's Capacity does not count them.
const (
	minRenderCapacity = 1
	maxRenderCapacity = 10000
)

// RenderExecutor is one registered render executor.
type RenderExecutor struct {
	name     string
	cards    []string
	capacity int
}

// Name is the executor's registry key (the render row's persona).
func (e RenderExecutor) Name() string { return e.name }

// Cards are the card ids the executor may run render jobs on, as declared.
func (e RenderExecutor) Cards() []string { return append([]string(nil), e.cards...) }

// HasCard reports whether the executor may run render jobs on card.
func (e RenderExecutor) HasCard(card string) bool {
	for _, c := range e.cards {
		if c == card {
			return true
		}
	}
	return false
}

// Capacity is the most render rows of this executor that may be non-terminal
// at once.
func (e RenderExecutor) Capacity() int { return e.capacity }

// RenderExecutor is the render block's one reader (INV-config-6): the named
// executor, and whether it is registered.
func (r *Registry) RenderExecutor(name string) (RenderExecutor, bool) {
	e, ok := r.renderExecutors[name]
	return e, ok
}

// RenderExecutorNames is every registered executor name, sorted.
func (r *Registry) RenderExecutorNames() []string {
	out := make([]string, 0, len(r.renderExecutors))
	for name := range r.renderExecutors {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// renderBlockKeys and renderExecutorKeys are the closed key sets (metadata
// keys aside).
var (
	renderBlockKeys    = map[string]bool{"executors": true}
	renderExecutorKeys = map[string]bool{"cards": true, "capacity": true}
)

// loadRenderBlock reads the `render` block. Every refusal names its field
// (render.executors.persona_a.cards[1]). It runs after the cards are loaded: a
// declared card must be a key of the card registry.
func (r *Registry) loadRenderBlock(raw json.RawMessage) error {
	r.renderExecutors = map[string]RenderExecutor{}
	if len(raw) == 0 {
		return nil
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil || block == nil {
		return newConfigError("render", "must be a JSON object")
	}
	if err := closedKeys("render", block, renderBlockKeys); err != nil {
		return err
	}
	execRaw, ok := block["executors"]
	if !ok {
		return newConfigError("render.executors", "is required when the render block is present")
	}
	var executors map[string]json.RawMessage
	if err := json.Unmarshal(execRaw, &executors); err != nil || executors == nil {
		return newConfigError("render.executors", "must be a JSON object keyed by executor name")
	}
	names := make([]string, 0, len(executors))
	for name := range executors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if isMetadataKey(name) {
			continue
		}
		field := "render.executors." + name
		if !renderExecutorName.MatchString(name) {
			return newConfigError(field, "executor names match ^[a-z][a-z0-9-]{0,31}$")
		}
		e, err := r.decodeRenderExecutor(field, name, executors[name])
		if err != nil {
			return err
		}
		r.renderExecutors[name] = e
	}
	return nil
}

// decodeRenderExecutor reads one executor entry: `cards`, 1..N distinct card
// registry keys, and `capacity`, an integer in 1..10000.
func (r *Registry) decodeRenderExecutor(field, name string, raw json.RawMessage) (RenderExecutor, error) {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
		return RenderExecutor{}, newConfigError(field, "must be a JSON object")
	}
	if err := closedKeys(field, entry, renderExecutorKeys); err != nil {
		return RenderExecutor{}, err
	}
	var cards []string
	if err := json.Unmarshal(entry["cards"], &cards); err != nil || len(cards) == 0 {
		return RenderExecutor{}, newConfigError(field+".cards", "must be a non-empty array of card ids")
	}
	seen := map[string]bool{}
	for i, c := range cards {
		cf := field + ".cards[" + strconv.Itoa(i) + "]"
		if _, ok := r.cards[c]; !ok {
			return RenderExecutor{}, newConfigError(cf, "is not a key of the card registry: "+c)
		}
		if seen[c] {
			return RenderExecutor{}, newConfigError(cf, "duplicates an earlier card: "+c)
		}
		// The render lane's heartbeat and stall bound is the card's lease
		// heartbeat timeout (QUEUE_PLAN C.5): a card without one could never
		// detect a stalled render job.
		if hb, _ := r.cards[c].HeartbeatTimeoutSecs(); hb <= 0 {
			return RenderExecutor{}, newConfigError(cf, "a render card must declare heartbeat_timeout_secs (the render stall bound): "+c)
		}
		seen[c] = true
	}
	capRaw, ok := entry["capacity"]
	if !ok {
		return RenderExecutor{}, newConfigError(field+".capacity", "is required")
	}
	var capacity float64
	if err := json.Unmarshal(capRaw, &capacity); err != nil || math.IsInf(capacity, 0) || math.IsNaN(capacity) ||
		capacity != math.Trunc(capacity) || capacity < minRenderCapacity || capacity > maxRenderCapacity {
		return RenderExecutor{}, newConfigError(field+".capacity", "must be an integer in 1..10000")
	}
	return RenderExecutor{name: name, cards: cards, capacity: int(capacity)}, nil
}

// closedKeys refuses a key outside allowed (metadata keys aside), naming it.
func closedKeys(field string, obj map[string]json.RawMessage, allowed map[string]bool) error {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !isMetadataKey(k) && !allowed[k] {
			return newConfigError(field+"."+k, "is not a recognized key")
		}
	}
	return nil
}
