package render

// Easing maps linear progress t in [0,1] to eased progress. Easing
// functions are pure and allocation-free (draw-path budget).
type Easing func(t float64) float64

// EaseOutCubic is the DESIGN.md default for value tweens: fast settle,
// gentle arrival. Used for counters (300–600 ms) and status changes.
func EaseOutCubic(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	u := 1 - t
	return 1 - u*u*u
}

// EaseInOutCubic is the DESIGN.md curve for page moves (slide + fade,
// 400–700 ms): symmetric acceleration and deceleration.
func EaseInOutCubic(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	if t < 0.5 {
		return 4 * t * t * t
	}
	u := -2*t + 2
	return 1 - u*u*u/2
}

// Tween animates a scalar from its current value to a target over Dur
// seconds with an explicit easing (default EaseOutCubic). All progression
// is dt-based: the same simulated time yields the same end state at 30 or
// 60 fps (DESIGN.md §4 hard rule).
type Tween struct {
	Dur   float64 // seconds; <= 0 snaps instantly
	Ease  Easing  // nil = EaseOutCubic
	value float64
	from  float64
	to    float64
	t     float64 // elapsed seconds since Set
}

// NewTween starts a tween fixed at v.
func NewTween(v float64) Tween {
	return Tween{value: v, from: v, to: v}
}

// Set retargets over dur seconds with the default ease-out cubic curve,
// starting from the current animated value (in-flight tweens stay
// continuous).
func (tw *Tween) Set(to, dur float64) {
	tw.SetEased(to, dur, nil)
}

// SetEased retargets with an explicit easing (nil = ease-out cubic).
func (tw *Tween) SetEased(to, dur float64, e Easing) {
	tw.from = tw.Value()
	tw.to = to
	tw.t = 0
	tw.Dur = dur
	tw.Ease = e
	if dur <= 0 {
		tw.value = to
	}
}

// Update advances the tween by dt seconds.
func (tw *Tween) Update(dt float64) {
	if tw.Dur <= 0 || dt <= 0 {
		return
	}
	tw.t += dt
	if tw.t >= tw.Dur {
		tw.value = tw.to
		tw.t = tw.Dur
		return
	}
	e := tw.Ease
	if e == nil {
		e = EaseOutCubic
	}
	tw.value = tw.from + (tw.to-tw.from)*e(tw.t/tw.Dur)
}

// Value returns the current animated value.
func (tw *Tween) Value() float64 {
	if tw.Dur <= 0 || tw.t >= tw.Dur {
		return tw.to
	}
	return tw.value
}

// Done reports whether the tween has reached its target.
func (tw *Tween) Done() bool { return tw.Dur <= 0 || tw.t >= tw.Dur }
