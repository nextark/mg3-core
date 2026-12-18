package render

/*
#cgo pkg-config: egl glesv2 gbm libdrm
#include <stdlib.h>
#include "gpu_shim.h"
*/
import "C"

import (
	"fmt"
	"io"
	"strings"
	"unsafe"
)

// defaultDRMCard is the M1-spike card (host-c's RTX card-a, proven by the M1 render spike).
const defaultDRMCard = "/dev/dri/by-path/pci-0000:01:00.0-card"

// GPUBackend is the primary backend: EGL/GBM/GLES2 + libdrm KMS page flips
// as the M1 render spike proved. Present() is vsync-paced by the flip event drain.
type GPUBackend struct {
	cfg BackendConfig
	g   *C.sw_gpu
	gc  *gpuCanvas
	// frameErr takes the C side's error text for the per-frame calls
	// (BeginFrame, Present), reused so a frame allocates nothing.
	frameErr [256]byte
}

// NewGPUBackend returns an uninitialized GPU backend.
func NewGPUBackend() *GPUBackend { return &GPUBackend{} }

func (b *GPUBackend) Init(cfg BackendConfig) error {
	card := cfg.DRMCard
	if card == "" {
		card = defaultDRMCard
	}
	errBuf := make([]byte, 512)
	cpath := C.CString(card)
	defer C.free(unsafe.Pointer(cpath))
	g := C.sw_gpu_init(cpath, C.int(cfg.Width), C.int(cfg.Height),
		(*C.char)(unsafe.Pointer(&errBuf[0])), C.int(len(errBuf)))
	if g == nil {
		return fmt.Errorf("%w: gpu init %s: %s", ErrBackend, card, cString(errBuf))
	}
	b.g = g
	b.cfg = cfg

	// A llvmpipe/software EGL silently invalidates every VRAM and fps
	// measurement (D3) — fail loud instead of falling through.
	renderer := glRendererString()
	if !strings.Contains(renderer, "NVIDIA") {
		C.sw_gpu_shutdown(g, (*C.char)(unsafe.Pointer(&errBuf[0])), C.int(len(errBuf)))
		b.g = nil
		return fmt.Errorf("%w: GL_RENDERER %q is not NVIDIA; refusing software rasterizer",
			ErrBackend, renderer)
	}
	gc, err := newGPUCanvas(int(C.sw_gpu_width(g)), int(C.sw_gpu_height(g)))
	if err != nil {
		C.sw_gpu_shutdown(g, (*C.char)(unsafe.Pointer(&errBuf[0])), C.int(len(errBuf)))
		b.g = nil
		return err
	}
	b.gc = gc
	if cfg.Logf != nil {
		cfg.Logf("shadowwall: gpu backend up on %s %dx%d fourcc=0x%x (%s)",
			card, gc.w, gc.h, uint32(C.sw_gpu_visual(g)), renderer)
	}
	return nil
}

func (b *GPUBackend) BeginFrame() error {
	if b.g == nil {
		return fmt.Errorf("%w: gpu backend not initialized", ErrBackend)
	}
	if C.sw_gpu_make_current(b.g, (*C.char)(unsafe.Pointer(&b.frameErr[0])), C.int(len(b.frameErr))) != 0 {
		return fmt.Errorf("%w: make current: %s", ErrBackend, cString(b.frameErr[:]))
	}
	return nil
}

func (b *GPUBackend) Canvas() Canvas {
	if b.gc == nil {
		return nil
	}
	return b.gc
}

func (b *GPUBackend) Present() error {
	if b.g == nil {
		return fmt.Errorf("%w: gpu backend not initialized", ErrBackend)
	}
	b.gc.run.flush() // the frame's last glyph run
	if C.sw_gpu_present(b.g, (*C.char)(unsafe.Pointer(&b.frameErr[0])), C.int(len(b.frameErr))) != 0 {
		return fmt.Errorf("%w: present: %s", ErrBackend, cString(b.frameErr[:]))
	}
	return nil
}

func (b *GPUBackend) Shutdown() error {
	var first error
	if b.gc != nil {
		b.gc.destroy()
		b.gc = nil
	}
	if b.g != nil {
		errBuf := make([]byte, 256)
		if C.sw_gpu_shutdown(b.g, (*C.char)(unsafe.Pointer(&errBuf[0])), C.int(len(errBuf))) != 0 {
			first = fmt.Errorf("gpu shutdown: %s", cString(errBuf))
		}
		b.g = nil
	}
	return first
}

// WritePNG dumps the just-presented frame (call right after Present) as a
// PNG using stdlib image/png — the console backend's evidence path.
func (b *GPUBackend) WritePNG(w io.Writer) error {
	if b.gc == nil {
		return fmt.Errorf("%w: gpu backend not initialized", ErrBackend)
	}
	return b.gc.writePNG(w)
}

func cString(buf []byte) string {
	if i := indexByte(buf, 0); i >= 0 {
		return string(buf[:i])
	}
	return string(buf)
}

func indexByte(b []byte, c byte) int {
	for i, v := range b {
		if v == c {
			return i
		}
	}
	return -1
}
