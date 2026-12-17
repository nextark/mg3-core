package queue

import (
	"log"

	"github.com/nextark/mg3-core/core/wire"
)

// personaModel is shared across entries that serve the same registered model.
type personaModel struct {
	persona string
	model   string
}

func (q *Queue) personaModelLimit(job Job, entry string) (personaModel, int) {
	persona, ok := q.reg.Persona(job.Persona)
	if !ok {
		return personaModel{}, 0
	}
	model := q.order.runtimeOn(job, entry)
	return personaModel{persona: job.Persona, model: model}, persona.MaxConcurrentJobsOn(model)
}

// personaModelRoom counts both durable running rows and in-flight offers.
// Holding claimMu across the check and reservation prevents two pump lanes
// from taking the same last place. A reservation survives acceptance until
// markRunning has written the row and releaseClaim retires the offer.
func (q *Queue) personaModelRoom(jobID string, scope personaModel, limit int, reserve bool) bool {
	q.claimMu.Lock()
	defer q.claimMu.Unlock()
	running, err := q.store.listLight("SELECT "+scanColumns+" FROM jobs WHERE status = 'running' AND role = ?", scope.persona)
	if err != nil {
		log.Printf("persona_capacity_unreadable job=%s persona=%s model=%s err=%v", jobID, scope.persona, scope.model, err)
		return false
	}
	count := 0
	for _, job := range running {
		if job.JobID == jobID || q.personaOffers[job.JobID] == scope {
			continue
		}
		model := job.ExecutedRuntime
		if model == "" {
			model = q.order.runtimeOn(job, job.ExecutedEntry)
		}
		if model == scope.model || model == "" {
			count++
		}
	}
	for id, offered := range q.personaOffers {
		if id != jobID && offered == scope {
			count++
		}
	}
	if count >= limit {
		return false
	}
	if reserve {
		if q.personaOffers == nil {
			q.personaOffers = make(map[string]personaModel)
		}
		q.personaOffers[jobID] = scope
	}
	return true
}

func (q *Queue) offerPersona(offer func(string, wire.Dispatched) OfferOutcome, job Job, entry string, d wire.Dispatched) OfferOutcome {
	scope, limit := q.personaModelLimit(job, entry)
	if limit == 0 {
		return q.offerLease(offer, entry, d)
	}
	if !q.personaModelRoom(job.JobID, scope, limit, true) {
		return OfferBusy
	}
	outcome := q.offerLease(offer, entry, d)
	if outcome != OfferAccepted {
		q.claimMu.Lock()
		delete(q.personaOffers, job.JobID)
		q.claimMu.Unlock()
	}
	return outcome
}
