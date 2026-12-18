package adapt

import (
	"strings"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// remotePrefix marks a remote slot's chain entry (remote-<name>).
const remotePrefix = "remote-"

// renderRuntimePrefix prefixes a render model to name its runtime (the queue's
// render:<model>, core/control/queue/PLAN.md C.3).
const renderRuntimePrefix = "render:"

// FromBackends maps the gateway's facts onto one row per serving backend: every
// local card, every remote slot that reported a profile. A row carries what is
// loaded, who holds the card and the measured rate of what the card serves now:
// the TOTAL across the card's concurrent slots — the sum of the decode rates of
// the generations the card served together, reconstructed from the newest
// generation's decode span (operator 2026-12-10: the rail must show the total
// tok/s, not the per-slot newest). A generation qualifies when the card's own
// runtime lease stands on it (then whatever key the completion was recorded
// under — the execution plane reported model-a-q5 loaded while recording its
// completions as model-a-q6, 2026-11-03), or, under a client's lease or no lease,
// when it was recorded under the model the entry reports loaded. A generation
// of a model since unloaded, on a card no runtime holds, says nothing about the
// card today. A remote slot that stopped reporting is absent here; the pane
// knows which rows it expects and shows the absence.
func FromBackends(s gwmon.Snapshot, cards []state.GPUCard) state.HostRoster {
	out := state.HostRoster{Cards: make([]state.HostCard, 0, len(cards)+len(s.Entries))}
	for _, c := range cards {
		out.Cards = append(out.Cards, backendRow(c.ID, entryOf(c), s))
	}
	for _, e := range s.Entries {
		if name, ok := strings.CutPrefix(e.Entry, remotePrefix); ok {
			out.Cards = append(out.Cards, backendRow(name, e.Entry, s))
		}
	}
	return out
}

func backendRow(id, entry string, s gwmon.Snapshot) state.HostCard {
	row := state.HostCard{ID: id}
	for _, e := range s.Entries {
		if e.Entry == entry {
			row.Model, row.Online = e.Profile, true
		}
	}
	runtime := false
	for _, l := range s.Leases {
		if l.Card == entry {
			row.Holder, row.Priority, row.Phase, row.IdleS = l.Holder(), l.Priority, l.Phase, l.IdleSecs
			runtime = !l.ClientHeld()
		}
	}
	// Finished generations supply the completion label and a fallback rate.
	// The live gateway aggregate overrides that estimate when available.
	qualifies := func(g gwmon.Generation) bool {
		return g.Kind != gwmon.KindRender && g.Card == entry && (runtime || (g.Model == row.Model && row.Model != ""))
	}
	newest := -1
	for i, g := range s.Generations { // newest first
		if qualifies(g) {
			newest = i
			break
		}
	}
	if newest >= 0 {
		g := s.Generations[newest]
		row.Answers, row.AnsweredAt = g.Model, g.FinishedTS
		total := g.DecodeTPS
		for i, o := range s.Generations {
			if i != newest && qualifies(o) && decodeSpanOverlaps(o, g) {
				total += o.DecodeTPS
			}
		}
		if total > 0 {
			row.TokPerSec, row.HasPace = total, true
		}
	}
	if live := s.LiveDecodeTPS[entry]; live > 0 {
		row.TokPerSec, row.HasPace = live, true
	}
	renderRow(&row, entry, s)
	return row
}

// decodeSpanOverlaps reports whether two generations decoded concurrently: a
// generation's decode span is [FinishedTS − tokens/rate, FinishedTS], and two
// spans intersect when one started before the other finished. For the
// history fallback the wall reads finished generations, so the span
// is the only evidence of concurrency it has.
func decodeSpanOverlaps(a, b gwmon.Generation) bool {
	dur := func(g gwmon.Generation) float64 {
		if g.DecodeTPS <= 0 {
			return 0
		}
		return float64(g.GeneratedTokens) / g.DecodeTPS
	}
	aStart := a.FinishedTS - dur(a)
	bStart := b.FinishedTS - dur(b)
	return aStart <= b.FinishedTS && bStart <= a.FinishedTS
}

// renderRow lets a render job running on the card speak for it (core/control/queue/PLAN.md
// C.6): its executor holds the card, its render model is what the card runs, and
// its last progress rate, in its own unit, is the card's pace. The render lane's
// lease names no client, so the lease alone cannot say who holds the card.
func renderRow(row *state.HostCard, entry string, s gwmon.Snapshot) {
	for _, r := range s.Rows {
		if !r.IsRender() || r.Status != "running" || r.Entry != entry {
			continue
		}
		row.Render = true
		row.Holder = strings.ToUpper(r.Persona)
		row.Model = strings.ToUpper(r.RenderModel)
		row.TokPerSec, row.HasPace, row.RateUnit = 0, false, ""
		if p := r.Progress; p != nil {
			row.TokPerSec, row.HasPace, row.RateUnit = p.Rate, true, p.Unit
		}
		return
	}
}
