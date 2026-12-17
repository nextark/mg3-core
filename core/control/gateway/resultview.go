package gateway

// The job-status `result` projection (docs/contracts/gateway.md): the
// reference job status read carries the completed run's RESULT in the shape
// the long-working clients parse (persona_a's video_prompt_rewrite reads
// result.content / result.oai_raw / result.model / result.service /
// result.timings.total_ms — the reference worker's result dict,
// worker_core/_runner.py). This port stores the backend's retained
// chat.completion body on the queue row (Job.Result — slot.ParseCompletion
// keeps it verbatim) beside the executed-runtime key and the telemetry
// record; this file projects those DURABLE facts into the reference shape.
//
// Provenance is never invented: `model` is the recorded served-model key (on a
// remote slot the identity the admission probe observed serving, never the
// slot's declared anchor — CORE_REQUESTS 2026-11-24 R4),
// `service` the recorded serving identity (the executed chain entry on the
// row, resolved to the served model's unit — the reference result's service
// names the serving backend service), and
// `timings` rides only when a telemetry record exists. A run whose row
// carries no provenance evidence reports empty/absent fields and the
// caller's own provenance gate refuses it — never a fabricated identity.

import (
	"encoding/json"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// resultView projects one durable job row into the reference result shape
// (content / oai_raw / model / service / timings), or nil when the run
// retained no result.
func (s *Server) resultView(job *queue.Job) map[string]any {
	if job == nil || len(job.Result) == 0 {
		return nil
	}
	raw := job.Result

	// The stored body is the OpenAI completion: its answer text and its own
	// model field are both read from it (oai_raw keeps the body verbatim —
	// that IS the reference's oai_raw).
	var body struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(raw, &body)
	content := ""
	if len(body.Choices) > 0 {
		content = body.Choices[0].Message.Content
	}

	// Provenance chain: the executed runtime key (the model_key that served),
	// then the telemetry record's own model identity, then the body's own
	// model field.
	rec, ok, _ := s.queue.TelemetryForJob(job.JobID)
	var timings *wire.Timings
	if ok {
		timings = rec.Timings
	}
	model := job.ExecutedRuntime
	if model == "" && timings != nil {
		model = timings.Model
	}
	if model == "" {
		model = body.Model
	}

	// The serving identity: the runtime that served, never the card's
	// resident by default. The device is the row's recorded executed entry
	// (SE-9); a row completed before the store recorded it carries the same
	// fact only in its telemetry record. Neither = no evidence = empty.
	entry := job.ExecutedEntry
	if entry == "" && timings != nil {
		entry = timings.Card
	}
	service := ""
	if entry != "" {
		service = servingUnit(s.reg, entry, model)
	}

	view := map[string]any{
		"content": content,
		"oai_raw": json.RawMessage(raw),
		"model":   model,
		"service": service,
	}
	if timings != nil {
		tm := timingsMap(timings)
		if timings.StartedAt > 0 && timings.FinishedAt > 0 {
			// The reference's timings.total_ms is the generation's execution
			// wall time in milliseconds; the record's clock facts carry it.
			tm["total_ms"] = (timings.FinishedAt - timings.StartedAt) * 1000
		}
		view["timings"] = tm
	}
	return view
}

// timingsMap renders the telemetry record as its wire JSON object (its own
// snake_case members) so the result's timings member carries the recorded
// measurements as captured.
func timingsMap(t *wire.Timings) map[string]any {
	b, err := json.Marshal(t)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return map[string]any{}
	}
	return m
}

// servingUnit names the runtime that served a job (INV-gateway-8: provenance is
// never invented, and never a neighbour's): the served model's own unit, since
// every local model names one (CO-14, the residents included); otherwise the
// model key (a runtime with no unit). A run on a remote slot entry is served by
// the device, never by a local unit: its model key (the identity the slot
// observed serving, R4) can equal a local model's key — the 2026-11-24 device-b
// `card-b-q4` profile shared the local card-2's — and that unit is a neighbour's.
// A job without a served model has no evidence and reads empty.
func servingUnit(reg *config.Registry, entry, model string) string {
	if model == "" {
		return ""
	}
	if _, remote := reg.Slot(entry); remote {
		return model
	}
	if u, ok := reg.ManagedUnits()[model]; ok {
		return u.Name
	}
	return model
}
