package adapt

import (
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/deskmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Desk's own contract for "down" and "stale" (its desk-watch on host-c,
// the desk's own watcher script: DOWN_ALERT_SEC and MIRROR_STALE_SEC; renamed from
// deadman 2026-12-08). The wall says what Desk says; these are not the wall's to tune.
const (
	// healthDownAfter: the desk's page has not answered for ten minutes.
	healthDownAfter = 10 * time.Minute
	// mirrorStaleAfter: the newest mirrored file is older than three hours (the
	// copy is refreshed hourly).
	mirrorStaleAfter = 3 * time.Hour
)

// FromDesk maps one Desk read into domain "desk". Hero precedence:
//
//	condition                              state.DeskHero
//	no health answer for ten minutes       health_down (nothing below it can be trusted)
//	health answers "degraded"              health_degraded
//	mirror older than three hours or empty mirror_stale
//	otherwise                              regime
//
// Ages are relative to the sample stamp; an unknown stays 0 and is rendered as
// absent by the pane through the Known flags.
func FromDesk(s deskmon.Snapshot) state.Desk {
	age := func(t time.Time) float64 {
		if t.IsZero() {
			return 0
		}
		return ageSeconds(s.At, t)
	}
	out := state.Desk{
		MirrorAgeS:    age(s.MirrorAt),
		RegimeKnown:   s.RegimeKnown,
		RegimePhase:   s.RegimePhase,
		RollingHit:    clampFloat(s.RollingHit),
		LastEpisodeS:  age(s.LastEpisode),
		PaperKnown:    s.PaperKnown,
		PaperOpen:     s.PaperOpen,
		PaperAgeS:     age(s.PaperUpdatedAt),
		ResearchQueue: s.ResearchQueue,
		DeepReads24h:  s.DeepReads24h,
		LastDeepReadS: age(s.LastDeepRead),
	}
	if s.Health == deskmon.HealthNone {
		out.HealthDownS = age(s.HealthAt)
	}
	switch {
	case s.Health == deskmon.HealthNone && s.At.Sub(s.HealthAt) > healthDownAfter:
		out.Hero = state.DeskHealthDown
	case s.Health == deskmon.HealthDegraded:
		out.Hero = state.DeskHealthDegraded
	case s.MirrorAt.IsZero() || s.At.Sub(s.MirrorAt) > mirrorStaleAfter:
		out.Hero = state.DeskMirrorStale
	default:
		out.Hero = state.DeskRegime
	}
	return out
}
