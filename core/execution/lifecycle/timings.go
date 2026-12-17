package lifecycle

import (
	"encoding/json"
	"log"
	"math"
	"strings"

	"github.com/nextark/mg3-core/core/wire"
)

// Generation telemetry extraction (INV-execution-13, D20 §3.1): map one
// backend completion body's `timings`/`usage` block onto the wire.Timings
// record that rides the D15 job.result event beside the retained payload.
//
// The backend shape is the real llama-server shape the deployment serves (the
// the original is the kernel tree worker_core/_runner.py:1314-1316, which reads the raw
// response's top-level `timings` object into result.timings.llama, and
// QueueTimingDB.job_timing which reads prompt_n / cache_n / predicted_n /
// ttft_ms / prompt_per_second / predicted_per_second|tokens_per_sec /
// prompt_ms / predicted_ms from it). The OpenAI `usage` object is the fallback
// token-count source when the `timings` object omits a count.
//
// Extraction discipline (the packet's rules):
//
//   - MISSING measurements are never invented: a body whose `timings` object
//     reports no usable measurement yields nil Timings (the completion is
//     accepted and recorded as the unknown record — never rejected). The
//     `timings` object is the record's PRESENCE signal (the contract's "a
//     completion MISSING timings"): a body that reports only the OpenAI
//     `usage` counts still carries no record — those counts are backfill for a
//     present record, whose absence is exactly what the unknown record
//     records.
//   - clamp nothing: a reported number is mapped exactly as the backend wrote
//     it. Negative or cross-field contradictory values flow through untouched
//     and are rejected at the wire boundary (wire.Result.Validate /
//     wire.DecodeEvent) — that rejection is the wire's job, so a malformed
//     backend number can never poison the store record.
//   - map only what validates per field: a JSON value that is not a number
//     where a number belongs, or an integral value that the wire's integer
//     field cannot represent, is not a reported measurement and is left
//     unmapped. The wire record has no per-field unknown, so an unmapped
//     numeric is recorded as its zero; consumers treating a rate/duration as
//     evidence should skip zeros (documented on the queue's telemetry reader).
//
// The identity fields (model, card) and the generation's own clock facts
// (started_at, finished_at) are not in the backend body: they come from the
// producing backend's facts (the opaque runtime key and the chain-entry id —
// wire.Dispatched.Entry — that served the generation, like
// Result.ExecutedRuntime — compared/rolled up, never interpreted,
// INV-config-5). The card field is the JOIN KEY of the estimator's card join
// (INV-queue-16): the recorder always records the dispatched chain-entry id,
// for local and remote entries alike (the recorded value and the join value
// are one opaque identity).

// Residency is the capture-time observation of the backend's state at the
// generation's start — the only KV-class evidence the generation's own facts
// carry. It is an observation, never an inference: a producer that cannot
// observe residency reports ResidencyUnobserved.
type Residency int

const (
	// ResidencyUnobserved: the producer cannot observe whether the backend's
	// prompt cache could have been resident (e.g. a remote endpoint).
	ResidencyUnobserved Residency = iota
	// ResidencyFreshLoad: the generation is the first the backend serves after
	// a model load/switch — no prompt cache could have been resident at its
	// start (any cache reuse was materialized from the engine's persisted
	// store: a host-RAM prompt-cache pool or an on-disk conversation tier).
	ResidencyFreshLoad
	// ResidencyResident: the backend had already served a generation on the
	// same live backend before this one (its prompt cache may be resident).
	ResidencyResident
)

// GenerationFacts are the generation's own capture-time facts (D20 §3.1's
// model, card, started_at, finished_at and switch_ms evidence) — the producing
// backend supplies them at the extraction seam; they never come from the
// backend body.
type GenerationFacts struct {
	// Model is the opaque runtime key of the backend that served the
	// generation (models.json id — never a model name literal, INV-config-5).
	Model string
	// Card is the chain-entry id the generation ran on (wire.Dispatched.Entry,
	// INV-queue-15 — e.g. `card-GPU-…` for a local card or `remote-<name>` for
	// a remote slot). It is the telemetry join key: the estimator joins
	// recorded rows to a chain entry on this exact opaque value
	// (INV-queue-16), so BOTH local and remote entries record their entry id —
	// never a raw GPU UUID, and a remote slot is never recorded absent ("").
	Card string
	// StartedAt / FinishedAt are the generation's wall-clock bounds in
	// fractional Unix seconds (request sent -> response complete).
	StartedAt  float64
	FinishedAt float64
	// Residency is the backend's observed state at the generation's start.
	Residency Residency
	// LoadMs is the observed model load cost (backend spawn -> first positive
	// readiness) that preceded this generation, in milliseconds (0 = not
	// measured). It is the record's switch_ms only for a generation that is
	// first after that load.
	LoadMs float64
}

// ExtractTimings maps one backend completion body onto the INV-execution-13
// telemetry record. It returns nil when the body reports no usable measurement
// at all — the MISSING-timings case, which is accepted and recorded as the
// unknown record (never rejected). It never clamps or repairs values; a
// record built from a malformed body is rejected later at the wire boundary.
func ExtractTimings(payload []byte, facts GenerationFacts) *wire.Timings {
	var body struct {
		Timings map[string]any `json:"timings"`
		Usage   map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil
	}
	tim, use := body.Timings, body.Usage
	if tim == nil {
		return nil
	}

	// The `timings` object is the record's presence signal: without at least
	// one usable measurement in it the completion carries no record at all
	// (MISSING timings -> the unknown record), whatever `usage` reports.
	ttft, ttftOK := floatField(tim, "ttft_ms")
	prefillMs, prefillMsOK := floatField(tim, "prompt_ms")
	decodeMs, decodeMsOK := floatField(tim, "predicted_ms")
	prefillTPS, prefillTPSOK := floatField(tim, "prompt_per_second")
	decodeTPS, decodeTPSOK := floatField(tim, "predicted_per_second")
	if !decodeTPSOK {
		decodeTPS, decodeTPSOK = floatField(tim, "tokens_per_sec")
	}
	prompt, promptOK := intField(tim, "prompt_n")
	cached, cachedOK := reusedField(tim)
	generated, generatedOK := intField(tim, "predicted_n")
	if !(promptOK || cachedOK || generatedOK || ttftOK || prefillMsOK ||
		decodeMsOK || prefillTPSOK || decodeTPSOK) {
		return nil
	}

	// Token-count backfill from the OpenAI `usage` object for a present record
	// whose `timings` object omits a count (the same measurements in the
	// OpenAI shape).
	// llama-server's `prompt_n` counts only the tokens it processed; the
	// reused ones are `cache_n`. The wire's prompt_tokens is the whole prompt
	// (cached_tokens is a part of it, the OpenAI `usage` meaning the estimator
	// reads), so a timings-sourced count adds the reuse back. Live 2026-11-06:
	// prompt_n 4, cache_n 99, usage 103; mapping prompt_n alone clamped the
	// 99 reused tokens to 4 and erased the KV evidence.
	promptProcessedOnly := promptOK
	if !promptOK {
		prompt, promptOK = intField(use, "prompt_tokens")
	}
	if !cachedOK {
		if details, ok := use["prompt_tokens_details"].(map[string]any); ok {
			cached, cachedOK = intField(details, "cached_tokens")
		}
	}
	if !generatedOK {
		generated, generatedOK = intField(use, "completion_tokens")
	}
	if promptProcessedOnly && cachedOK {
		prompt += cached
	}
	// The wire's prompt_tokens is the whole prompt, which is exactly the
	// OpenAI `usage.prompt_tokens` meaning. When the engine reports no reuse
	// count this reader knows, `prompt_n` alone is only the processed part
	// (the quantized backend's `prompt_cached` was unknown until 2026-11-24: every
	// card-b-model-1 row recorded the ~300 processed tokens of a 61k prompt,
	// cached 0, kv unknown), so the whole prompt is usage's. Any disagreement
	// is logged so the next engine's dialect shows in the journal instead of
	// skewing the estimator in silence.
	if whole, ok := intField(use, "prompt_tokens"); ok && promptProcessedOnly && whole != prompt {
		log.Printf("timings_prompt_disagree model=%s card=%s timings_prompt=%d usage_prompt=%d cached_known=%t",
			facts.Model, facts.Card, prompt, whole, cachedOK)
		if !cachedOK {
			prompt = whole
		}
	}

	// switch_ms and kv_class_at_start come only from the generation's own
	// facts (never fabricated from the body).
	switchMs := 0.0
	if facts.Residency == ResidencyFreshLoad {
		switchMs = facts.LoadMs
	}
	rec := &wire.Timings{
		PromptTokens:    prompt,
		CachedTokens:    cached,
		GeneratedTokens: generated,
		TTFTMs:          ttft,
		PrefillMs:       prefillMs,
		DecodeMs:        decodeMs,
		DecodeTPS:       decodeTPS,
		PrefillTPS:      prefillTPS,
		SwitchMs:        switchMs,
		KVClassAtStart:  kvClassAtStart(cachedOK, cached, facts.Residency),
		Model:           facts.Model,
		Card:            facts.Card,
		StartedAt:       facts.StartedAt,
		FinishedAt:      facts.FinishedAt,
	}
	// 2026-10-29 wiring-audit decision (factory fix, invariant 1): impossible
	// telemetry is ADVISORY — it is clamped/dropped here so a good completion
	// survives its own bad numbers (the pre-change behavior shipped the
	// impossible record unmangled, the wire boundary rejected the whole
	// completion for it, and the job's terminal was lost). The repair is
	// logged (the notes name fields and numbers, never payload content).
	if notes := rec.Sanitize(); len(notes) > 0 {
		log.Printf("timings_sanitized model=%s card=%s: %s",
			facts.Model, facts.Card, strings.Join(notes, "; "))
	}
	return rec
}

// kvClassAtStart derives the best-effort KV class from the generation's own
// facts (D20 §2/§3.1): it is an observation, never a guess, and the explicit
// "unknown" is the honest answer whenever the facts are indeterminate.
//
//   - cache reuse reported (> 0 cached tokens) after a fresh load: the cache
//     was materialized from the engine's persisted store (host-RAM pool or
//     on-disk conversation tier), not resident -> parked.
//   - cache reuse reported on an already-resident backend -> warm (a resident
//     prompt-cache hit is the only warm evidence a generation carries).
//   - first generation after a load/switch with no cache reuse: no prompt
//     cache could have been resident -> cold.
//   - anything else (no cache count reported, or a no-reuse prefill on a
//     resident backend — which cannot be distinguished from a novel prefix)
//     -> unknown.
func kvClassAtStart(cachedKnown bool, cached int64, res Residency) string {
	if cachedKnown && cached > 0 {
		if res == ResidencyFreshLoad {
			return wire.KVClassParked
		}
		return wire.KVClassWarm
	}
	if res == ResidencyFreshLoad {
		return wire.KVClassCold
	}
	return wire.KVClassUnknown
}

// reusedField reads the engine's count of reused (prompt-cache) tokens from
// its `timings` object. Engines name the same measurement differently:
// llama-server and Model-B write `cache_n`, the quantized backend (card-b-model-1) writes
// `prompt_cached`; both sit beside a `prompt_n` that counts only the
// processed tokens. The first name present is the measurement.
func reusedField(tim map[string]any) (int64, bool) {
	for _, key := range [...]string{"cache_n", "prompt_cached"} {
		if v, ok := intField(tim, key); ok {
			return v, true
		}
	}
	return 0, false
}

// intField reads one integral measurement from a decoded JSON object. ok is
// false when the key is absent or its value is not a number the wire's int64
// field can represent exactly (a wrong-typed or fractional value is not a
// reported measurement; a representable NEGATIVE is mapped as-is so the wire
// boundary — never this mapper — rejects it).
func intField(m map[string]any, key string) (int64, bool) {
	v, ok := numField(m, key)
	if !ok {
		return 0, false
	}
	// Integral and inside int64 range (the bounds are exactly representable as
	// float64); anything else cannot be mapped without loss.
	if v != math.Trunc(v) || v < -(1<<63) || v >= 1<<63 {
		return 0, false
	}
	return int64(v), true
}

// floatField reads one finite measurement from a decoded JSON object. ok is
// false when the key is absent or its value is not a JSON number (JSON cannot
// carry NaN/Inf, so a parsed number is always finite; a representable
// NEGATIVE is mapped as-is and rejected later at the wire boundary).
func floatField(m map[string]any, key string) (float64, bool) {
	return numField(m, key)
}

// numField reads a JSON number from a decoded object. ok is false when the key
// is absent or its value is not a number.
func numField(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key].(float64) // encoding/json decodes every JSON number as float64
	return v, ok
}
