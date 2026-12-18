package adapt

import (
	"slices"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromGW maps one gateway sample into domain "command".
//
// Hero precedence (the old story_builders.py order):
//
//	condition                          state.CommandHero
//	a row is running                   answering
//	a row is waiting                   queued
//	a chain entry reports a profile    listening
//	otherwise                          offline
//
// Persona is the running row's (the gateway reveals it on running rows only);
// Model is what that row names, else every loaded profile. The pace is the
// newest measured generation's decode rate; every measured generation rides along
// for the feed, with its finish time when the plane gave one.
func FromGW(s gwmon.Snapshot) state.CommandCore {
	out := state.CommandCore{
		AvgJobS:       float64(s.AvgJobSecs),
		AvgJobKnown:   s.AvgJobKnown,
		BackendOnline: s.Reported && len(s.Entries) > 0,
		Recent:        make([]state.Generation, 0, len(s.Generations)),
	}
	for _, g := range s.Generations {
		gen := state.Generation{JobID: g.JobID, Model: g.Model, Tokens: g.GeneratedTokens, TPS: g.DecodeTPS}
		if g.Kind == gwmon.KindRender {
			gen.Render, gen.Card, gen.Executor = true, g.Card, g.Executor
			gen.Steps, gen.Rate, gen.RateUnit = g.Steps, g.Rate, g.RateUnit
			gen.Model = strings.TrimPrefix(g.Model, renderRuntimePrefix)
		}
		if g.FinishedTS > 0 {
			gen.At = time.Unix(0, int64(g.FinishedTS*1e9))
		}
		out.Recent = append(out.Recent, gen)
	}
	running := false
	for _, r := range s.Rows {
		if r.Status != "running" {
			out.WaitingTurns++
		} else if !running {
			running = true
			out.Persona, out.Model = r.Persona, r.NamedModel
		}
	}
	if out.Model == "" {
		out.Model = loadedProfiles(s.Entries)
	}
	for _, g := range s.Generations { // newest first: the newest token rate
		if g.Kind != gwmon.KindRender {
			out.PaceTokPerSec = g.DecodeTPS
			break
		}
	}
	switch {
	case running:
		out.Hero = state.CommandAnswering
	case out.WaitingTurns > 0:
		out.Hero = state.CommandQueued
	case out.BackendOnline:
		out.Hero = state.CommandListening
	default:
		out.Hero = state.CommandOffline
	}
	return out
}

// loadedProfiles joins the distinct reported profiles in entry order.
func loadedProfiles(entries []gwmon.Entry) string {
	var names []string
	for _, e := range entries {
		if !slices.Contains(names, e.Profile) {
			names = append(names, e.Profile)
		}
	}
	return strings.Join(names, " \u00b7 ")
}
