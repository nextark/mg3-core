// FreeType2 glyph rasterizer (cgo). Builds A8 atlases from a system TTF;
// font files are never vendored into the repo.
package render

/*
#cgo pkg-config: freetype2
#include <stdlib.h>
#include <ft2build.h>
#include FT_FREETYPE_H

// sw_ft_ctx bundles a FreeType library/face pair for the atlas builder.
typedef struct {
	FT_Library lib;
	FT_Face face;
} sw_ft_ctx;

static sw_ft_ctx* sw_ft_open(const char* path, long face_index) {
	sw_ft_ctx* c = (sw_ft_ctx*)calloc(1, sizeof(sw_ft_ctx));
	if (!c) return NULL;
	if (FT_Init_FreeType(&c->lib) != 0) { free(c); return NULL; }
	if (FT_New_Face(c->lib, path, face_index, &c->face) != 0) {
		FT_Done_FreeType(c->lib);
		free(c);
		return NULL;
	}
	return c;
}

// sw_ft_instance_count is a variable face's named-instance count (0 for a
// static face): FreeType keeps it in the high half of style_flags.
static long sw_ft_instance_count(sw_ft_ctx* c) { return c->face->style_flags >> 16; }

static void sw_ft_close(sw_ft_ctx* c) {
	if (!c) return;
	if (c->face) FT_Done_Face(c->face);
	if (c->lib) FT_Done_FreeType(c->lib);
	free(c);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unsafe"
)

// LoadFont rasterizes a font at each requested pixel size into an atlas. A spec
// may name a variable font's named instance as "path#Style" (AdwaitaSans-
// Regular.ttf#Black); an instance the file does not have is a named error.
func LoadFont(spec string, sizes []int) (*Font, error) {
	path, style, named := strings.Cut(spec, "#")
	if path == "" {
		return nil, errors.New("render: empty font path")
	}
	var faceIndex C.long
	if named {
		i, err := instanceIndex(path, style)
		if err != nil {
			return nil, err
		}
		faceIndex = i
	}
	if len(sizes) == 0 {
		return nil, errors.New("render: no sizes requested")
	}
	f := &Font{Path: spec, sizes: make(map[int]*Atlas, len(sizes))}
	for _, px := range sizes {
		if px <= 0 {
			return nil, fmt.Errorf("render: bad font size %d", px)
		}
		a, err := rasterize(path, faceIndex, px)
		if err != nil {
			return nil, err
		}
		f.sizes[px] = a
	}
	f.order = make([]int, 0, len(f.sizes))
	for px := range f.sizes {
		f.order = append(f.order, px)
	}
	sort.Ints(f.order)
	for i, j := 0, len(f.order)-1; i < j; i, j = i+1, j-1 {
		f.order[i], f.order[j] = f.order[j], f.order[i]
	}
	return f, nil
}

// Atlas returns the pre-built atlas for px, or nil if that size was not
// rasterized. Atlases are built up front so drawing never allocates or
// rasterizes on the frame path.
func (f *Font) Atlas(px int) *Atlas { return f.sizes[px] }

// Sizes lists the rasterized sizes, largest first (fit-to-width picks the
// biggest face that fits). The slice is cached at load time and is
// read-only: the draw path must never allocate here.
func (f *Font) Sizes() []int {
	return f.order
}

// instanceIndex finds a named instance's face index: FreeType addresses instance
// n (1-based) as n<<16, and that face reports the instance's name as its style.
func instanceIndex(path, style string) (C.long, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	base := C.sw_ft_open(cpath, 0)
	if base == nil {
		return 0, fmt.Errorf("render: cannot open font %q", path)
	}
	n := int64(C.sw_ft_instance_count(base))
	C.sw_ft_close(base)
	for i := int64(1); i <= n; i++ {
		ctx := C.sw_ft_open(cpath, C.long(i<<16))
		if ctx == nil {
			continue
		}
		name := C.GoString(ctx.face.style_name)
		C.sw_ft_close(ctx)
		if name == style {
			return C.long(i << 16), nil
		}
	}
	return 0, fmt.Errorf("render: font %q has no named instance %q", path, style)
}

// rasterize shelf-packs DefaultRunes at px into one A8 atlas.
func rasterize(path string, faceIndex C.long, px int) (*Atlas, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	ctx := C.sw_ft_open(cpath, faceIndex)
	if ctx == nil {
		return nil, fmt.Errorf("render: cannot open font %q", path)
	}
	defer C.sw_ft_close(ctx)
	if C.FT_Set_Pixel_Sizes(ctx.face, 0, C.FT_UInt(px)) != 0 {
		return nil, fmt.Errorf("render: cannot set size %d on %q", px, path)
	}

	runes := DefaultRunes()
	const sheetW = 2048
	a := &Atlas{
		Px:     px,
		Glyphs: make(map[rune]Glyph, len(runes)),
		W:      sheetW,
	}
	metrics := ctx.face.size.metrics
	a.Ascent = int((metrics.ascender + 63) >> 6)
	a.Descent = int((metrics.height-metrics.ascender+63)>>6) + 1
	a.LineHeight = int((metrics.height + 63) >> 6)
	if a.LineHeight < a.Ascent+a.Descent {
		a.LineHeight = a.Ascent + a.Descent
	}

	penX, penY, shelf := 0, 0, 0 // shelf = y of current row's top
	pix := make([]byte, 0, sheetW*a.LineHeight*2)
	// pack places one glyph bitmap on the shelf and records it.
	pack := func(r rune, gw, gh int, rows []byte, advance, bearingX, bearingY int) {
		if gw > 0 && gh > 0 && penX+gw > sheetW {
			penX = 0
			penY = shelf
		}
		g := Glyph{
			X: penX, Y: penY, W: gw, H: gh,
			Advance:  advance,
			BearingX: bearingX,
			BearingY: bearingY,
		}
		if g.Advance == 0 {
			g.Advance = gw
		}
		if r == '?' {
			a.MissingAdvance = g.Advance
		}
		// Grow the sheet vertically and copy rows in as needed.
		need := (penY + gh) * sheetW
		for len(pix) < need {
			pix = append(pix, make([]byte, sheetW)...)
		}
		if gh > 0 && gw > 0 {
			for row := 0; row < gh; row++ {
				dst := (penY+row)*sheetW + penX
				copy(pix[dst:dst+gw], rows[row*gw:row*gw+gw])
			}
		}
		penX += gw + 1
		if h := gh + 1; penY+h > shelf {
			shelf = penY + h
		}
		a.Glyphs[r] = g
	}
	for _, r := range runes {
		if C.FT_Get_Char_Index(ctx.face, C.FT_ULong(r)) == 0 {
			// The typeface has no such glyph (FT_Load_Char would draw
			// the .notdef box). Design-required shapes are synthesized
			// as vector ink — the wall's ▸ badge is a right-pointing
			// triangle regardless of the typeface — everything else is
			// left absent so DrawText falls back.
			if r == '▸' {
				pack(r, triW(px), triH(px), triPix(px), px*35/100, 0, px*62/100)
			}
			continue
		}
		if C.FT_Load_Char(ctx.face, C.FT_ULong(r), C.FT_LOAD_RENDER) != 0 {
			continue // glyph absent from this font; DrawText falls back
		}
		slot := ctx.face.glyph
		bm := slot.bitmap
		gw, gh := int(bm.width), int(bm.rows)
		adv := int((slot.advance.x + 32) >> 6)
		pitch := int(bm.pitch)
		if pitch < 0 {
			pitch = -pitch
		}
		rows := unsafe.Slice((*byte)(unsafe.Pointer(bm.buffer)), gh*pitch)
		// De-stride into gw-wide rows for the shared packer.
		if gw > 0 && gh > 0 && pitch != gw {
			flat := make([]byte, gw*gh)
			for row := 0; row < gh; row++ {
				copy(flat[row*gw:(row+1)*gw], rows[row*pitch:row*pitch+gw])
			}
			rows = flat
		}
		pack(r, gw, gh, rows, adv, int(slot.bitmap_left), int(slot.bitmap_top))
	}
	if a.MissingAdvance == 0 {
		a.MissingAdvance = px / 2
	}
	a.Pix = pix
	a.H = (len(pix) + sheetW - 1) / sheetW
	if a.H < shelf {
		a.H = shelf
	}
	// Pad the bitmap to full W*H so texture upload is uniform.
	if len(a.Pix) < a.W*a.H {
		a.Pix = append(a.Pix, make([]byte, a.W*a.H-len(a.Pix))...)
	}
	return a, nil
}
