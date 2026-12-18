package render

/*
#cgo pkg-config: glesv2
#include <stdlib.h>
#include <GLES2/gl2.h>

// sw_attrib points float vertex attribute i at the bound buffer: size floats, offset bytes
// into each stride-byte vertex. The integer-to-pointer cast GL wants is made here, since a Go
// pointer variable must never hold a small integer.
static void sw_attrib(GLuint i, GLint size, GLsizei stride, GLsizeiptr offset) {
	glEnableVertexAttribArray(i);
	glVertexAttribPointer(i, size, GL_FLOAT, GL_FALSE, stride, (const void*)offset);
}
*/
import "C"

import (
	"fmt"
	"image"
	"image/png"
	"io"
	"unsafe"
)

// Shader program modes (uMode): flat fill, vertical gradient, A8 glyph
// coverage, RGBA sprite, additive sprite (glow/bloom passes).
const (
	glModeFlat = iota
	glModeGradient
	glModeGlyph
	glModeSprite
	glModeSpriteAdd
	glModeFlame // the living flame field (flamefield.go), additive
)

const quadVS = `
attribute vec2 aPos;
attribute vec2 aUV;
uniform vec2 uScale;
uniform vec2 uBias;
varying vec2 vUV;
void main() {
	vUV = aUV;
	gl_Position = vec4(aPos.x * uScale.x + uBias.x, aPos.y * uScale.y + uBias.y, 0.0, 1.0);
}
`

const quadFS = `
precision mediump float;
varying vec2 vUV;
uniform sampler2D uTex;
uniform vec4 uColor;
uniform vec4 uTop;
uniform vec4 uBottom;
uniform int uMode;
uniform highp float uTime;
uniform highp vec4 uParams;
uniform vec4 uTint2;

// The living flame (flamefield.go holds the same formulas for the software canvas).
highp float flameHash(highp vec2 p) {
	highp vec3 p3 = fract(vec3(p.xyx) * 0.1031);
	p3 += dot(p3, p3.yzx + 33.33);
	return fract((p3.x + p3.y) * p3.z);
}
highp float flameNoise(highp vec2 p) {
	highp vec2 i = floor(p);
	highp vec2 f = fract(p);
	f = f * f * (3.0 - 2.0 * f);
	highp float a = flameHash(i);
	highp float b = flameHash(i + vec2(1.0, 0.0));
	highp float c = flameHash(i + vec2(0.0, 1.0));
	highp float d = flameHash(i + vec2(1.0, 1.0));
	return mix(mix(a, b, f.x), mix(c, d, f.x), f.y);
}
highp float flameFBM(highp vec2 p) {
	highp float v = 0.0;
	highp float amp = 0.5;
	for (int i = 0; i < 5; i++) {
		v += amp * flameNoise(p);
		p = p * 2.03 + vec2(1.7, 9.2);
		amp *= 0.5;
	}
	return v;
}
void main() {
	vec4 c;
	if (uMode == 0) {
		c = uColor;
	} else if (uMode == 1) {
		c = mix(uTop, uBottom, vUV.y);
	} else if (uMode == 2) {
		float a = texture2D(uTex, vUV).a;
		c = vec4(uColor.rgb, uColor.a * a);
	} else if (uMode == 4) {
		vec4 t = texture2D(uTex, vUV);
		c = vec4(t.rgb * uColor.rgb * (t.a * uColor.a), 0.0);
	} else if (uMode == 5) {
		// FlameAt: uParams = (strength, aspect, 0, 0); the body's two deep tones in
		// uTop and uBottom, the tongues' two bright tones in uColor and uTint2, each
		// pair mixed by the shade, lifted by the shimmer band. Added (ONE, ONE).
		highp vec2 uv = vec2(vUV.x * uParams.y, 1.0 - vUV.y);
		highp float t = uTime;
		highp vec2 q = vec2(flameFBM(uv * 2.0 + vec2(0.0, -t * 0.07)),
		                    flameFBM(uv * 2.0 + vec2(5.2, -t * 0.0602)));
		highp float n = flameFBM(uv * vec2(3.0, 3.4) + 1.8 * q + vec2(0.0, -t * 0.18));
		highp float f = smoothstep(0.25, 0.75, n * 1.4 - uv.y * 1.25);
		highp float m = pow(f, 1.5);
		highp float g = flameFBM(uv * 0.9 + vec2(t * 0.013, -t * 0.02));
		highp float glow = 0.5 + 0.5 * cos((uv.x - uv.y * 0.35) * 3.5 - t * 0.33069);
		highp float shade = smoothstep(0.0, 1.0, 0.35 + 0.9 * (g - 0.5) + 0.3 * glow);
		vec3 body = mix(uTop.rgb, uBottom.rgb, shade);
		vec3 tip = mix(uColor.rgb, uTint2.rgb, shade);
		c = vec4(mix(body, tip, m) * (f * uParams.x * (0.9 + 0.2 * glow)), 0.0);
	} else {
		vec4 t = texture2D(uTex, vUV);
		c = vec4(t.rgb * uColor.rgb, t.a * uColor.a);
	}
	gl_FragColor = c;
}
`

// gpuCanvas implements Canvas with GLES2 draw calls against the shim's
// context. Every primitive is a textured/flat quad through one stream buffer;
// glyphs batch (quadRun: a run of same-atlas, same-color text is one draw),
// every other primitive is its own draw, so the frame keeps its call order.
type gpuCanvas struct {
	w, h      int
	prog      C.GLuint
	locScale  C.GLint
	locBias   C.GLint
	locColor  C.GLint
	locTop    C.GLint
	locBottom C.GLint
	locMode   C.GLint
	locTex    C.GLint
	locTime   C.GLint
	locParams C.GLint
	locTint2  C.GLint
	vbo       C.GLuint
	run       quadRun
	atlasTex  map[*Atlas]C.GLuint
	spriteTex map[*Sprite]C.GLuint
	stk       [stackDepth]drawState
	over      int // Push calls past the stack's depth, still owed a Pop
	sp        int
	// GL uniform state cache: scenes issue hundreds of same-color quads
	// per frame (grid, brackets, glyphs) — redundant glUniform* calls are
	// pure per-draw overhead on NVIDIA's GL.
	progBound  bool
	modeCache  C.GLint
	colCache   Color
	topCache   Color
	botCache   Color
	cacheValid bool
}

func newGPUCanvas(w, h int) (*gpuCanvas, error) {
	prog, err := linkProgram(quadVS, quadFS)
	if err != nil {
		return nil, err
	}
	g := &gpuCanvas{
		w: w, h: h, prog: prog,
		atlasTex:  make(map[*Atlas]C.GLuint),
		spriteTex: make(map[*Sprite]C.GLuint),
	}
	g.stk[0] = drawState{alpha: 1, clip: Rect{0, 0, w, h}}
	g.locScale = uniform(prog, "uScale")
	g.locBias = uniform(prog, "uBias")
	g.locColor = uniform(prog, "uColor")
	g.locTop = uniform(prog, "uTop")
	g.locBottom = uniform(prog, "uBottom")
	g.locMode = uniform(prog, "uMode")
	g.locTex = uniform(prog, "uTex")
	g.locTime = uniform(prog, "uTime")
	g.locParams = uniform(prog, "uParams")
	g.locTint2 = uniform(prog, "uTint2")

	// One stream buffer bound for the session, its layout set once: every
	// draw's vertices go through it.
	C.glGenBuffers(1, &g.vbo)
	C.glBindBuffer(C.GL_ARRAY_BUFFER, g.vbo)
	var v quadVert
	C.sw_attrib(0, 2, C.GLsizei(unsafe.Sizeof(v)), C.GLsizeiptr(unsafe.Offsetof(v.x)))
	C.sw_attrib(1, 2, C.GLsizei(unsafe.Sizeof(v)), C.GLsizeiptr(unsafe.Offsetof(v.u)))
	g.run.draw = g.drawRun

	C.glViewport(0, 0, C.GLsizei(w), C.GLsizei(h))
	C.glDisable(C.GL_DEPTH_TEST)
	C.glEnable(C.GL_BLEND)
	C.glBlendFunc(C.GL_SRC_ALPHA, C.GL_ONE_MINUS_SRC_ALPHA)

	// Projection: pixel coords → NDC, y down. Fixed for the session.
	C.glUseProgram(prog)
	C.glUniform2f(g.locScale, 2.0/C.GLfloat(w), -2.0/C.GLfloat(h))
	C.glUniform2f(g.locBias, -1.0, 1.0)
	C.glUniform1i(g.locTex, 0) // unit 0: the one every texture binds to
	return g, nil
}

func (g *gpuCanvas) destroy() {
	for _, t := range g.atlasTex {
		C.glDeleteTextures(1, &t)
	}
	for _, t := range g.spriteTex {
		C.glDeleteTextures(1, &t)
	}
	g.atlasTex, g.spriteTex = nil, nil
	if g.vbo != 0 {
		C.glDeleteBuffers(1, &g.vbo)
		g.vbo = 0
	}
	if g.prog != 0 {
		C.glDeleteProgram(g.prog)
		g.prog = 0
	}
}

func (g *gpuCanvas) Width() int  { return g.w }
func (g *gpuCanvas) Height() int { return g.h }

// writePNG captures the current GL back buffer (the just-presented frame's
// preserved content) and encodes it as PNG. Evidence path only — the draw
// path never touches it.
func (g *gpuCanvas) writePNG(w io.Writer) error {
	rgba := make([]byte, g.w*g.h*4)
	C.glPixelStorei(C.GL_PACK_ALIGNMENT, 1)
	C.glReadPixels(0, 0, C.GLsizei(g.w), C.GLsizei(g.h),
		C.GL_RGBA, C.GL_UNSIGNED_BYTE, unsafe.Pointer(&rgba[0]))
	img := image.NewRGBA(image.Rect(0, 0, g.w, g.h))
	row := g.w * 4
	for y := 0; y < g.h; y++ { // GL reads bottom-up
		src := (g.h - 1 - y) * row
		copy(img.Pix[y*row:], rgba[src:src+row])
	}
	return png.Encode(w, img)
}

func (g *gpuCanvas) Push(dx, dy int, alpha float64) {
	if g.sp+1 >= len(g.stk) {
		g.over++
		return
	}
	prev := g.stk[g.sp]
	g.sp++
	if alpha < 0 {
		alpha = 0
	}
	if alpha > 1 {
		alpha = 1
	}
	g.stk[g.sp] = drawState{dx: prev.dx + dx, dy: prev.dy + dy,
		alpha: prev.alpha * alpha, clip: prev.clip}
}

// Clip intersects the current state's clip with r (quad dsts clip to it —
// nothing escapes its pane rect).
func (g *gpuCanvas) Clip(r Rect) {
	r.X += g.stk[g.sp].dx
	r.Y += g.stk[g.sp].dy
	g.stk[g.sp].clip = g.stk[g.sp].clip.Intersect(r)
}

func (g *gpuCanvas) Pop() {
	if g.over > 0 {
		g.over--
		return
	}
	if g.sp > 0 {
		g.sp--
	}
}

func (g *gpuCanvas) Clear(c Color) {
	g.run.flush()
	C.glClearColor(C.GLfloat(c.R)/255, C.GLfloat(c.G)/255, C.GLfloat(c.B)/255, C.GLfloat(c.A)/255)
	C.glClear(C.GL_COLOR_BUFFER_BIT)
}

func (g *gpuCanvas) FillRect(r Rect, c Color) {
	if r.Empty() {
		return
	}
	g.quad(r, 0, 0, 1, 1, glModeFlat, c, Color{}, Color{}, 0)
}

func (g *gpuCanvas) FillGradient(r Rect, top, bottom Color) {
	if r.Empty() {
		return
	}
	g.quad(r, 0, 0, 1, 1, glModeGradient, Color{}, top, bottom, 0)
}

func (g *gpuCanvas) BlitSprite(s *Sprite, dst Rect, alpha float64) {
	g.blitSpriteMode(s, dst, alpha, Color{255, 255, 255, 255}, glModeSprite)
}

func (g *gpuCanvas) BlitSpriteTint(s *Sprite, dst Rect, alpha float64, tint Color) {
	g.blitSpriteMode(s, dst, alpha, tint, glModeSprite)
}

func (g *gpuCanvas) BlitSpriteAdd(s *Sprite, dst Rect, alpha float64, tint Color) {
	g.run.flush()
	C.glBlendFunc(C.GL_ONE, C.GL_ONE)
	g.blitSpriteMode(s, dst, alpha, tint, glModeSpriteAdd)
	C.glBlendFunc(C.GL_SRC_ALPHA, C.GL_ONE_MINUS_SRC_ALPHA)
}

// Multiply implements Canvas: one flat quad blended as destination times source.
func (g *gpuCanvas) Multiply(r Rect, m Color) {
	if r.Empty() {
		return
	}
	g.run.flush()
	C.glBlendFunc(C.GL_DST_COLOR, C.GL_ZERO)
	g.quad(r, 0, 0, 1, 1, glModeFlat, m, Color{}, Color{}, 0)
	C.glBlendFunc(C.GL_SRC_ALPHA, C.GL_ONE_MINUS_SRC_ALPHA)
}

// Flame implements Canvas: one additive quad, the field computed per pixel in the
// shader (mode glModeFlame) from the clock and the rect's aspect.
func (g *gpuCanvas) Flame(r Rect, t, strength float64, p FlamePalette) {
	strength *= g.stk[g.sp].alpha
	if r.Empty() || strength <= 0 {
		return
	}
	g.run.flush()
	if !g.progBound {
		C.glUseProgram(g.prog)
		g.progBound = true
	}
	C.glUniform1f(g.locTime, C.GLfloat(t))
	C.glUniform4f(g.locParams, C.GLfloat(strength), C.GLfloat(float64(r.W)/float64(r.H)), 0, 0)
	C.glUniform4f(g.locTint2, C.GLfloat(p.Tip2.R)/255, C.GLfloat(p.Tip2.G)/255, C.GLfloat(p.Tip2.B)/255, 1)
	C.glBlendFunc(C.GL_ONE, C.GL_ONE)
	g.quad(r, 0, 0, 1, 1, glModeFlame, p.Tip, p.Body, p.Body2, 0)
	C.glBlendFunc(C.GL_SRC_ALPHA, C.GL_ONE_MINUS_SRC_ALPHA)
}

func (g *gpuCanvas) blitSpriteMode(s *Sprite, dst Rect, alpha float64, tint Color, mode int) {
	if s == nil || s.W <= 0 || s.H <= 0 || dst.Empty() {
		return
	}
	tex := g.texForSprite(s)
	if tex == 0 {
		return
	}
	if alpha < 0 {
		alpha = 0
	}
	if alpha > 1 {
		alpha = 1
	}
	g.quad(dst, 0, 0, 1, 1, mode,
		Color{tint.R, tint.G, tint.B, uint8(float64(tint.A) * alpha)}, Color{}, Color{}, tex)
}

func (g *gpuCanvas) DrawText(atlas *Atlas, s string, x, y int, c Color) int {
	if atlas == nil || c.A == 0 {
		return 0
	}
	tex := g.texForAtlas(atlas)
	if tex == 0 {
		return 0
	}
	pen := x
	base := y + atlas.Ascent
	for len(s) > 0 {
		r, n := decodeRuneString(s)
		s = s[n:]
		pen += g.drawGlyph(atlas, tex, r, pen, base, c)
	}
	return pen - x
}

func (g *gpuCanvas) DrawTextBytes(atlas *Atlas, s []byte, x, y int, c Color) int {
	if atlas == nil || c.A == 0 {
		return 0
	}
	tex := g.texForAtlas(atlas)
	if tex == 0 {
		return 0
	}
	pen := x
	base := y + atlas.Ascent
	for len(s) > 0 {
		r, n := decodeRune(s)
		s = s[n:]
		pen += g.drawGlyph(atlas, tex, r, pen, base, c)
	}
	return pen - x
}

// DrawGlyph draws one rune at x,y (top of line box) and returns the
// advance. Zero-alloc building block for spaced labels.
func (g *gpuCanvas) DrawGlyph(atlas *Atlas, r rune, x, y int, c Color) int {
	if atlas == nil || c.A == 0 {
		return 0
	}
	tex := g.texForAtlas(atlas)
	if tex == 0 {
		return 0
	}
	return g.drawGlyph(atlas, tex, r, x, y+atlas.Ascent, c)
}

// drawGlyph emits one glyph quad at pen,base and returns its advance.
func (g *gpuCanvas) drawGlyph(atlas *Atlas, tex C.GLuint, r rune, pen, base int, c Color) int {
	gl, ok := atlas.Glyphs[r]
	if !ok {
		gl, ok = atlas.Glyphs['?']
		if !ok {
			return atlas.MissingAdvance
		}
	}
	if gl.W > 0 && gl.H > 0 {
		u0 := float32(gl.X) / float32(atlas.W)
		v0 := float32(gl.Y) / float32(atlas.H)
		u1 := float32(gl.X+gl.W) / float32(atlas.W)
		v1 := float32(gl.Y+gl.H) / float32(atlas.H)
		g.quad(Rect{pen + gl.BearingX, base - gl.BearingY, gl.W, gl.H},
			u0, v0, u1, v1, glModeGlyph, c, Color{}, Color{}, tex)
	}
	return gl.Advance
}

// quad queues one two-triangle quad. uv box is in texture space (0..1).
func (g *gpuCanvas) quad(dst Rect, u0, v0, u1, v1 float32, mode int, col, top, bottom Color, tex C.GLuint) {
	st := g.stk[g.sp]
	// Clip the quad to the current state's rect (uv must scale with it).
	full := dst
	dst = dst.Intersect(st.clip)
	if dst.Empty() {
		return
	}
	if dst != full {
		uSpan := float32(full.W)
		vSpan := float32(full.H)
		if uSpan > 0 {
			du := (u1 - u0) / uSpan
			u0 += du * float32(dst.X-full.X)
			u1 = u0 + du*float32(dst.W)
		}
		if vSpan > 0 {
			dv := (v1 - v0) / vSpan
			v0 += dv * float32(dst.Y-full.Y)
			v1 = v0 + dv*float32(dst.H)
		}
	}
	g.run.push(quadKey{mode, uint32(tex), st.scaled(col), st.scaled(top), st.scaled(bottom)},
		float32(dst.X+st.dx), float32(dst.Y+st.dy), float32(dst.X+dst.W+st.dx), float32(dst.Y+dst.H+st.dy),
		u0, v0, u1, v1)
}

// drawRun is one draw call for a run of quads: its uniforms (cached — scenes
// repeat colors), its texture, its vertices through the stream buffer.
func (g *gpuCanvas) drawRun(k quadKey, vert []quadVert) {
	if !g.progBound {
		C.glUseProgram(g.prog)
		g.progBound = true
	}
	if g.modeCache != C.GLint(k.mode) {
		C.glUniform1i(g.locMode, C.GLint(k.mode))
		g.modeCache = C.GLint(k.mode)
	}
	if !g.cacheValid || k.col != g.colCache {
		C.glUniform4f(g.locColor, C.GLfloat(k.col.R)/255, C.GLfloat(k.col.G)/255,
			C.GLfloat(k.col.B)/255, C.GLfloat(k.col.A)/255)
		g.colCache = k.col
	}
	if !g.cacheValid || k.top != g.topCache {
		C.glUniform4f(g.locTop, C.GLfloat(k.top.R)/255, C.GLfloat(k.top.G)/255,
			C.GLfloat(k.top.B)/255, C.GLfloat(k.top.A)/255)
		g.topCache = k.top
	}
	if !g.cacheValid || k.bottom != g.botCache {
		C.glUniform4f(g.locBottom, C.GLfloat(k.bottom.R)/255, C.GLfloat(k.bottom.G)/255,
			C.GLfloat(k.bottom.B)/255, C.GLfloat(k.bottom.A)/255)
		g.botCache = k.bottom
	}
	g.cacheValid = true
	if k.tex != 0 {
		C.glBindTexture(C.GL_TEXTURE_2D, C.GLuint(k.tex))
	}
	C.glBufferData(C.GL_ARRAY_BUFFER, C.GLsizeiptr(uintptr(len(vert))*unsafe.Sizeof(vert[0])),
		unsafe.Pointer(&vert[0]), C.GL_STREAM_DRAW)
	C.glDrawArrays(C.GL_TRIANGLES, 0, C.GLsizei(len(vert)))
}

func (g *gpuCanvas) texForAtlas(a *Atlas) C.GLuint {
	if t, ok := g.atlasTex[a]; ok {
		return t
	}
	if a.W <= 0 || a.H <= 0 || len(a.Pix) < a.W*a.H {
		return 0
	}
	t := newTexture(a.W, a.H, C.GL_ALPHA, C.GL_ALPHA, a.Pix)
	if t != 0 {
		g.atlasTex[a] = t
	}
	return t
}

func (g *gpuCanvas) texForSprite(s *Sprite) C.GLuint {
	if t, ok := g.spriteTex[s]; ok {
		return t
	}
	if s.W <= 0 || s.H <= 0 || len(s.Pix) < s.W*s.H*4 {
		return 0
	}
	t := newTexture(s.W, s.H, C.GL_RGBA, C.GL_RGBA, s.Pix)
	if t != 0 {
		g.spriteTex[s] = t
	}
	return t
}

func newTexture(w, h int, internalFormat, format C.GLint, pix []byte) C.GLuint {
	var t C.GLuint
	C.glGenTextures(1, &t)
	C.glActiveTexture(C.GL_TEXTURE0)
	C.glBindTexture(C.GL_TEXTURE_2D, t)
	C.glTexParameteri(C.GL_TEXTURE_2D, C.GL_TEXTURE_MIN_FILTER, C.GL_LINEAR)
	C.glTexParameteri(C.GL_TEXTURE_2D, C.GL_TEXTURE_MAG_FILTER, C.GL_LINEAR)
	C.glTexParameteri(C.GL_TEXTURE_2D, C.GL_TEXTURE_WRAP_S, C.GL_CLAMP_TO_EDGE)
	C.glTexParameteri(C.GL_TEXTURE_2D, C.GL_TEXTURE_WRAP_T, C.GL_CLAMP_TO_EDGE)
	C.glTexImage2D(C.GL_TEXTURE_2D, 0, internalFormat, C.GLsizei(w), C.GLsizei(h),
		0, C.GLenum(format), C.GL_UNSIGNED_BYTE, unsafe.Pointer(&pix[0]))
	return t
}

func glRendererString() string {
	p := C.glGetString(C.GL_RENDERER)
	if p == nil {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(p)))
}

func compileShader(src string, kind C.GLenum) (C.GLuint, error) {
	csrc := C.CString(src)
	defer C.free(unsafe.Pointer(csrc))
	sh := C.glCreateShader(kind)
	if sh == 0 {
		return 0, fmt.Errorf("render: glCreateShader failed")
	}
	C.glShaderSource(sh, 1, &csrc, nil)
	C.glCompileShader(sh)
	var st C.GLint
	C.glGetShaderiv(sh, C.GL_COMPILE_STATUS, &st)
	if st == C.GL_FALSE {
		buf := make([]byte, 1024)
		var n C.GLsizei
		C.glGetShaderInfoLog(sh, C.GLsizei(len(buf)), &n, (*C.GLchar)(unsafe.Pointer(&buf[0])))
		C.glDeleteShader(sh)
		return 0, fmt.Errorf("render: shader compile: %s", cString(buf))
	}
	return sh, nil
}

func linkProgram(vsSrc, fsSrc string) (C.GLuint, error) {
	vs, err := compileShader(vsSrc, C.GL_VERTEX_SHADER)
	if err != nil {
		return 0, err
	}
	fs, err := compileShader(fsSrc, C.GL_FRAGMENT_SHADER)
	if err != nil {
		C.glDeleteShader(vs)
		return 0, err
	}
	prog := C.glCreateProgram()
	C.glAttachShader(prog, vs)
	C.glAttachShader(prog, fs)
	cpos := C.CString("aPos")
	cuv := C.CString("aUV")
	C.glBindAttribLocation(prog, 0, cpos)
	C.glBindAttribLocation(prog, 1, cuv)
	C.free(unsafe.Pointer(cpos))
	C.free(unsafe.Pointer(cuv))
	C.glLinkProgram(prog)
	C.glDeleteShader(vs)
	C.glDeleteShader(fs)
	var st C.GLint
	C.glGetProgramiv(prog, C.GL_LINK_STATUS, &st)
	if st == C.GL_FALSE {
		buf := make([]byte, 1024)
		var n C.GLsizei
		C.glGetProgramInfoLog(prog, C.GLsizei(len(buf)), &n, (*C.GLchar)(unsafe.Pointer(&buf[0])))
		C.glDeleteProgram(prog)
		return 0, fmt.Errorf("render: program link: %s", cString(buf))
	}
	return prog, nil
}

func uniform(prog C.GLuint, name string) C.GLint {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	return C.glGetUniformLocation(prog, cname)
}
