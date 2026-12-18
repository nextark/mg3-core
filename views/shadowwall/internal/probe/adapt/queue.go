package adapt

import (
	"strings"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// entryOf is a local card's chain entry id (the identity the gateway's leases,
// profiles and generations all use for it).
func entryOf(c state.GPUCard) string { return "card-" + c.UUID }

// cardLabel names a chain entry for display: a known local card's id, a remote
// slot's name, else "".
func cardLabel(entry string, cards []state.GPUCard) string {
	for _, c := range cards {
		if c.UUID != "" && entryOf(c) == entry {
			return c.ID
		}
	}
	name, _ := strings.CutPrefix(entry, remotePrefix)
	if name != entry {
		return name
	}
	return ""
}

// FromQueue projects the live rows onto the wall's queue table: the rows in
// wire order (running first), each with the card its lease holds or, for a
// row that holds none (a remote slot's job), the entry that accepted it; a
// waiting row with the hold that keeps it and the card that hold names; then one row
// per active lease that backs no queue row. Such a holder (worker's own jobs,
// say) is work on a card even though it never entered this queue. Absent
// columns stay empty and render as designed empties.
func FromQueue(s gwmon.Snapshot, cards []state.GPUCard) state.QueueTable {
	leaseOf := make(map[string]gwmon.Lease, len(s.Leases))
	for _, l := range s.Leases {
		if l.ActiveJobID != "" {
			leaseOf[l.ActiveJobID] = l
		}
	}
	// profileOf maps a chain entry to the backend model the gateway reports loaded
	// on it — the same source the header's card tag reads (operator: show the model
	// on a running queue row so the card AND model are both known).
	profileOf := make(map[string]string, len(s.Entries))
	for _, e := range s.Entries {
		profileOf[e.Entry] = e.Profile
	}
	out := state.QueueTable{Items: make([]state.QueueItem, 0, len(s.Rows)+len(s.Leases))}
	// The queue's advisory start windows by job id (INV-queue-16): a held
	// row's countdown reads the queue's own earliest bound, never one the
	// wall computes.
	startsIn := make(map[string]float64, len(s.Windows))
	for _, w := range s.Windows {
		startsIn[w.JobID] = w.StartsIn.EarliestSecs
	}
	// The queue's advisory free windows by chain entry (INV-queue-16): a
	// running row's grace countdown reads its card's own bound, never one the
	// wall computes. Keyed by the entry the gateway named.
	freesIn := make(map[string]float64, len(s.CardFrees))
	for _, w := range s.CardFrees {
		freesIn[w.Entry] = w.FreesIn.EarliestSecs
	}
	for _, r := range s.Rows {
		item := state.QueueItem{
			JobID:      r.JobID,
			Subject:    r.Subject,
			Capability: r.Capability,
			NamedModel: r.NamedModel,
			Persona:    r.Persona,
			Priority:   r.Priority,
			Running:    strings.EqualFold(r.Status, "running"),
			QueuedAt:   r.QueuedTS,
			StartedAt:  r.StartedTS,
			Hold:       r.Hold,
			StartsIn:   -1,
			FreesIn:    -1,
		}
		if !item.Running {
			if v, ok := startsIn[r.JobID]; ok && v > 0 {
				item.StartsIn = v
			}
		}
		if r.IsRender() {
			item.Render, item.RenderModel = true, r.RenderModel
			if p := r.Progress; p != nil {
				item.Step, item.Steps, item.HasSteps = p.Step, p.Steps, true
			}
		}
		if item.Running {
			item.Card = cardLabel(r.Entry, cards)
			item.Model = profileOf[r.Entry]
			// The grace countdown a running row fades against: the card's
			// own advisory free window (INV-queue-16), read from the
			// gateway's estimator. Absent stays absent (< 0), never a
			// fabricated bound.
			if v, ok := freesIn[r.Entry]; ok && v > 0 {
				item.FreesIn = v
			}
		} else {
			item.HoldOn = cardLabel(r.Entry, cards)
		}
		if l, ok := leaseOf[r.JobID]; ok {
			item.Card = cardLabel(l.Card, cards)
			if item.Model == "" {
				item.Model = profileOf[l.Card]
			}
			delete(leaseOf, r.JobID)
		}
		out.Items = append(out.Items, item)
	}
	idleFromMetrics(&out, s, cards)
	for _, l := range s.Leases {
		if _, foreign := leaseOf[l.ActiveJobID]; foreign && l.Phase == "active" {
			row := state.QueueItem{
				JobID:    l.LeaseID,
				Subject:  l.Holder(),
				Card:     cardLabel(l.Card, cards),
				Model:    profileOf[l.Card],
				Priority: l.Priority,
				Running:  true,
				StartsIn: -1,
				FreesIn:  -1,
			}
			// The foreign holder's grace countdown: its card's own advisory
			// free window (INV-queue-16), absent stays absent.
			if v, ok := freesIn[l.Card]; ok && v > 0 {
				row.FreesIn = v
			}
			out.Items = append(out.Items, row)
		}
	}
	// The standing deploy drain (GET /v1/queue/drain): the header's DRAIN
	// countdown reads its deadline. Nil when no freeze stands; the wall never
	// computes one.
	if d := s.Drain; d != nil {
		out.Drain = &state.QueueDrain{SinceUnix: d.SinceUnix, UntilUnix: d.UntilUnix, Reason: d.Reason, FreezeAll: d.FreezeAll}
	}
	// The standing card lock's word (the overview's reserved queue_lock
	// field, docs/plans/CARD_LOCK.md): the banner beside the DRAIN countdown.
	// Empty when no lock stands; the wall never fabricates one.
	if l := s.QueueLock; l != nil {
		out.LockWord = *l
	}
	return out
}

// idleFromMetrics carries the metrics read onto the table: the reloads of the
// last hour summed over every entry, and each entry whose idle-with-work spell
// is past the queue's own alarm, named as the wall names the entry, with the
// waiting job's persona from the rows of the same sample.
func idleFromMetrics(out *state.QueueTable, s gwmon.Snapshot, cards []state.GPUCard) {
	persona := make(map[string]string, len(s.Rows))
	for _, r := range s.Rows {
		persona[r.JobID] = r.Persona
	}
	for _, e := range s.Metrics {
		out.Reloads1h += e.Switches1h
		sp := e.IdleNow
		if sp == nil || sp.Secs < int64(s.IdleAlarmSecs) {
			continue
		}
		name := cardLabel(e.Entry, cards)
		if name == "" {
			name = e.Entry
		}
		out.IdleWithWork = append(out.IdleWithWork, state.IdleWithWork{Entry: name, Since: sp.Since,
			Persona: persona[sp.JobID], Priority: sp.Priority, Hold: sp.Hold})
	}
}
