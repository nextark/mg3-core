package render

import "math"

// The night light (DESIGN §3): in the evening the whole frame is multiplied by the
// color of a blackbody at the night's temperature, the way Redshift and a phone's night
// light cut the blue. Kelvin gives the multiplier; Canvas.Multiply applies it last in
// the frame, over the panes and the room alike.

// Kelvin is the color of a blackbody at k kelvin as a multiplier for the frame: white
// at 6500 K (daylight, no shift) and warmer below it. Tanner Helland's fit of the
// blackbody locus, normalized so 6500 K is exactly white.
func Kelvin(k float64) Color {
	k = math.Max(1000, math.Min(k, 6500))
	r, g, b := blackbody(k)
	wr, wg, wb := blackbody(6500)
	return Color{R: unitByte(r / wr), G: unitByte(g / wg), B: unitByte(b / wb), A: 255}
}

// blackbody is the fit's raw channel values in [0,255] at k kelvin.
func blackbody(k float64) (r, g, b float64) {
	t := k / 100
	if t <= 66 {
		r = 255
		g = 99.4708025861*math.Log(t) - 161.1195681661
		if t <= 19 {
			b = 0
		} else {
			b = 138.5177312231*math.Log(t-10) - 305.0447927307
		}
	} else {
		r = 329.698727446 * math.Pow(t-60, -0.1332047592)
		g = 288.1221695283 * math.Pow(t-60, -0.0755148492)
		b = 255
	}
	return clamp255(r), clamp255(g), clamp255(b)
}

func clamp255(v float64) float64 { return math.Max(0, math.Min(255, v)) }

// unitByte maps a multiplier in [0,1] to a byte.
func unitByte(v float64) uint8 { return uint8(math.Round(255 * math.Max(0, math.Min(1, v)))) }

// Multiply implements Canvas for the software rasterizer: every pixel under r
// multiplied by m, channel by channel.
func (c *softCanvas) Multiply(r Rect, m Color) {
	st := c.st()
	r.X += st.dx
	r.Y += st.dy
	r = r.Intersect(st.clip)
	if r.Empty() {
		return
	}
	mr, mg, mb := uint32(m.R), uint32(m.G), uint32(m.B)
	for y := r.Y; y < r.Y+r.H; y++ {
		i := (y*c.w + r.X) * 4
		for x := 0; x < r.W; x++ {
			c.pix[i] = uint8((uint32(c.pix[i])*mr + 127) / 255)
			c.pix[i+1] = uint8((uint32(c.pix[i+1])*mg + 127) / 255)
			c.pix[i+2] = uint8((uint32(c.pix[i+2])*mb + 127) / 255)
			i += 4
		}
	}
}
