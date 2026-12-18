package render

import (
	"bytes"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"
)

func TestParseHex(t *testing.T) {
	cases := []struct {
		in   string
		want Color
		bad  bool
	}{
		{"#ff8000", Color{0xff, 0x80, 0x00, 0xff}, false},
		{"ff8000", Color{0xff, 0x80, 0x00, 0xff}, false},
		{"#11223344", Color{0x11, 0x22, 0x33, 0x44}, false},
		{"#1234", Color{}, true},
		{"#zz8800", Color{}, true},
		{"", Color{}, true},
	}
	for _, tc := range cases {
		got, err := ParseHex(tc.in)
		if tc.bad != (err != nil) {
			t.Errorf("ParseHex(%q) err = %v, want bad=%v", tc.in, err, tc.bad)
		}
		if !tc.bad && got != tc.want {
			t.Errorf("ParseHex(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestScaleLumDimsToFactor(t *testing.T) {
	c := Color{0x70, 0x79, 0x84, 0xff}
	got := ScaleLum(c, 0.45)
	for i, ch := range []uint8{got.R, got.G, got.B} {
		want := uint8(float64([]uint8{c.R, c.G, c.B}[i]) * 0.45)
		if ch != want {
			t.Fatalf("channel %d = %d, want %d", i, ch, want)
		}
	}
	if got.A != 0xff {
		t.Fatalf("alpha changed: %d", got.A)
	}
	if ScaleLum(c, 1) != c {
		t.Fatal("factor 1 must be identity")
	}
}

func TestRectIntersect(t *testing.T) {
	a := Rect{0, 0, 10, 10}
	b := Rect{5, 5, 10, 10}
	if got := a.Intersect(b); got != (Rect{5, 5, 5, 5}) {
		t.Fatalf("intersect = %+v", got)
	}
	if got := a.Intersect(Rect{20, 20, 5, 5}); !got.Empty() {
		t.Fatalf("disjoint intersect = %+v", got)
	}
}

func TestSoftCanvasBlendAndClip(t *testing.T) {
	c := newSoftCanvas(8, 8)
	c.Clear(Color{0, 0, 0, 255})
	c.FillRect(Rect{-2, -2, 4, 4}, Color{255, 0, 0, 255}) // clipped
	if p := c.PixelAt(1, 1); p != (Color{255, 0, 0, 255}) {
		t.Fatalf("clipped fill = %+v", p)
	}
	if p := c.PixelAt(2, 2); p != (Color{0, 0, 0, 255}) {
		t.Fatalf("outside fill = %+v", p)
	}
	// 50% white over black → mid gray.
	c.FillRect(Rect{4, 4, 2, 2}, Color{255, 255, 255, 128})
	if p := c.PixelAt(5, 5); p.R < 120 || p.R > 136 {
		t.Fatalf("50%% blend = %+v", p)
	}
}

func TestFillGradientEndpoints(t *testing.T) {
	c := newSoftCanvas(4, 8)
	c.FillGradient(Rect{0, 0, 4, 8}, Color{255, 0, 0, 255}, Color{0, 0, 255, 255})
	top := c.PixelAt(0, 0)
	bot := c.PixelAt(0, 7)
	if top.R < 250 || top.B > 5 {
		t.Fatalf("top = %+v", top)
	}
	if bot.B < 250 || bot.R > 5 {
		t.Fatalf("bottom = %+v", bot)
	}
}

func TestBlitSpriteAlpha(t *testing.T) {
	s := &Sprite{W: 1, H: 1, Pix: []byte{255, 255, 255, 255}}
	c := newSoftCanvas(2, 2)
	c.Clear(Color{0, 0, 0, 255})
	c.BlitSprite(s, Rect{0, 0, 2, 2}, 0.5)
	if p := c.PixelAt(1, 1); p.R < 120 || p.R > 136 {
		t.Fatalf("half-alpha blit = %+v", p)
	}
}

func TestTweenIsDtBasedEaseOut(t *testing.T) {
	tw := NewTween(0)
	tw.Set(1, 0.45)
	tw.Update(0.225)
	want := EaseOutCubic(0.5)
	if math.Abs(tw.Value()-want) > 1e-9 {
		t.Fatalf("mid tween = %v, want %v", tw.Value(), want)
	}
	if tw.Value() <= 0.5 {
		t.Fatalf("ease-out must pass the midpoint early, got %v", tw.Value())
	}
	// Frame-rate independence: 10 x 30 ms equals 20 x 15 ms.
	a, b := NewTween(0), NewTween(0)
	a.Set(1, 0.3)
	b.Set(1, 0.3)
	for i := 0; i < 10; i++ {
		a.Update(0.03)
	}
	for i := 0; i < 20; i++ {
		b.Update(0.015)
	}
	if math.Abs(a.Value()-b.Value()) > 1e-9 {
		t.Fatalf("dt-independence broken: %v vs %v", a.Value(), b.Value())
	}
	tw.Update(1)
	if !tw.Done() || tw.Value() != 1 {
		t.Fatalf("tween not finished: %+v", tw)
	}
}

func TestMemoryBackendPNGRoundTrip(t *testing.T) {
	m := NewMemoryBackend()
	if err := m.Init(BackendConfig{Width: 4, Height: 4}); err != nil {
		t.Fatal(err)
	}
	m.Canvas().Clear(Color{10, 20, 30, 255})
	m.Canvas().FillRect(Rect{0, 0, 2, 2}, Color{200, 100, 50, 255})
	var buf bytes.Buffer
	if err := m.WritePNG(&buf); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	r, g, b, _ := img.At(1, 1).RGBA()
	if uint8(r>>8) != 200 || uint8(g>>8) != 100 || uint8(b>>8) != 50 {
		t.Fatalf("png pixel = %d %d %d", r>>8, g>>8, b>>8)
	}
}

func TestPackPixelsFormats(t *testing.T) {
	src := []byte{
		255, 0, 0, 255, // red
		0, 255, 0, 255, // green
	}
	// XRGB8888: R at 16, G at 8, B at 0.
	xrgb := fbVarInfo{BitsPerPixel: 32,
		Red: fbBitfield{Offset: 16, Length: 8}, Green: fbBitfield{Offset: 8, Length: 8}, Blue: fbBitfield{Offset: 0, Length: 8}}
	dst := make([]byte, 16)
	packPixels(dst, 8, src, 2, 1, xrgb)
	if v := uint32(dst[0]) | uint32(dst[1])<<8 | uint32(dst[2])<<16 | uint32(dst[3])<<24; v != 0x00ff0000 {
		t.Fatalf("xrgb red = %#08x", v)
	}
	if v := uint32(dst[4]) | uint32(dst[5])<<8 | uint32(dst[6])<<16 | uint32(dst[7])<<24; v != 0x0000ff00 {
		t.Fatalf("xrgb green = %#08x", v)
	}
	// RGB565: R 5 @11, G 6 @5, B 5 @0.
	rgb565 := fbVarInfo{BitsPerPixel: 16,
		Red: fbBitfield{Offset: 11, Length: 5}, Green: fbBitfield{Offset: 5, Length: 6}, Blue: fbBitfield{Offset: 0, Length: 5}}
	dst2 := make([]byte, 8)
	packPixels(dst2, 4, src, 2, 1, rgb565)
	if v := uint32(dst2[0]) | uint32(dst2[1])<<8; v != 0xf800 {
		t.Fatalf("565 red = %#04x", v)
	}
	if v := uint32(dst2[2]) | uint32(dst2[3])<<8; v != 0x07e0 {
		t.Fatalf("565 green = %#04x", v)
	}
}

// The fbdev structs must match linux/fb.h exactly or the ioctls lie.
// Size alone is not enough (a u32/u16 swap keeps the size): assert the
// offsets of every field the blit path reads.
func TestFBStructLayouts(t *testing.T) {
	if got := unsafe.Sizeof(fbVarInfo{}); got != 160 {
		t.Fatalf("fbVarInfo size = %d, want 160", got)
	}
	if got := unsafe.Sizeof(fbFixInfo{}); got != 80 {
		t.Fatalf("fbFixInfo size = %d, want 80", got)
	}
	for _, c := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"fbVarInfo.BitsPerPixel", unsafe.Offsetof(fbVarInfo{}.BitsPerPixel), 24},
		{"fbVarInfo.Red", unsafe.Offsetof(fbVarInfo{}.Red), 32},
		{"fbVarInfo.Green", unsafe.Offsetof(fbVarInfo{}.Green), 44},
		{"fbVarInfo.Blue", unsafe.Offsetof(fbVarInfo{}.Blue), 56},
		{"fbFixInfo.SmemLen", unsafe.Offsetof(fbFixInfo{}.SmemLen), 24},
		{"fbFixInfo.LineLength", unsafe.Offsetof(fbFixInfo{}.LineLength), 48},
	} {
		if c.got != c.want {
			t.Errorf("%s offset = %d, want %d", c.name, c.got, c.want)
		}
	}
}

func TestDrawTextPaintsGlyphs(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{24})
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	atlas := f.Atlas(24)
	if atlas == nil || len(atlas.Glyphs) < 90 {
		t.Fatalf("atlas has %d glyphs", len(atlas.Glyphs))
	}
	c := newSoftCanvas(64, 32)
	c.Clear(Color{0, 0, 0, 255})
	if adv := c.DrawText(atlas, "Hi", 2, 2, Color{255, 255, 255, 255}); adv <= 0 {
		t.Fatalf("advance = %d", adv)
	}
	painted := 0
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			if c.PixelAt(x, y).R > 0 {
				painted++
			}
		}
	}
	if painted == 0 {
		t.Fatal("text painted nothing")
	}
	if m := atlas.Measure("Hi"); m <= 0 {
		t.Fatalf("Measure = %d", m)
	}
}

// findAnyFont locates a system TTF at test time (never vendored); tests
// skip cleanly where no fonts exist.
func findAnyFont(t *testing.T) string {
	t.Helper()
	var found string
	filepath.Walk("/usr/share/fonts", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || found != "" {
			return nil
		}
		if filepath.Ext(p) == ".ttf" {
			found = p
		}
		return nil
	})
	if found == "" {
		t.Skip("no system TTF available")
	}
	return found
}

func TestPacerUnpacedDoesNotSleep(t *testing.T) {
	start := time.Now()
	var p Pacer
	p.Start(0, nil)
	for i := 0; i < 1000; i++ {
		p.Wait()
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("unpaced pacer slept")
	}
}
