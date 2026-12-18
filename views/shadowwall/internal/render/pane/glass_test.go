package pane_test

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
)

// TestGlassLayering: panes float — a shadow falls below the rect onto the ground, and
// the surface is translucent glass that lets the room's light through.
func TestGlassLayering(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	b := pane.NewBase(sans, mono)
	th := panetest.Theme()

	bg := render.NewMemoryBackend()
	if err := bg.Init(render.BackendConfig{Width: 200, Height: 200}); err != nil {
		t.Fatal(err)
	}
	bg.Canvas().Clear(th.Background)

	g := render.NewMemoryBackend()
	if err := g.Init(render.BackendConfig{Width: 200, Height: 200}); err != nil {
		t.Fatal(err)
	}
	g.Canvas().Clear(th.Background)
	b.Layout(render.Rect{X: 50, Y: 50, W: 100, H: 80}, th)
	b.DrawGlass(g.Canvas(), th.Active, true)

	outside := colorAt(g.RGBA(), 200, 100, 132) // just below the pane
	ref := colorAt(bg.RGBA(), 200, 100, 132)
	if lum(outside) >= lum(ref) {
		t.Fatalf("no shadow below the pane: %v vs bg %v", outside, ref)
	}
	inside := colorAt(g.RGBA(), 200, 100, 90)
	if inside.R == th.Surface.R && inside.G == th.Surface.G && inside.B == th.Surface.B {
		t.Fatal("glass surface is an opaque flat fill (no translucency)")
	}
	if lum(inside) <= lum(th.Background) {
		t.Fatal("glass surface does not lift off the ground")
	}
	// The light behind the pane reaches through it.
	lit := render.NewMemoryBackend()
	if err := lit.Init(render.BackendConfig{Width: 200, Height: 200}); err != nil {
		t.Fatal(err)
	}
	lit.Canvas().Clear(render.Color{R: 200, G: 120, B: 40, A: 255})
	b.DrawGlass(lit.Canvas(), th.Active, false)
	if through := colorAt(lit.RGBA(), 200, 100, 90); lum(through) <= lum(inside)+10 {
		t.Fatalf("glass blocks the light behind it: %v vs %v", through, inside)
	}
}

// The glass catches the room's light: with the light over the pane it is brighter than
// at rest, and with the light far away it is at rest.
func TestGlassCatchesTheRoomLight(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	th := panetest.Theme()
	b := pane.NewBase(sans, mono)
	r := render.Rect{X: 50, Y: 50, W: 100, H: 80}
	b.Layout(r, th)
	draw := func() float64 {
		g := render.NewMemoryBackend()
		if err := g.Init(render.BackendConfig{Width: 200, Height: 200}); err != nil {
			t.Fatal(err)
		}
		g.Canvas().Clear(th.Background)
		b.DrawGlass(g.Canvas(), th.Active, false)
		// Inside the glass, clear of the corners' notches where the room shows.
		sum := 0.0
		for y := r.Y + 20; y < r.Y+r.H-20; y++ {
			for x := r.X + 20; x < r.X+r.W-20; x++ {
				sum += lum(colorAt(g.RGBA(), 200, x, y))
			}
		}
		return sum / float64((r.W-40)*(r.H-40))
	}
	still := draw()
	b.RoomLight(float64(r.X)+float64(r.W)/2, 120, true)
	lit := draw()
	if lit <= still+1.5 {
		t.Fatalf("the light over the pane does not show: still %.1f, lit %.1f", still, lit)
	}
	b.RoomLight(-4000, 120, true)
	if far := draw(); far != still {
		t.Fatalf("a light far away changed the glass: still %.1f, far %.1f", still, far)
	}
}

func colorAt(pix []byte, w, x, y int) render.Color {
	i := (y*w + x) * 4
	return render.Color{R: pix[i], G: pix[i+1], B: pix[i+2], A: pix[i+3]}
}

func lum(c render.Color) float64 {
	return 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
}
