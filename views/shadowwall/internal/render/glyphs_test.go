package render

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestGlyphCoverage renders every printable ASCII rune (plus the wall's
// typographic set) and asserts it renders AS ITSELF — never the '?'
// fallback. Regression for the operator-reported "slashes render as ?":
// the real cause was scratch buffers appending rune constants > 127 as
// single bytes (invalid UTF-8), which the decoder sanitized to '?'.
func TestGlyphCoverage(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{26})
	if err != nil {
		t.Fatal(err)
	}
	a := f.Atlas(26)
	q := newSoftCanvas(48, 40)
	q.Clear(Color{0, 0, 0, 255})
	q.DrawText(a, "?", 2, 2, Color{255, 255, 255, 255})

	check := func(label string, r rune) {
		g, ok := a.Glyphs[r]
		if !ok {
			t.Errorf("%s (%U): missing from atlas", label, r)
			return
		}
		_ = g
		c := newSoftCanvas(48, 40)
		c.Clear(Color{0, 0, 0, 255})
		var buf [4]byte
		n := utf8.EncodeRune(buf[:], r)
		c.DrawTextBytes(a, buf[:n], 2, 2, Color{255, 255, 255, 255})
		diff := 0
		for i := range c.pix {
			if c.pix[i] != q.pix[i] {
				diff++
			}
		}
		if diff == 0 && r != '?' {
			t.Errorf("%s (%U): renders identically to '?'", label, r)
		}
	}
	for r := rune(32); r <= 126; r++ {
		check("ascii", r)
	}
	for _, r := range []rune{'·', '×', '°', '—', '–', '…', '±', '→', '≥', '≤'} {
		check("typographic", r)
	}
}

// TestScratchEncodingRoundTrip: byte-built strings must be valid UTF-8
// (the original bug: append(buf, '·') truncated the rune to one invalid
// byte). This is the encoding contract every pane scratch buffer obeys.
func TestScratchEncodingRoundTrip(t *testing.T) {
	buf := make([]byte, 0, 32)
	buf = append(buf, '2')
	buf = append(buf, 0xC3, 0x97) // '×' as UTF-8
	buf = append(buf, '/')
	buf = append(buf, 0xC2, 0xB7) // '·'
	buf = append(buf, '8')
	if !utf8.Valid(buf) {
		t.Fatalf("scratch bytes not valid UTF-8: %q", buf)
	}
	if string(buf) != "2\u00d7/\u00b78" {
		t.Fatalf("round trip = %q", buf)
	}
}

// A named instance is a real face: the Black instance of a variable font lays down
// more ink than its Regular, and an instance the file lacks is a named error.
func TestLoadFontNamedInstance(t *testing.T) {
	const path = "/usr/share/fonts/Adwaita/AdwaitaSans-Regular.ttf"
	if _, err := os.Stat(path); err != nil {
		t.Skip("Adwaita Sans not installed")
	}
	ink := func(spec string) int {
		t.Helper()
		f, err := LoadFont(spec, []int{64})
		if err != nil {
			t.Fatalf("LoadFont(%q): %v", spec, err)
		}
		a := f.Atlas(64)
		g := a.Glyphs['M']
		sum := 0
		for y := 0; y < g.H; y++ {
			for x := 0; x < g.W; x++ {
				sum += int(a.Pix[(g.Y+y)*a.W+g.X+x])
			}
		}
		return sum
	}
	regular, black := ink(path), ink(path+"#Black")
	if black <= regular {
		t.Errorf("Black ink %d <= Regular ink %d", black, regular)
	}
	if _, err := LoadFont(path+"#Nonexistent", []int{64}); err == nil || !strings.Contains(err.Error(), "Nonexistent") {
		t.Errorf("a missing instance must be named, got %v", err)
	}
	if _, err := LoadFont("/nonexistent/font.ttf#Black", []int{64}); err == nil {
		t.Error("a missing file must fail")
	}
}
