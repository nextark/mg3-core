package adapt

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/deskmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromDeskHero(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC)
	healthy := deskmon.Snapshot{At: now, Health: deskmon.HealthOK, HealthAt: now, MirrorAt: now.Add(-time.Hour)}
	silent := func(quiet time.Duration) func(*deskmon.Snapshot) {
		return func(s *deskmon.Snapshot) { s.Health, s.HealthAt = deskmon.HealthNone, now.Add(-quiet) }
	}
	for _, tc := range []struct {
		name   string
		mutate func(*deskmon.Snapshot)
		want   state.DeskHero
	}{
		{"healthy", func(*deskmon.Snapshot) {}, state.DeskRegime},
		{"degraded", func(s *deskmon.Snapshot) { s.Health = deskmon.HealthDegraded }, state.DeskHealthDegraded},
		{"a missed minute is jitter", silent(time.Minute), state.DeskRegime},
		{"silent just inside ten minutes", silent(10 * time.Minute), state.DeskRegime},
		{"silent past ten minutes", silent(10*time.Minute + time.Second), state.DeskHealthDown},
		{"mirror just inside three hours", func(s *deskmon.Snapshot) { s.MirrorAt = now.Add(-3 * time.Hour) }, state.DeskRegime},
		{"mirror past three hours", func(s *deskmon.Snapshot) { s.MirrorAt = now.Add(-3*time.Hour - time.Second) }, state.DeskMirrorStale},
		{"an empty mirror is stale", func(s *deskmon.Snapshot) { s.MirrorAt = time.Time{} }, state.DeskMirrorStale},
		{"degraded beats a stale mirror", func(s *deskmon.Snapshot) {
			s.Health, s.MirrorAt = deskmon.HealthDegraded, now.Add(-4*time.Hour)
		}, state.DeskHealthDegraded},
		{"down beats a stale mirror", func(s *deskmon.Snapshot) {
			silent(time.Hour)(s)
			s.MirrorAt = now.Add(-4 * time.Hour)
		}, state.DeskHealthDown},
	} {
		s := healthy
		tc.mutate(&s)
		if got := FromDesk(s).Hero; got != tc.want {
			t.Errorf("%s: hero = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFromDeskFacts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC)
	got := FromDesk(deskmon.Snapshot{
		At: now, HealthAt: now.Add(-720 * time.Second), MirrorAt: now.Add(-time.Hour),
		RegimeKnown: true, RegimePhase: "HARVEST", RollingHit: 0.75,
		LastEpisode: now.Add(-2 * time.Hour), PaperKnown: true, PaperOpen: 2, PaperUpdatedAt: now.Add(-15 * time.Minute),
		ResearchQueue: 3, DeepReads24h: 9, LastDeepRead: now.Add(-49 * time.Minute),
	})
	want := state.Desk{Hero: state.DeskHealthDown, HealthDownS: 720, MirrorAgeS: 3600,
		RegimeKnown: true, RegimePhase: "HARVEST", RollingHit: 0.75, LastEpisodeS: 7200,
		PaperKnown: true, PaperOpen: 2, PaperAgeS: 900, ResearchQueue: 3, DeepReads24h: 9, LastDeepReadS: 2940}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// An answering page has no down clock, however old its last answer reads.
	if a := FromDesk(deskmon.Snapshot{At: now, Health: deskmon.HealthOK, HealthAt: now, MirrorAt: now}); a.HealthDownS != 0 {
		t.Errorf("answering page: down for %v s", a.HealthDownS)
	}
	// Absent stays absent: nothing recorded, no age invented.
	if a := FromDesk(deskmon.Snapshot{At: now, Health: deskmon.HealthOK, HealthAt: now, MirrorAt: now}); a.LastEpisodeS != 0 || a.LastDeepReadS != 0 || a.RegimeKnown || a.PaperKnown {
		t.Errorf("absent = %+v", a)
	}
	if a := FromDesk(deskmon.Snapshot{At: now, Health: deskmon.HealthOK, HealthAt: now}); a.MirrorAgeS != 0 {
		t.Errorf("no mirror file got an age: %v", a.MirrorAgeS)
	}
}
