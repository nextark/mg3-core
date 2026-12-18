package render

import "math"

// Ambient loop helpers (DESIGN.md §4): at most one slow loop (<= 0.5 Hz)
// per pane region — a soft pulse, a slow sweep, or a drifting sparkline
// tail. All are dt-based and allocation-free.

// MaxPulseHz is the photosensitivity cap for ambient loops (DESIGN §4:
// nothing may approach the 2–60 Hz danger band).
const MaxPulseHz = 0.5

// Pulse is a smooth 0..1 sinusoidal liveness loop. Update must only be
// called while the data is fresh — freezing the loop is simply not
// advancing it (header pulse stops when stale).
type Pulse struct {
	freq  float64 // Hz, clamped to MaxPulseHz
	phase float64 // cycles
}

// NewPulse returns a pulse at hz (clamped to MaxPulseHz).
func NewPulse(hz float64) Pulse {
	if hz < 0 {
		hz = 0
	}
	if hz > MaxPulseHz {
		hz = MaxPulseHz
	}
	return Pulse{freq: hz}
}

// Update advances the loop by dt seconds.
func (p *Pulse) Update(dt float64) {
	p.phase += p.freq * dt
	if p.phase >= 1 {
		p.phase -= math.Floor(p.phase)
	}
}

// Value returns the eased 0..1 phase (raised cosine: no edge at wrap).
func (p *Pulse) Value() float64 {
	return 0.5 - 0.5*math.Cos(2*math.Pi*p.phase)
}

// Sweep is a slow 0..1 sawtooth (a drifting sweep across a region).
type Sweep struct {
	period float64 // seconds per cycle; <= 0 stays at 0
	phase  float64
}

// NewSweep returns a sweep with the given cycle period in seconds.
func NewSweep(period float64) Sweep { return Sweep{period: period} }

// Update advances the sweep by dt seconds.
func (s *Sweep) Update(dt float64) {
	if s.period <= 0 {
		return
	}
	s.phase += dt / s.period
	if s.phase >= 1 {
		s.phase -= math.Floor(s.phase)
	}
}

// Value returns the current sweep position in [0,1).
func (s *Sweep) Value() float64 { return s.phase }

// SparkPoints is the retained window of a Sparkline.
const SparkPoints = 60

// Sparkline is a bounded value window with an exponential tail fade for
// "drifting sparkline tail decay" (DESIGN §4 ambient liveness).
type Sparkline struct {
	vals [SparkPoints]float64
	n    int
}

// Push appends a sample, dropping the oldest beyond SparkPoints.
func (s *Sparkline) Push(v float64) {
	if s.n < SparkPoints {
		s.vals[s.n] = v
		s.n++
		return
	}
	copy(s.vals[:], s.vals[1:])
	s.vals[SparkPoints-1] = v
}

// Len returns the number of retained samples.
func (s *Sparkline) Len() int { return s.n }

// At returns sample i where 0 is the oldest retained and Len-1 the newest.
func (s *Sparkline) At(i int) float64 {
	if i < 0 || i >= s.n {
		return 0
	}
	return s.vals[i]
}

// Tail returns the fade weight of sample i (0..1): newest is 1 and older
// samples decay geometrically by decay^(age). decay clamps to (0,1].
func (s *Sparkline) Tail(i int, decay float64) float64 {
	if decay > 1 {
		decay = 1
	}
	if decay <= 0 {
		decay = 0.0001
	}
	age := s.n - 1 - i
	if age <= 0 {
		return 1
	}
	return math.Pow(decay, float64(age))
}
