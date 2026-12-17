package gateway

import (
	"log"
	"sort"
	"sync"
)

// genericPersonas tracks admissions that named a GENERIC persona: one whose
// name is a registry model key (`card-1-model-q`, `excluded_runtime-persona_a`), not a caller's
// own persona. Operator 2026-11-25: every caller names a dedicated persona; a
// caller that still sends a generic name is served exactly as before (it can
// never jam anything) and is reported so it can be fixed — the count per
// (persona, subject) rides GET /v1/queue/metrics `generic_personas`, which the
// sentinel's generic_persona source turns into one incident each. In memory
// since the control's start, like the metrics' other live figures.
type genericPersonas struct {
	mu   sync.Mutex
	uses map[[2]string]*genericPersonaUse
}

type genericPersonaUse struct {
	Persona string  `json:"persona"`
	Subject string  `json:"subject"`
	Count   int     `json:"count"`
	First   float64 `json:"first"`
	Last    float64 `json:"last"`
}

// note records one admission under persona when persona is generic. The
// first use of a (persona, subject) pair is logged with the request's
// User-Agent (a caller that declares no subject is found by it); later ones
// only count.
func (g *genericPersonas) note(isGeneric bool, persona, subject, userAgent string, now float64) {
	if !isGeneric {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.uses == nil {
		g.uses = map[[2]string]*genericPersonaUse{}
	}
	key := [2]string{persona, subject}
	u := g.uses[key]
	if u == nil {
		u = &genericPersonaUse{Persona: persona, Subject: subject, First: now}
		g.uses[key] = u
		log.Printf("generic_persona persona=%s subject=%q user_agent=%q (a model key named as the persona; served, reported in /v1/queue/metrics)", persona, subject, userAgent)
	}
	u.Count++
	u.Last = now
}

// snapshot answers every recorded use, sorted by persona then subject.
func (g *genericPersonas) snapshot() []genericPersonaUse {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]genericPersonaUse, 0, len(g.uses))
	for _, u := range g.uses {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Persona != out[j].Persona {
			return out[i].Persona < out[j].Persona
		}
		return out[i].Subject < out[j].Subject
	})
	return out
}

// isGenericPersona: the persona's name is a registry model key.
func (s *Server) isGenericPersona(persona string) bool {
	_, ok := s.reg.Model(persona)
	return ok
}
