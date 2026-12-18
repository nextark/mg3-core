package render

// DecodeScramble resolves changed values through a short deterministic
// glyph scramble (~400 ms, DESIGN §0 cinematic motion): the tail of the
// value cycles pseudo-random glyphs until it decodes left-to-right.
// Restrained by construction — heroes and key values only. Deterministic:
// the seed derives from the value itself, so 30 fps and 60 fps runs of the
// same change produce identical frames at the same time.
type DecodeScramble struct {
	last [48]byte
	n    int
	t    float64
	seed uint32
}

// decodeDurS is the resolve duration (brief: ~400 ms).
const decodeDurS = 0.4

var decodeGlyphs = [...]byte{'0', '1', '2', '3', '4', '5', '6', '7', '8', '9',
	'A', 'B', 'C', 'D', 'E', 'F', '%', '/', '#', '*', '+', '-'}

// Draw writes val through the scramble state (zero-alloc: one fixed
// scratch) and returns the advance. dt drives the resolve clock.
func (d *DecodeScramble) Draw(c Canvas, atlas *Atlas, val []byte, x, y int, col Color, dt float64) int {
	if atlas == nil {
		return 0
	}
	if d.n != len(val) || !bytesEqual(d.last[:d.n], val) {
		d.n = copy(d.last[:], val)
		d.t = 0
		d.seed = 2166136261
		for _, b := range val {
			d.seed = (d.seed ^ uint32(b)) * 16777619
		}
	}
	d.t += dt
	resolved := 0
	if d.t >= decodeDurS {
		resolved = len(val)
	} else {
		// Round, don't truncate: exact-boundary float truncation made the
		// decode rate-dependent (ulp drift flipped a whole glyph).
		resolved = int(float64(len(val))*(d.t/decodeDurS) + 0.5)
	}
	var buf [48]byte
	n := copy(buf[:], val)
	for i := resolved; i < n; i++ {
		// Pure function of (seed, position): identical at any frame rate.
		h := d.seed*1664525 + uint32(i)*1013904223
		h ^= h >> 15
		h *= 2246822519
		h ^= h >> 13
		buf[i] = decodeGlyphs[int(h)%len(decodeGlyphs)]
	}
	return c.DrawTextBytes(atlas, buf[:n], x, y, col)
}

// Resolved reports whether the decode has finished (tests).
func (d *DecodeScramble) Resolved() bool { return d.t >= decodeDurS }

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
