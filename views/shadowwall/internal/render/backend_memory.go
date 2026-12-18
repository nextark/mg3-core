package render

import (
	"fmt"
	"image"
	"image/png"
	"io"
)

// MemoryBackend renders into a Go byte buffer. It is the test and PNG-dump
// backend: no device, no console takeover. Pacing is a frame timer at
// cfg.TargetFPS (0 = unpaced).
type MemoryBackend struct {
	cfg BackendConfig
	c   *softCanvas
	p   Pacer
}

// NewMemoryBackend returns an uninitialized memory backend.
func NewMemoryBackend() *MemoryBackend { return &MemoryBackend{} }

func (m *MemoryBackend) Init(cfg BackendConfig) error {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("%w: memory backend needs WxH", ErrBackend)
	}
	m.cfg = cfg
	m.c = newSoftCanvas(cfg.Width, cfg.Height)
	m.p.Start(cfg.TargetFPS, nil)
	return nil
}

func (m *MemoryBackend) BeginFrame() error { return nil }

func (m *MemoryBackend) Canvas() Canvas {
	if m.c == nil {
		return nil
	}
	return m.c
}

func (m *MemoryBackend) Present() error {
	m.p.Wait()
	return nil
}

func (m *MemoryBackend) Shutdown() error { return nil }

// RGBA returns the raw straight-alpha RGBA8 buffer (len = W*H*4).
func (m *MemoryBackend) RGBA() []byte {
	if m.c == nil {
		return nil
	}
	return m.c.pix
}

// WritePNG dumps the current canvas as a PNG using stdlib image/png.
func (m *MemoryBackend) WritePNG(w io.Writer) error {
	if m.c == nil {
		return fmt.Errorf("%w: memory backend not initialized", ErrBackend)
	}
	return m.c.writePNG(w)
}

func (s *softCanvas) writePNG(w io.Writer) error {
	img := image.NewRGBA(image.Rect(0, 0, s.w, s.h))
	copy(img.Pix, s.pix)
	return png.Encode(w, img)
}
