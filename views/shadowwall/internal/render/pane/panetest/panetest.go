// Package panetest holds the shared test harness for the shadow-wall's
// pane packages: system-font discovery, a small test theme, and one-frame
// rendering onto the memory backend for state-shape assertions. Imported
// only from tests.
package panetest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Theme is a small in-test theme: the type scale fits a 320x200 canvas.
// Validation of production sizes lives in internal/config.
func Theme() config.Theme {
	return config.Theme{
		Background: render.RGBA(10, 13, 18, 255),
		Surface:    render.RGBA(18, 24, 34, 255),
		Hairline:   render.RGBA(35, 43, 56, 255),
		OK:         render.RGBA(47, 125, 79, 255),
		Active:     render.RGBA(255, 180, 84, 255), // warm, as the theme's accent is: the rail's first card tints with it
		Warn:       render.RGBA(200, 134, 42, 255),
		Crit:       render.RGBA(200, 58, 58, 255),
		Stale:      render.RGBA(112, 121, 132, 255),
		Text:       render.RGBA(221, 227, 234, 255),
		TextDim:    render.RGBA(152, 161, 172, 255),
		Cool:       render.RGBA(111, 159, 224, 255),
		Notable:    render.RGBA(240, 180, 90, 255),
		Hero:       render.RGBA(242, 247, 255, 255),
		TypeScale:  config.TypeScale{Hero: 48, Strip: 24, Title: 20, Detail: 16, Micro: 12},
		Motion: config.Motion{
			Tween: 450 * time.Millisecond,
			Fade:  200 * time.Millisecond,
		},
	}
}

// Fonts loads two system TTFs (never vendored) at the test theme's sizes.
func Fonts(t *testing.T) (sans, mono *render.Font) {
	t.Helper()
	var paths []string
	filepath.Walk("/usr/share/fonts", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if filepath.Ext(p) == ".ttf" && len(paths) < 2 {
			paths = append(paths, p)
		}
		return nil
	})
	if len(paths) < 2 {
		t.Skip("fewer than two system TTFs available")
	}
	sizes := []int{48, 24, 20, 16, 12}
	sans, err := render.LoadFont(paths[0], sizes)
	if err != nil {
		t.Fatalf("sans font: %v", err)
	}
	mono, err = render.LoadFont(paths[1], sizes)
	if err != nil {
		t.Fatalf("mono font: %v", err)
	}
	return sans, mono
}

// Now is the fixed test instant used for freshness resolution.
func Now() time.Time { return time.Unix(1_800_000_000, 0) }

// Fresh returns a freshness record with every domain published at Now().
func Fresh() state.Freshness {
	t := Now()
	return state.Freshness{
		System:    state.DomainFreshness{LastOK: t},
		GPU:       state.DomainFreshness{LastOK: t},
		Command:   state.DomainFreshness{LastOK: t},
		ROSTER:    state.DomainFreshness{LastOK: t},
		Desk:      state.DomainFreshness{LastOK: t},
		Market:    state.DomainFreshness{LastOK: t},
		Field:     state.DomainFreshness{LastOK: t},
		Incidents: state.DomainFreshness{LastOK: t},
		Alerts:    state.DomainFreshness{LastOK: t},
		Web:       state.DomainFreshness{LastOK: t},
		Recent:    state.DomainFreshness{LastOK: t},
		Hosts:     state.DomainFreshness{LastOK: t},
		Queue:     state.DomainFreshness{LastOK: t},
		Inquiries: state.DomainFreshness{LastOK: t},
		Inbox:     state.DomainFreshness{LastOK: t},
		Events:    state.DomainFreshness{LastOK: t},
		Watch:     state.DomainFreshness{LastOK: t},
		MOTD:      state.DomainFreshness{LastOK: t},
	}
}

// Aged returns a freshness record with every domain d seconds old.
func Aged(d time.Duration) state.Freshness {
	f := Fresh()
	t := Now().Add(-d)
	f.System.LastOK, f.GPU.LastOK, f.Command.LastOK = t, t, t
	f.ROSTER.LastOK, f.Desk.LastOK, f.Field.LastOK, f.Market.LastOK = t, t, t, t
	f.Incidents.LastOK, f.Alerts.LastOK = t, t
	f.Web.LastOK, f.Recent.LastOK, f.Hosts.LastOK, f.Queue.LastOK = t, t, t, t
	f.Inquiries.LastOK, f.Inbox.LastOK, f.Events.LastOK, f.Watch.LastOK = t, t, t, t
	f.MOTD.LastOK = t
	return f
}

// View wraps a snapshot as a frame view at Now().
func View(snap *state.Snapshot) state.View {
	return state.View{Snapshot: snap, Now: Now()}
}

// FrameW and FrameH are the canvas Frame draws on.
const (
	FrameW = 640
	FrameH = 400
)

// Frame lays p out at r, runs one Update+Draw on a fresh memory canvas
// and returns the canvas RGBA bytes.
func Frame(t *testing.T, p pane.Pane, r render.Rect, view state.View, dt float64) []byte {
	t.Helper()
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: FrameW, Height: FrameH}); err != nil {
		t.Fatal(err)
	}
	p.Layout(r, Theme())
	p.Update(dt, view)
	c := mb.Canvas()
	c.Clear(Theme().Background)
	p.Draw(c)
	out := make([]byte, len(mb.RGBA()))
	copy(out, mb.RGBA())
	return out
}

// Background returns a frame-sized buffer of pure theme background (the
// "nothing drawn" reference for visibility checks).
func Background(w, h int) []byte {
	buf := make([]byte, w*h*4)
	bg := Theme().Background
	for i := 0; i < len(buf); i += 4 {
		buf[i], buf[i+1], buf[i+2], buf[i+3] = bg.R, bg.G, bg.B, bg.A
	}
	return buf
}

// Diff counts differing pixels between two RGBA buffers.
func Diff(a, b []byte) int {
	n := 0
	for i := 0; i < len(a) && i < len(b); i += 4 {
		if a[i] != b[i] || a[i+1] != b[i+1] || a[i+2] != b[i+2] {
			n++
		}
	}
	return n
}

func lum(r, g, b byte) float64 {
	return 0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)
}

// MaxLum returns the brightest pixel luminance in an RGBA buffer.
func MaxLum(rgba []byte) float64 {
	max := 0.0
	for i := 0; i < len(rgba); i += 4 {
		if l := lum(rgba[i], rgba[i+1], rgba[i+2]); l > max {
			max = l
		}
	}
	return max
}

// MaxLumIn returns the brightest pixel luminance inside a rect of a Frame: a pane's
// body under its title row, where the stale label never sits.
func MaxLumIn(rgba []byte, r render.Rect) float64 {
	max := 0.0
	for y := r.Y; y < r.Y+r.H; y++ {
		for x := r.X; x < r.X+r.W; x++ {
			i := (y*FrameW + x) * 4
			if i+2 < len(rgba) {
				if l := lum(rgba[i], rgba[i+1], rgba[i+2]); l > max {
					max = l
				}
			}
		}
	}
	return max
}

// SumLum sums pixel luminance (relative brightness of a frame).
func SumLum(rgba []byte) float64 {
	sum := 0.0
	for i := 0; i < len(rgba); i += 4 {
		sum += lum(rgba[i], rgba[i+1], rgba[i+2])
	}
	return sum
}

// RegionLum sums luminance inside a rect of a canvas with the given width.
func RegionLum(rgba []byte, width int, r render.Rect) float64 {
	sum := 0.0
	for y := r.Y; y < r.Y+r.H; y++ {
		for x := r.X; x < r.X+r.W; x++ {
			i := (y*width + x) * 4
			if i+2 < len(rgba) {
				sum += lum(rgba[i], rgba[i+1], rgba[i+2])
			}
		}
	}
	return sum
}

// HasColor reports whether any pixel matches c within tolerance (semantic
// color presence checks).
func HasColor(rgba []byte, c render.Color, tol int) bool {
	for i := 0; i < len(rgba); i += 4 {
		dr := int(rgba[i]) - int(c.R)
		dg := int(rgba[i+1]) - int(c.G)
		db := int(rgba[i+2]) - int(c.B)
		if abs(dr) <= tol && abs(dg) <= tol && abs(db) <= tol {
			return true
		}
	}
	return false
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
