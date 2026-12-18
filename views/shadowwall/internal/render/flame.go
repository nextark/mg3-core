package render

import "math"

// FlameMoments — the "Amplitude" craft layer (DESIGN §0: a little flame
// going here and there sometimes). Episodic warm flare-ups at panel edges
// and hero underlines: timed variety, never permanent, never cheesy.
// Deterministic schedule (same timeline every run), dt-based, and
// allocation-free (precomputed sprites only).
type FlameMoments struct {
	t  float64
	ep int
}

// Episode shape: a flare every flamePeriod seconds, burning for
// flameDur with a soft sin² envelope (well under the FlipGuard — it is
// additive light, not a luminance flip).
const (
	flamePeriod = 13.0
	flameDur    = 3.2
)

var flameOnce struct {
	done bool
	uni  FlameMoments
}

// Flame returns the shared flame clock (one episode schedule wall-wide).
func Flame() *FlameMoments {
	flameOnce.done = true
	return &flameOnce.uni
}

// Update advances the flame clock (dt-based).
func (f *FlameMoments) Update(dt float64) {
	if dt > 0 {
		f.t += dt
	}
}

// episodeAt returns the episode index and the in-episode phase at clock time t.
func (f *FlameMoments) episodeAt(t float64) (int, float64) {
	e := int(t / flamePeriod)
	ph := math.Mod(t, flamePeriod) / flameDur
	if ph > 1 {
		return e, -1 // between episodes
	}
	return e, ph
}

// at is the clock as one home sees it: stagger shifts the home's episodes along the
// shared schedule by that fraction of a period, so the wall's flames burn here and
// there, one home after another, never all at once.
func (f *FlameMoments) at(stagger float64) float64 { return f.t + stagger*flamePeriod }

// strengthAt is the flare envelope in [0,1] at clock time t (0 between episodes).
func (f *FlameMoments) strengthAt(t float64) float64 {
	_, ph := f.episodeAt(t)
	if ph < 0 {
		return 0
	}
	return math.Sin(math.Pi*ph) * math.Sin(math.Pi*ph)
}

// Strength is the flare envelope in [0,1] of the unstaggered home.
func (f *FlameMoments) Strength() float64 { return f.strengthAt(f.t) }

// Active reports whether the unstaggered home's episode is burning right now.
func (f *FlameMoments) Active() bool { return f.Strength() > 0 }

// EpisodeAt is the index of the episode a home at stagger is in or has last seen: a
// home that moves between places picks its place from it.
func (f *FlameMoments) EpisodeAt(stagger float64) int {
	e, _ := f.episodeAt(f.at(stagger))
	return e
}

// lickLayers is the stack of glows one tongue is built from: a wide dim foot on the
// edge, a narrower brighter core above it, a faint tip.
const lickLayers = 4

// DrawLick paints one flame lick along the bottom edge of r: two tongues of additive
// light rising from the edge, each a stack of glows that narrows and fades upward and
// flickers on its own, standing where this episode puts them. The light is the tint's
// own: cyan under the live title, amber under good news, red under bad (DESIGN §0, the
// fifth pass: a little flame here and there, in the palette). scale is the caller's
// strength, 1 for a lick at full; stagger places the home's episodes on the shared
// clock (see at); the episode envelope does the rest.
func (f *FlameMoments) DrawLick(c Canvas, r Rect, glow *Sprite, tint Color, scale, stagger float64) {
	if glow == nil || r.Empty() {
		return
	}
	t := f.at(stagger)
	st := f.strengthAt(t) * scale
	if st <= 0.01 {
		return
	}
	ep, _ := f.episodeAt(t)
	for k := 0; k < 2; k++ {
		fk := float64(k)
		// Where the tongue stands shifts each episode; it sways a little as it burns.
		pos := 0.18 + 0.64*float64((ep*2+k*3)%5)/4 + 0.025*math.Sin(t*1.7+fk*2.1)
		// The flicker: two incommensurate sines, so it never settles and never repeats
		// to the eye; the height and the lean follow it.
		flick := 0.78 + 0.22*math.Sin(t*31+fk*1.3)*math.Sin(t*19.7+fk*0.7)
		h := int(float64(r.H) * 1.35 * flick)
		if h < 30 {
			h = 30
		}
		w := r.W / 5
		if w > 3*h/2 {
			w = 3 * h / 2
		}
		if w < h {
			w = h
		}
		cx := r.X + int(pos*float64(r.W)) + int(2*math.Sin(t*13+fk*2))
		foot := r.Y + r.H
		for l := 0; l < lickLayers; l++ {
			q := float64(l) / float64(lickLayers-1) // 0 at the foot, 1 at the tip
			lw := int(float64(w) * (1 - 0.6*q))
			lh := int(float64(h) * (0.55 + 0.25*q))
			cy := foot - int(float64(h)*(0.12+0.45*q))
			a := st * (0.22 + 0.5*math.Sin(math.Pi*q)) // brightest in the core
			c.BlitSpriteAdd(glow, Rect{X: cx - lw/2, Y: cy - lh/2, W: lw, H: lh}, a, tint)
		}
	}
}

// The homes' places on the shared clock: one after another, so at any moment the flame
// burns at one or two places, never everywhere.
const (
	FlameLead = 0.0  // the lead pane's title
	FlameCard = 0.25 // the card that answers
	FlameRail = 0.5  // the rail's measure, a different third each episode
	FlameNews = 0.75 // the unseen-order count and a BAD alert
)
