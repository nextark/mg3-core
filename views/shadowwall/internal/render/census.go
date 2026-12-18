package render

import "math"

// FrameCensus is the measurable composition census behind the DESIGN §0
// density floors. Everything is derived from pixels (frame vs an
// atmosphere-only reference) — the wall is designed without eyes, so the
// numbers ARE the eye-check.
type FrameCensus struct {
	W, H, TotalPx int
	ContentPx     int         // non-atmosphere pixels (fills, text, glass)
	TextPx        int         // bright content (glyph pixels)
	ContentFill   float64     // ContentPx / TotalPx          (floor: ≥ 0.50)
	TextFill      float64     // TextPx / TotalPx
	GlyphBands    map[int]int // text-line band height px → count
	Sizes         int         // distinct band heights (floor: ≥ 4/page)
	MaxBand       int         // tallest glyph stem = hero glyph height (floor: ≥ 130)
	EdgeGraphics  int         // tall thin runs excluded from the glyph census
	LargestEmptyW int         // biggest content-free gap      (floor: ≤ 220)
	LargestEmptyH int         //                             (floor: ≤ 180)
	LargestEmptyX int         // gap origin (diagnostics)
	LargestEmptyY int
	MeanLum       float64
	MaxLum        float64       // brightest pixel               (floor: ≥ 220 w/ halo)
	HaloSpread    int           // px of glow beyond glyph edges (floor: ≥ 8)
	GrayPx        int           // grayscale content pixels
	CoolPx        int           // cool identity tint (hue 150–300°, chroma ≥ 60)
	SilverPx      int           // cool-silver identity tint (hue 150–300°, chroma 24–60)
	WarmPx        int           // warm-amber identity + flame amber (hue 15–60°)
	RedPx         int           // crit red family (hue <15° / >340°)
	OtherHuePx    int           // anything outside the palette (floor: 0)
	Regions       [8][8]float64 // mean luminance per 1/64th of the canvas
	MinRegionLum  float64
	Rows          map[string]int     // pane id → text line bands (floor: ≥ 6)
	Fill          map[string]float64 // pane id → content fill ratio
}

// maxGlyphRun bounds a glyph stem: taller thin runs are edge graphics
// (accent bars, borders), never glyphs.
const maxGlyphRun = 250

// Pixel-classification thresholds (documented so the census is auditable).
const (
	textLumMin = 85.0 // glyph pixels read bright over dark glass
	glowLumMin = 22.0 // halo/wash pixels above the atmosphere
	contentEps = 3    // channel delta vs reference to count as content
	emptyBlock = 8    // px block for the empty-gap search
)

// Census classifies one rendered frame against its atmosphere-only
// reference. panes maps pane id → rect for per-pane row/fill stats.
func Census(frame, reference []byte, w, h int, panes map[string]Rect) FrameCensus {
	out := FrameCensus{
		W: w, H: h, TotalPx: w * h,
		GlyphBands: map[int]int{},
		Rows:       map[string]int{},
		Fill:       map[string]float64{},
	}
	lum := func(i int) float64 {
		return 0.2126*float64(frame[i]) + 0.7152*float64(frame[i+1]) + 0.0722*float64(frame[i+2])
	}
	isContent := func(x, y int) bool {
		i := (y*w + x) * 4
		for c := 0; c < 3; c++ {
			d := int(frame[i+c]) - int(reference[i+c])
			if d < 0 {
				d = -d
			}
			if d > contentEps {
				return true
			}
		}
		return false
	}

	// Pass 1: classification masks + region luminance.
	textRow := make([]int, h) // text px per canvas row (band projection)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 4
			l := lum(i)
			out.Regions[y*8/h][x*8/w] += l
			if l > out.MaxLum {
				out.MaxLum = l
			}
			out.MeanLum += l
			if !isContent(x, y) {
				continue
			}
			out.ContentPx++
			// Hue census (DESIGN §0 "Surface composition"): grayscale
			// surface tints are exempt; the allowed content hues are the
			// three identity tints (SYS cool, card-a warm-amber, card-b
			// cool-silver), flame amber and crit red — nothing else.
			mx, mn := frame[i], frame[i+1]
			if frame[i+2] > mx {
				mx = frame[i+2]
			}
			if frame[i+2] < mn {
				mn = frame[i+2]
			}
			chroma := int(mx) - int(mn)
			if chroma < 24 {
				out.GrayPx++
			} else {
				hue := hueDeg(float64(frame[i]), float64(frame[i+1]), float64(frame[i+2]))
				switch {
				case hue >= 15 && hue <= 60:
					out.WarmPx++ // card-a identity + flame amber
				case hue < 15 || hue >= 340:
					out.RedPx++ // crit red
				case hue >= 150 && hue <= 300 && chroma < 60:
					out.SilverPx++ // card-b identity (cool silver)
				case hue >= 150 && hue <= 300:
					out.CoolPx++ // SYS identity (cool blue-gray)
				default:
					out.OtherHuePx++
				}
			}
			if l >= textLumMin {
				out.TextPx++
				textRow[y]++
			}
		}
	}
	out.MeanLum /= float64(out.TotalPx)
	out.ContentFill = float64(out.ContentPx) / float64(out.TotalPx)
	out.TextFill = float64(out.TextPx) / float64(out.TotalPx)
	minR := math.MaxFloat64
	for gy := 0; gy < 8; gy++ {
		for gx := 0; gx < 8; gx++ {
			v := out.Regions[gy][gx] / float64((w/8)*(h/8))
			out.Regions[gy][gx] = v
			if v < minR {
				minR = v
			}
		}
	}
	out.MinRegionLum = minR

	// Refined text mask: bright content that is NOT a solid fill (bars,
	// towers and washes are graphics; thin strokes are glyphs).
	text := make([]bool, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 4
			if lum(i) < textLumMin || !isContent(x, y) {
				continue
			}
			solid := 0
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					xx, yy := x+dx, y+dy
					if xx >= 0 && yy >= 0 && xx < w && yy < h &&
						isContent(xx, yy) && lum((yy*w+xx)*4) >= textLumMin {
						solid++
					}
				}
			}
			text[y*w+x] = solid < 8 // strokes have gaps; solid fills do not
		}
	}

	// Glyph sizes: vertical ink runs of the refined mask (a glyph's stem
	// runs its full height; thin strokes cannot bridge across lines, so
	// the run-length histogram is an honest glyph-height census). Runs
	// taller than any possible glyph (edge columns of tall thin graphics
	// such as accent bars) are classified as edge graphics, not glyphs.
	out.GlyphBands = map[int]int{}
	for x := 0; x < w; x++ {
		run := 0
		for y := 0; y <= h; y++ {
			if y < h && text[y*w+x] {
				run++
				continue
			}
			if run >= 3 {
				if run <= maxGlyphRun {
					out.GlyphBands[run]++
					if run > out.MaxBand {
						out.MaxBand = run
					}
				} else {
					out.EdgeGraphics++
				}
			}
			run = 0
		}
	}
	out.Sizes = len(out.GlyphBands)

	// Per-pane rows + fill. Rows = text line bands of the refined mask.
	for id, r := range panes {
		if r.Empty() {
			continue
		}
		fill := 0
		sub := make([]int, h)
		for y := r.Y; y < r.Y+r.H && y < h; y++ {
			for x := r.X; x < r.X+r.W && x < w; x++ {
				if isContent(x, y) {
					fill++
				}
				if text[y*w+x] {
					sub[y]++
				}
			}
		}
		// Row bands need real text density (thin graphics edges don't
		// count as a row).
		need := r.W / 80
		if need < 6 {
			need = 6
		}
		for y := r.Y; y < r.Y+r.H && y < h; y++ {
			if sub[y] < need {
				sub[y] = 0
			}
		}
		bands, _, _ := bandStats(sub, r.Y, r.Y+r.H)
		for _, n := range bands {
			out.Rows[id] += n
		}
		out.Fill[id] = float64(fill) / float64(r.W*r.H)
	}

	// Largest empty gap: maximal all-empty rectangle over 8 px blocks.
	out.LargestEmptyW, out.LargestEmptyH, out.LargestEmptyX, out.LargestEmptyY = largestEmpty(isContent, w, h)

	// Halo spread: furthest contiguous glow reach past a glyph edge.
	out.HaloSpread = haloSpread(frame, isContent, lum, w, h)
	_ = textRow
	return out
}

// hueDeg is the hue angle of an RGB color in degrees [0,360).
func hueDeg(r, g, b float64) float64 {
	mx, mn := r, r
	if g > mx {
		mx = g
	}
	if b > mx {
		mx = b
	}
	if g < mn {
		mn = g
	}
	if b < mn {
		mn = b
	}
	d := mx - mn
	if d == 0 {
		return 0
	}
	var h float64
	switch mx {
	case r:
		h = 60 * ((g - b) / d)
	case g:
		h = 60 * ((b-r)/d + 2)
	default:
		h = 60 * ((r-g)/d + 4)
	}
	if h < 0 {
		h += 360
	}
	return h
}

// bandStats projects text rows into line bands. Returns height→count,
// distinct-size count, and the tallest band.
func bandStats(rows []int, y0, y1 int) (map[int]int, int, int) {
	bands := map[int]int{}
	if y1 > len(rows) {
		y1 = len(rows)
	}
	maxB, run, gap := 0, 0, 0
	for y := y0; y < y1; y++ {
		if rows[y] > 0 {
			if gap > 0 && run > 0 {
				// tolerated intra-band gap of 0 (bands split on empty rows)
			}
			run++
			gap = 0
		} else if run > 0 {
			if run >= 3 { // ignore specks
				bands[run]++
				if run > maxB {
					maxB = run
				}
			}
			run = 0
		}
	}
	if run >= 3 {
		bands[run]++
		if run > maxB {
			maxB = run
		}
	}
	return bands, len(bands), maxB
}

// largestEmpty finds the biggest content-free axis-aligned gap (block
// histogram method, 8 px blocks) and its top-left corner.
func largestEmpty(isContent func(x, y int) bool, w, h int) (int, int, int, int) {
	bw, bh := w/emptyBlock, h/emptyBlock
	heights := make([]int, bw)
	bestW, bestH, bestX, bestY := 0, 0, 0, 0
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			empty := true
			for y := by * emptyBlock; y < (by+1)*emptyBlock && empty; y++ {
				for x := bx * emptyBlock; x < (bx+1)*emptyBlock; x++ {
					if isContent(x, y) {
						empty = false
						break
					}
				}
			}
			if empty {
				heights[bx]++
			} else {
				heights[bx] = 0
			}
		}
		// Maximal rectangle in histogram heights[].
		stack := make([]int, 0, bw)
		for bx := 0; bx <= bw; bx++ {
			cur := 0
			if bx < bw {
				cur = heights[bx]
			}
			for len(stack) > 0 && heights[stack[len(stack)-1]] > cur {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				wid := bx
				if len(stack) > 0 {
					wid = bx - stack[len(stack)-1] - 1
				}
				rw, rh := wid*emptyBlock, heights[top]*emptyBlock
				if rw*rh > bestW*bestH {
					bestW, bestH = rw, rh
					bestX = (len(stack)) * emptyBlock
					bestY = (by - heights[top] + 1) * emptyBlock
				}
			}
			stack = append(stack, bx)
		}
	}
	return bestW, bestH, bestX, bestY
}

// haloSpread measures the furthest horizontal reach of contiguous glow
// pixels (content, sub-text luminance) past a glyph edge.
func haloSpread(frame []byte, isContent func(x, y int) bool,
	lum func(i int) float64, w, h int) int {
	best := 0
	for y := 0; y < h; y += 4 {
		x := 0
		for x < w {
			i := (y*w + x) * 4
			if isContent(x, y) && lum(i) >= textLumMin {
				// walk right past the glyph into glow
				d := 0
				for xx := x + 1; xx < w && xx <= x+24; xx++ {
					j := (y*w + xx) * 4
					l := lum(j)
					if l >= textLumMin {
						d = 0 // still glyph
						continue
					}
					if isContent(xx, y) && l >= glowLumMin {
						d++
					} else {
						break
					}
				}
				if d > best {
					best = d
				}
			}
			x++
		}
	}
	return best
}
