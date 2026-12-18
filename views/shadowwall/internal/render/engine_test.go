package render

import (
	"math"
	"strconv"
	"testing"
	"time"
)

// ---- easing curves (DESIGN §4) ----

func TestEaseOutCubicShape(t *testing.T) {
	if EaseOutCubic(0) != 0 || EaseOutCubic(1) != 1 {
		t.Fatal("endpoints")
	}
	// Fast start, gentle arrival: past the midpoint early.
	if EaseOutCubic(0.5) <= 0.5 {
		t.Fatalf("mid = %v", EaseOutCubic(0.5))
	}
	for i := 0; i <= 100; i++ {
		tt := float64(i) / 100
		a, b := EaseOutCubic(tt), EaseOutCubic(tt+0.01)
		if b < a {
			t.Fatalf("not monotonic at %v", tt)
		}
	}
}

func TestEaseInOutCubicShape(t *testing.T) {
	if EaseInOutCubic(0) != 0 || EaseInOutCubic(1) != 1 {
		t.Fatal("endpoints")
	}
	if math.Abs(EaseInOutCubic(0.5)-0.5) > 1e-9 {
		t.Fatalf("mid = %v", EaseInOutCubic(0.5))
	}
	// Symmetric: f(t) == 1-f(1-t).
	for _, tt := range []float64{0.1, 0.25, 0.4, 0.6, 0.75, 0.9} {
		if math.Abs(EaseInOutCubic(tt)-(1-EaseInOutCubic(1-tt))) > 1e-9 {
			t.Fatalf("asymmetric at %v", tt)
		}
	}
	if EaseInOutCubic(0.25) >= 0.25 || EaseInOutCubic(0.75) <= 0.75 {
		t.Fatal("should be slow at both ends")
	}
}

// ---- tweens ----

func TestTweenCompletesAtTarget(t *testing.T) {
	tw := NewTween(0)
	tw.SetEased(1, 0.45, EaseInOutCubic)
	tw.Update(0.2)
	if tw.Done() {
		t.Fatal("done too early")
	}
	tw.Update(1)
	if !tw.Done() || tw.Value() != 1 {
		t.Fatalf("end state %+v %v", tw, tw.Value())
	}
	// Zero duration snaps.
	tw.Set(7, 0)
	if tw.Value() != 7 || !tw.Done() {
		t.Fatal("zero-dur snap")
	}
}

// Frame-rate independence: identical end state at 30 and 60 fps for equal
// simulated time (DESIGN §4 hard rule). Compared at an instant between
// transitions so frame-grid boundary drift cannot fluke the result.
func TestTweenDTIndependence30vs60(t *testing.T) {
	sim := func(fps int) float64 {
		tw := NewTween(0)
		tw.SetEased(1, 0.4, EaseInOutCubic)
		dt := 1.0 / float64(fps)
		steps := int(26.0 / dt)
		for i := 0; i < steps; i++ {
			tw.Update(dt)
		}
		return tw.Value()
	}
	v30, v60 := sim(30), sim(60)
	if math.Abs(v30-v60) > 1e-9 {
		t.Fatalf("tween value %v vs %v", v30, v60)
	}
}

// ---- ambient loops ----

func TestPulseCapAndRange(t *testing.T) {
	p := NewPulse(3.0) // clamped to MaxPulseHz
	q := NewPulse(MaxPulseHz)
	for i := 0; i < 50; i++ {
		p.Update(0.02)
		q.Update(0.02)
		if p.Value() != q.Value() {
			t.Fatal("pulse above MaxPulseHz not clamped")
		}
		if p.Value() < 0 || p.Value() > 1 {
			t.Fatalf("pulse out of range: %v", p.Value())
		}
	}
	// Raised cosine: starts and wraps near 0, peaks at half period.
	r := NewPulse(0.5)
	if r.Value() != 0 {
		t.Fatalf("start = %v", r.Value())
	}
	r.Update(1.0) // half period → peak
	if math.Abs(r.Value()-1) > 1e-9 {
		t.Fatalf("peak = %v", r.Value())
	}
	r.Update(1.0) // full period → wrap
	if math.Abs(r.Value()) > 1e-9 {
		t.Fatalf("wrap = %v", r.Value())
	}
}

func TestSweepCycle(t *testing.T) {
	s := NewSweep(2)
	s.Update(0.5)
	if math.Abs(s.Value()-0.25) > 1e-9 {
		t.Fatalf("value = %v", s.Value())
	}
	s.Update(2.0) // wraps
	if s.Value() < 0 || s.Value() >= 1 {
		t.Fatalf("wrap = %v", s.Value())
	}
}

func TestSparklineTailDecay(t *testing.T) {
	var s Sparkline
	for i := 0; i < 5; i++ {
		s.Push(float64(i))
	}
	if s.Len() != 5 || s.At(0) != 0 || s.At(4) != 4 {
		t.Fatalf("window %d %v %v", s.Len(), s.At(0), s.At(4))
	}
	oldest := s.Tail(0, 0.5)
	newest := s.Tail(4, 0.5)
	if !(newest == 1 && oldest < 0.1) {
		t.Fatalf("decay: oldest %v newest %v", oldest, newest)
	}
	// Fill past the window: bounded ring keeps SparkPoints samples.
	for i := 0; i < 200; i++ {
		s.Push(float64(i))
	}
	if s.Len() != SparkPoints {
		t.Fatalf("len = %d", s.Len())
	}
}

// ---- photosensitivity backstop (DESIGN §4) ----

func TestFlipGuardCapsAtThreePerSecond(t *testing.T) {
	var g FlipGuard
	base := time.Unix(1_800_000_000, 0)
	for i := 0; i < MaxFlipsPerSec; i++ {
		if !g.Allow(base.Add(time.Duration(i) * 10 * time.Millisecond)) {
			t.Fatalf("flip %d denied inside window", i)
		}
	}
	if g.Allow(base.Add(50 * time.Millisecond)) {
		t.Fatal("4th flip inside one second admitted")
	}
	// After the window slides past, flips are admitted again.
	if !g.Allow(base.Add(time.Second + time.Millisecond)) {
		t.Fatal("flip after window denied")
	}
}

// ---- adaptive frame pacing ----

func TestPacerStepsDown60to30Once(t *testing.T) {
	var degradedTo float64
	var p Pacer
	p.Start(TargetFPSHigh, func(fps float64) { degradedTo = fps })
	if math.Abs(p.TargetFPS()-TargetFPSHigh) > 0.01 {
		t.Fatalf("start target %v", p.TargetFPS())
	}
	fast := 5 * time.Millisecond
	for i := 0; i < overrunFrames-1; i++ {
		p.observeFrame(fast)
	}
	if p.Degraded() {
		t.Fatal("degraded too early")
	}
	p.observeFrame(25 * time.Millisecond) // one slow frame resets
	for i := 0; i < overrunFrames*3; i++ {
		p.observeFrame(25 * time.Millisecond) // sustained overruns
	}
	if !p.Degraded() || math.Abs(p.TargetFPS()-TargetFPSLow) > 0.01 || degradedTo != TargetFPSLow {
		t.Fatalf("degrade: %v target %v hook %v", p.Degraded(), p.TargetFPS(), degradedTo)
	}
	// One-way: even with fast frames afterwards it stays at 30.
	for i := 0; i < 1000; i++ {
		p.observeFrame(fast)
	}
	if math.Abs(p.TargetFPS()-TargetFPSLow) > 0.01 {
		t.Fatalf("recovered unexpectedly: %v", p.TargetFPS())
	}
}

// ---- canvas state stack (page slide + fade) ----

// The scene's real nesting keeps every level's state, and a Pop always undoes its own
// Push: losing a group must not take the group around it with it.
func TestCanvasNestingStaysBalanced(t *testing.T) {
	t.Parallel()
	white := Color{255, 255, 255, 255}
	c := newSoftCanvas(32, 32)
	c.Clear(Color{0, 0, 0, 255})
	c.Push(1, 0, 1)   // page group
	c.Push(0, 0, 1)   // pane scope
	c.Push(0, 0, 0.5) // a group inside the pane
	c.FillRect(Rect{0, 0, 1, 1}, white)
	if got := c.PixelAt(1, 0); got.R < 120 || got.R > 136 {
		t.Fatalf("the innermost group lost its state: %+v", got)
	}
	c.Push(0, 0, 1) // past the depth
	c.Pop()
	c.FillRect(Rect{4, 0, 1, 1}, white)
	if got := c.PixelAt(5, 0); got.R < 120 || got.R > 136 {
		t.Fatalf("a Pop past the depth popped a real group: %+v", got)
	}
	c.Pop()
	c.Pop()
	c.FillRect(Rect{8, 0, 1, 1}, white)
	if got := c.PixelAt(9, 0); got.R != 255 {
		t.Fatalf("the page group's offset did not survive its pane: %+v", got)
	}
	c.Pop()
	c.FillRect(Rect{12, 0, 1, 1}, white)
	if got := c.PixelAt(12, 0); got.R != 255 {
		t.Fatalf("Pop did not return to the base: %+v", got)
	}
}

// Nesting past the stack is a defect the integrity scan names.
func TestInkTrackerNamesOverNesting(t *testing.T) {
	t.Parallel()
	tr := NewInkTracker(newSoftCanvas(8, 8))
	for i := 0; i < stackDepth-1; i++ {
		tr.Push(0, 0, 1)
	}
	if v := tr.Violations(); len(v) != 0 {
		t.Fatalf("the scene's real nesting was flagged: %v", v)
	}
	tr.Push(0, 0, 1)
	if v := tr.Violations(); len(v) != 1 {
		t.Fatalf("over-nesting not flagged: %v", v)
	}
}

func TestCanvasPushPopOffsetAndAlpha(t *testing.T) {
	c := newSoftCanvas(32, 32)
	c.Clear(Color{0, 0, 0, 255})
	c.Push(4, 2, 0.5)
	c.FillRect(Rect{0, 0, 4, 4}, Color{255, 255, 255, 255})
	c.Pop()
	if got := c.PixelAt(3, 1); got.R != 0 {
		t.Fatalf("unoffset pixel lit: %+v", got)
	}
	got := c.PixelAt(6, 4)
	if got.R < 120 || got.R > 136 {
		t.Fatalf("offset+alpha pixel = %+v", got)
	}
	// Pop restores the base state.
	c.FillRect(Rect{0, 0, 2, 2}, Color{255, 255, 255, 255})
	if got := c.PixelAt(0, 0); got.R != 255 {
		t.Fatalf("post-pop fill = %+v", got)
	}
}

// ---- the draw-path allocation budget (PLAN.md: 0 steady-state) ----

func TestDrawPathAllocsZero(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{48, 24, 16})
	if err != nil {
		t.Fatal(err)
	}
	c := newSoftCanvas(320, 220)
	atlas := f.Atlas(24)
	hero := f.Atlas(48)
	tw := NewTween(1)
	pulse := NewPulse(MaxPulseHz)
	var spark Sparkline
	var hist History
	decor := D()
	sprite := &Sprite{W: 2, H: 2, Pix: make([]byte, 16)}
	buf := make([]byte, 0, 64)
	tw.Set(2, 0.45)

	allocs := testing.AllocsPerRun(100, func() {
		tw.Update(0.016)
		pulse.Update(0.016)
		spark.Push(tw.Value())
		hist.Push(tw.Value() * 10)
		c.Clear(Color{10, 13, 18, 255})
		c.Push(0, 0, 0.5)
		FillRoundRect(c, Rect{X: 2, Y: 2, W: 300, H: 20}, 6, Color{35, 43, 56, 255})
		StrokeRoundRect(c, Rect{X: 2, Y: 2, W: 300, H: 20}, 6, 1, Color{55, 63, 76, 255})
		CornerBrackets(c, Rect{X: 2, Y: 2, W: 300, H: 20}, 6, 2, Color{85, 93, 106, 255})
		c.FillRect(Rect{X: 1, Y: 24, W: 300, H: 10}, Color{35, 43, 56, 255})
		c.FillGradient(Rect{X: 1, Y: 36, W: 300, H: 12}, Color{47, 168, 200, 255}, Color{10, 13, 18, 255})
		BarMeter(c, Rect{X: 2, Y: 52, W: 200, H: 8}, tw.Value()/2, Color{47, 168, 200, 255}, Color{35, 43, 56, 255}, decor.Glow)
		LED(c, 220, 52, 8, Color{47, 125, 79, 255}, pulse.Value(), decor.Core)
		DashLine(c, 2, 68, 300, 10, 8, spark.At(0)*8, Color{85, 93, 106, 255})
		SheenSweep(c, Rect{X: 2, Y: 72, W: 300, H: 20}, pulse.Value(), decor.Band, 0.05)
		ScanSweep(c, Rect{X: 2, Y: 96, W: 300, H: 12}, pulse.Value(), Color{200, 58, 58, 255}, decor.Band)
		hist.DrawArea(c, Rect{X: 2, Y: 112, W: 300, H: 30}, Color{47, 168, 200, 255}, decor.Core)
		c.BlitSprite(sprite, Rect{X: 2, Y: 150, W: 8, H: 8}, pulse.Value())
		GlowText(c, atlas, "LOAD 1", 2, 160, Color{152, 161, 172, 255}, decor.Glow, 0.4)
		c.DrawText(atlas, "LOAD 1", 2, 178, Color{152, 161, 172, 255})
		DrawSpaced(c, atlas, "SYS", 120, 178, 3, Color{152, 161, 172, 255})
		out := strconv.AppendFloat(buf[:0], tw.Value(), 'f', 2, 64)
		GlowTextBytes(c, hero, out, 2, 190, Color{221, 227, 234, 255}, decor.Glow, 0.5)
		_ = spark.Tail(0, 0.9)
		c.Pop()
	})
	if allocs != 0 {
		t.Fatalf("draw path allocates: %v per frame", allocs)
	}
}
