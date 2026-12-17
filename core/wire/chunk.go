package wire

import "fmt"

// EventChunk is the live token delta kind (the port of the retired
// queue_stream's live chunks): partial assistant text flowing to the caller
// WHILE the generation runs, never only at completion.
const EventChunk = "job.chunk"

// Chunk is one live token delta for a job (its kind rides the frame envelope,
// like every wire event).
type Chunk struct {
	JobID string  `json:"job_id"`
	Delta string  `json:"delta"`
	At    float64 `json:"at"`
}

// Kind implements Event.
func (Chunk) Kind() string { return EventChunk }

// Validate checks a Chunk.
func (c Chunk) Validate() error {
	if c.JobID == "" {
		return fmt.Errorf("job.chunk: job_id is required")
	}
	return nil
}
