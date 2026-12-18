package render

import "testing"

// The night light's tint is white by day and warmer the lower the temperature: red
// stays, green and blue fall, blue faster.
func TestKelvinIsWhiteByDayAndWarmAtNight(t *testing.T) {
	t.Parallel()
	if day := Kelvin(6500); day != (Color{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatalf("6500 K = %+v, want white", day)
	}
	night := Kelvin(3600)
	if night.R != 255 || night.G > 215 || night.G < 170 || night.B > 165 || night.B < 110 || night.B >= night.G {
		t.Fatalf("3600 K = %+v, want red kept, green down, blue further down", night)
	}
	colder := Kelvin(4500)
	if colder.G <= night.G || colder.B <= night.B {
		t.Fatalf("4500 K %+v should sit between 3600 K %+v and white", colder, night)
	}
	if hot := Kelvin(9000); hot != Kelvin(6500) {
		t.Fatalf("above daylight the tint stays white, got %+v", hot)
	}
}

// Multiply scales what is already drawn, channel by channel, and respects the clip.
func TestMultiplyScalesTheFrameUnderTheClip(t *testing.T) {
	t.Parallel()
	c := newSoftCanvas(8, 4)
	c.Clear(Color{R: 200, G: 100, B: 50, A: 255})
	c.Push(0, 0, 1)
	c.Clip(Rect{X: 0, Y: 0, W: 4, H: 4})
	c.Multiply(Rect{X: 0, Y: 0, W: 8, H: 4}, Color{R: 255, G: 128, B: 0, A: 255})
	c.Pop()
	if got := c.PixelAt(1, 1); got != (Color{R: 200, G: 50, B: 0, A: 255}) {
		t.Fatalf("inside the clip = %+v, want (200, 50, 0)", got)
	}
	if got := c.PixelAt(6, 1); got != (Color{R: 200, G: 100, B: 50, A: 255}) {
		t.Fatalf("outside the clip = %+v, want untouched", got)
	}
}
