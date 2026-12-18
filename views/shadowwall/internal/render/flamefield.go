package render

import "math"

// The living flame behind the glass (DESIGN §0, the life: "actual living flame,
// breathing, moving, behind smoked glass"). A procedural fire field: value noise summed
// over five octaves, warped by two more such fields so the tongues curl, scrolling up
// slowly, thinning with height, so what stands at the foot of the wall is a body of the
// deep light and what reaches up are tongues of the bright one. The GPU evaluates it per
// pixel in the shader (quadFS, mode glModeFlame); the software canvas samples it on a
// coarse grid and fills between the samples. The two are the same formulas; only the
// floating point differs in the details.

// Field scales and speeds: cells across a unit of the rect's height, and the scroll in
// cells per second. The main field rises slowly; the warps drift slower still.
const (
	flameCellsX   = 3.0
	flameCellsY   = 3.4
	flameRise     = 0.18
	flameWarpCell = 2.0
	flameWarpRise = 0.07
	flameWarpAmt  = 1.8
	flameGain     = 1.4  // the noise's weight against the height falloff
	flameFall     = 1.25 // how fast the flame thins with height
	flameEdgeLo   = 0.25 // the body's soft edge: below, dark between the tongues
	flameEdgeHi   = 0.75 // above, the core at full
)

// flameHash is a stable hash of a lattice point in [0,1): the same construction as the
// shader's (no sin, so a mediump GPU draws the same lattice).
func flameHash(x, y float64) float64 {
	px, py, pz := frac(x*0.1031), frac(y*0.1031), frac(x*0.1031)
	d := px*(py+33.33) + py*(pz+33.33) + pz*(px+33.33)
	px, py, pz = px+d, py+d, pz+d
	return frac((px + py) * pz)
}

func frac(v float64) float64 { return v - math.Floor(v) }

// flameNoise is smooth value noise on the unit lattice.
func flameNoise(x, y float64) float64 {
	ix, iy := math.Floor(x), math.Floor(y)
	fx, fy := x-ix, y-iy
	fx = fx * fx * (3 - 2*fx)
	fy = fy * fy * (3 - 2*fy)
	a := flameHash(ix, iy)
	b := flameHash(ix+1, iy)
	c := flameHash(ix, iy+1)
	d := flameHash(ix+1, iy+1)
	return (a+(b-a)*fx)*(1-fy) + (c+(d-c)*fx)*fy
}

// flameFBM sums five octaves of the noise.
func flameFBM(x, y float64) float64 {
	v, amp := 0.0, 0.5
	for i := 0; i < 5; i++ {
		v += amp * flameNoise(x, y)
		x, y = x*2.03+1.7, y*2.03+9.2
		amp *= 0.5
	}
	return v
}

// The variation (the operator: a little gradient, a shimmer going across all of it that
// moves): a slow, very large field of shade over the room mixes each of the palette's
// pairs, and a soft band crosses the room every shimmerPeriod seconds, lifting the
// shade and the brightness a little as it passes.
const (
	shadeCell     = 0.9   // cells of shade across a unit of the rect's height
	shadeDriftX   = 0.013 // the shade field's drift, cells per second
	shadeDriftY   = 0.02
	shimmerWave   = 3.5  // radians of the band per unit of width: about one band across
	shimmerLean   = 0.35 // the band leans: y's share of its phase
	shimmerPeriod = 19.0 // seconds for the band to cross
	shimmerShade  = 0.3  // the band's lift of the shade
	shimmerGlow   = 0.2  // the band's lift of the brightness (±half)
)

// FlamePalette is the flame's four lights: the body's deep tone and a second one, the
// tongues' bright tone and a second one; the shade field mixes each pair across the
// room, so the fire varies without a hue the palette does not hold.
type FlamePalette struct {
	Body, Body2, Tip, Tip2 Color
}

// FlameAt is the flame at (u, v) in [0,1]² of a rect of the given aspect (width over
// height), at clock t: f is 0 outside the flame and 1 at its core, shade in [0,1] mixes
// the palette's pairs, glow in [0,1] is the shimmer band's brightness. v runs down the
// rect, so the foot is v = 1.
func FlameAt(u, v, aspect, t float64) (f, shade, glow float64) {
	x, y := u*aspect, 1-v
	qx := flameFBM(x*flameWarpCell, y*flameWarpCell-t*flameWarpRise)
	qy := flameFBM(x*flameWarpCell+5.2, y*flameWarpCell-t*flameWarpRise*0.86)
	n := flameFBM(x*flameCellsX+flameWarpAmt*qx, y*flameCellsY+flameWarpAmt*qy-t*flameRise)
	f = smoothstep(flameEdgeLo, flameEdgeHi, n*flameGain-y*flameFall)
	g := flameFBM(x*shadeCell+t*shadeDriftX, y*shadeCell-t*shadeDriftY)
	glow = 0.5 + 0.5*math.Cos((x-y*shimmerLean)*shimmerWave-t*2*math.Pi/shimmerPeriod)
	shade = smoothstep(0, 1, 0.35+0.9*(g-0.5)+shimmerShade*glow)
	return f, shade, glow
}

// flameColor is the flame's light at one point: the body and the tongue each mixed by
// the shade, the tongue over the body by the core, lifted by the shimmer.
func flameColor(p FlamePalette, f, shade, glow, strength float64) (r, g, b float64) {
	m := math.Pow(f, 1.5)
	k := f * strength * (1 - shimmerGlow/2 + shimmerGlow*glow)
	mix := func(a, b2 uint8, t float64) float64 { return float64(a) + (float64(b2)-float64(a))*t }
	r = (mix(p.Body.R, p.Body2.R, shade)*(1-m) + mix(p.Tip.R, p.Tip2.R, shade)*m) * k
	g = (mix(p.Body.G, p.Body2.G, shade)*(1-m) + mix(p.Tip.G, p.Tip2.G, shade)*m) * k
	b = (mix(p.Body.B, p.Body2.B, shade)*(1-m) + mix(p.Tip.B, p.Tip2.B, shade)*m) * k
	return r, g, b
}

func smoothstep(e0, e1, x float64) float64 {
	t := (x - e0) / (e1 - e0)
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	return t * t * (3 - 2*t)
}

// flameStep is the software flame's sample pitch in pixels: the field is smooth, so a
// coarse grid filled bilinearly is the same picture at a fraction of the cost.
const flameStep = 6

// Flame implements Canvas for the software rasterizer: the field sampled on the grid
// (three values a sample: the flame, the shade, the shimmer), the pixels between the
// samples filled by bilinear weights, added to the canvas.
func (c *softCanvas) Flame(r Rect, t, strength float64, p FlamePalette) {
	st := c.st()
	r.X += st.dx
	r.Y += st.dy
	full := r
	dst := r.Intersect(st.clip)
	strength *= st.alpha
	if dst.Empty() || strength <= 0 || full.W <= 0 || full.H <= 0 {
		return
	}
	aspect := float64(full.W) / float64(full.H)
	gw, gh := dst.W/flameStep+2, dst.H/flameStep+2
	if len(c.fgrid) < 3*gw*gh {
		c.fgrid = make([]float32, 3*gw*gh) // once per size: the steady frame allocates nothing
	}
	for gy := 0; gy < gh; gy++ {
		v := (float64(dst.Y-full.Y) + float64(gy*flameStep)) / float64(full.H)
		for gx := 0; gx < gw; gx++ {
			u := (float64(dst.X-full.X) + float64(gx*flameStep)) / float64(full.W)
			f, shade, glow := FlameAt(u, v, aspect, t)
			i := 3 * (gy*gw + gx)
			c.fgrid[i], c.fgrid[i+1], c.fgrid[i+2] = float32(f), float32(shade), float32(glow)
		}
	}
	lerp := func(row0, row1 []float32, gx, k int, fx, fy float64) float64 {
		return (float64(row0[3*gx+k])*(1-fx)+float64(row0[3*(gx+1)+k])*fx)*(1-fy) +
			(float64(row1[3*gx+k])*(1-fx)+float64(row1[3*(gx+1)+k])*fx)*fy
	}
	for y := 0; y < dst.H; y++ {
		gy, fy := y/flameStep, float64(y%flameStep)/flameStep
		row0, row1 := c.fgrid[3*gy*gw:], c.fgrid[3*(gy+1)*gw:]
		di := (dst.Y+y)*c.w*4 + dst.X*4
		for x := 0; x < dst.W; x++ {
			gx, fx := x/flameStep, float64(x%flameStep)/flameStep
			if f := lerp(row0, row1, gx, 0, fx, fy); f > 0.002 {
				r, g, b := flameColor(p, f, lerp(row0, row1, gx, 1, fx, fy), lerp(row0, row1, gx, 2, fx, fy), strength)
				c.pix[di] = clampByte(float64(c.pix[di]) + r)
				c.pix[di+1] = clampByte(float64(c.pix[di+1]) + g)
				c.pix[di+2] = clampByte(float64(c.pix[di+2]) + b)
				c.pix[di+3] = 255
			}
			di += 4
		}
	}
}
