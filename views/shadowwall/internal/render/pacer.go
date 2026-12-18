package render

import "time"

// Frame pacing targets (M3.1): 60 Hz nominal, adaptive step down to 30 Hz
// when frame production overruns the interval. The GPU backend instead
// paces on vsync page-flip events (its Present blocks on the flip).
const (
	TargetFPSHigh = 60.0
	TargetFPSLow  = 30.0
	overrunSlack  = 1.25 // frame duration > interval*slack counts as overrun
	overrunFrames = 30   // consecutive overruns before the 60→30 step
)

// Pacer is the timer frame pacer for the memory/software backends. It is
// allocation-free per frame. Degradation is one-way (60→30 per the M3.1
// brief): a wall that fell behind once keeps the calm cadence rather than
// oscillating around the threshold.
type Pacer struct {
	interval  time.Duration
	next      time.Time
	last      time.Time
	overruns  int
	degraded  bool
	onDegrade func(fps float64) // optional logging hook, may be nil
}

// Start configures pacing at fps (<= 0 = unpaced, for tests).
func (p *Pacer) Start(fps float64, onDegrade func(fps float64)) {
	p.onDegrade = onDegrade
	p.degraded = false
	p.overruns = 0
	p.next, p.last = time.Time{}, time.Time{}
	if fps > 0 {
		p.interval = time.Duration(float64(time.Second) / fps)
	}
}

// Wait sleeps out the remainder of the current frame interval and feeds
// the adaptive step: call it once per frame, immediately before drawing.
func (p *Pacer) Wait() {
	if p.interval <= 0 {
		return
	}
	now := time.Now()
	if !p.last.IsZero() {
		p.observeFrame(now.Sub(p.last))
	}
	p.last = now

	if p.next.IsZero() {
		p.next = now.Add(p.interval)
		return
	}
	if d := p.next.Sub(now); d > 0 {
		time.Sleep(d)
		p.next = p.next.Add(p.interval)
	} else {
		// Fell behind (slow frame): resynchronize instead of bursting.
		p.next = now.Add(p.interval)
	}
}

// observeFrame feeds one measured frame duration into the adaptive step
// (factored out so tests drive it without real sleeps).
func (p *Pacer) observeFrame(frameDur time.Duration) {
	if frameDur > time.Duration(float64(p.interval)*overrunSlack) {
		p.overruns++
		if p.overruns >= overrunFrames && !p.degraded {
			p.degraded = true
			p.interval *= 2
			p.overruns = 0
			if p.onDegrade != nil {
				p.onDegrade(TargetFPSLow)
			}
		}
	} else {
		p.overruns = 0
	}
}

// TargetFPS reports the current pacing target (0 = unpaced).
func (p *Pacer) TargetFPS() float64 {
	if p.interval <= 0 {
		return 0
	}
	return float64(time.Second) / float64(p.interval)
}

// Degraded reports whether the adaptive step already fired.
func (p *Pacer) Degraded() bool { return p.degraded }
