package render

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

// Linux fbdev / KD ioctl numbers and struct layouts (linux/fb.h, linux/kd.h).
const (
	fbIOGETVSCREENINFO = 0x4600
	fbIOGETFSCREENINFO = 0x4602
	kdSETMODE          = 0x4B3A
	kdTEXT             = 0
	kdGRAPHICS         = 1
)

type fbBitfield struct{ Offset, Length, MsbRight uint32 }

type fbVarInfo struct {
	Xres, Yres, XresVirtual, YresVirtual uint32
	Xoffset, Yoffset                     uint32
	BitsPerPixel, Grayscale              uint32
	Red, Green, Blue, Transp             fbBitfield
	Nonstd, Activate                     uint32
	Height, Width, AccelFlags            uint32
	Pixclock                             uint32
	LeftMargin, RightMargin              uint32
	UpperMargin, LowerMargin             uint32
	HsyncLen, VsyncLen, Sync, Vmode      uint32
	Rotate, Colorspace                   uint32
	Reserved                             [4]uint32
}

type fbFixInfo struct {
	ID                            [16]byte
	SmemStart                     uintptr
	SmemLen                       uint32
	Type, TypeAux                 uint32
	Visual                        uint32
	Xpanstep, Ypanstep, Ywrapstep uint16 // __u16 in linux/fb.h — not u32
	LineLength                    uint32
	MmioStart                     uintptr
	MmioLen, Accel                uint32
	Capabilities                  uint16
	Reserved                      [2]uint16
}

// SoftwareBackend composites into an RGBA buffer and blits it to the
// console framebuffer (/dev/fb0) — the ~20 MiB fallback backend (D3).
// KDSETMODE(KD_GRAPHICS) is best-effort and always restored on Shutdown.
type SoftwareBackend struct {
	cfg    BackendConfig
	c      *softCanvas
	p      Pacer
	fb     *os.File
	mem    []byte
	stride int
	var_   fbVarInfo
	tty    *os.File
	ttyOK  bool
}

// NewSoftwareBackend returns an uninitialized fbdev backend.
func NewSoftwareBackend() *SoftwareBackend { return &SoftwareBackend{} }

func (s *SoftwareBackend) Init(cfg BackendConfig) error {
	if cfg.Width > 0 && cfg.Height > 0 && (cfg.Width > 4096 || cfg.Height > 4096) {
		return fmt.Errorf("%w: canvas %dx%d too large", ErrBackend, cfg.Width, cfg.Height)
	}
	dev := cfg.FBDev
	if dev == "" {
		dev = "/dev/fb0"
	}
	fb, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("%w: open %s: %v", ErrBackend, dev, err)
	}
	s.fb = fb

	var fix fbFixInfo
	if err := ioctl(fb.Fd(), fbIOGETFSCREENINFO, uintptr(unsafe.Pointer(&fix))); err != nil {
		s.Shutdown()
		return fmt.Errorf("%w: FBIOGET_FSCREENINFO: %v", ErrBackend, err)
	}
	if err := ioctl(fb.Fd(), fbIOGETVSCREENINFO, uintptr(unsafe.Pointer(&s.var_))); err != nil {
		s.Shutdown()
		return fmt.Errorf("%w: FBIOGET_VSCREENINFO: %v", ErrBackend, err)
	}
	bpp := int(s.var_.BitsPerPixel)
	if bpp != 16 && bpp != 32 {
		s.Shutdown()
		return fmt.Errorf("%w: unsupported framebuffer depth %d (want 16 or 32)", ErrBackend, bpp)
	}
	if fix.SmemLen == 0 || fix.LineLength == 0 {
		s.Shutdown()
		return fmt.Errorf("%w: framebuffer reports zero memory/stride", ErrBackend)
	}
	mem, err := syscall.Mmap(int(fb.Fd()), 0, int(fix.SmemLen),
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		s.Shutdown()
		return fmt.Errorf("%w: mmap fb: %v", ErrBackend, err)
	}
	s.mem = mem
	s.stride = int(fix.LineLength)
	s.c = newSoftCanvas(int(s.var_.Xres), int(s.var_.Yres))
	if s.c.w*4 > s.stride {
		s.Shutdown()
		return fmt.Errorf("%w: stride %d too small for %d px at 32bpp", ErrBackend, s.stride, s.c.w)
	}

	// Best-effort console blanking: KDSETMODE on the console tty. May fail
	// without a tty fd (permissions, ssh) — the fbdev blit still works.
	ttyPath := cfg.TTY
	if ttyPath == "" {
		ttyPath = "/dev/tty0"
	}
	if tty, err := os.OpenFile(ttyPath, os.O_RDWR, 0); err == nil {
		s.tty = tty
		if err := ioctl(tty.Fd(), kdSETMODE, kdGRAPHICS); err == nil {
			s.ttyOK = true
		} else if cfg.Logf != nil {
			cfg.Logf("shadowwall: KDSETMODE(KD_GRAPHICS) on %s: %v (continuing)", ttyPath, err)
		}
	}
	s.cfg = cfg
	s.p.Start(cfg.TargetFPS, nil)
	return nil
}

func (s *SoftwareBackend) BeginFrame() error { return nil }

// WritePNG dumps the current canvas as a PNG using stdlib image/png.
func (s *SoftwareBackend) WritePNG(w io.Writer) error {
	if s.c == nil {
		return fmt.Errorf("%w: software backend not initialized", ErrBackend)
	}
	return s.c.writePNG(w)
}

func (s *SoftwareBackend) Canvas() Canvas {
	if s.c == nil {
		return nil
	}
	return s.c
}

func (s *SoftwareBackend) Present() error {
	if s.c == nil {
		return fmt.Errorf("%w: software backend not initialized", ErrBackend)
	}
	packPixels(s.mem, s.stride, s.c.pix, s.c.w, s.c.h, s.var_)
	s.p.Wait()
	return nil
}

func (s *SoftwareBackend) Shutdown() error {
	var first error
	if s.ttyOK && s.tty != nil {
		if err := ioctl(s.tty.Fd(), kdSETMODE, kdTEXT); err != nil {
			first = fmt.Errorf("restore KD_TEXT: %w", err)
		}
		s.ttyOK = false
	}
	if s.tty != nil {
		s.tty.Close()
		s.tty = nil
	}
	if s.mem != nil {
		syscall.Munmap(s.mem)
		s.mem = nil
	}
	if s.fb != nil {
		s.fb.Close()
		s.fb = nil
	}
	return first
}

func ioctl(fd, req, arg uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}

// packPixels converts the canvas RGBA8 buffer into the framebuffer's pixel
// format using the red/green/blue bitfields from fb_var_screeninfo. It is
// pure (no device) so tests can exercise every supported layout.
func packPixels(dst []byte, dstStride int, src []byte, w, h int, vi fbVarInfo) {
	bpp := int(vi.BitsPerPixel)
	bytes := bpp / 8
	for y := 0; y < h; y++ {
		so := y * w * 4
		do := y * dstStride
		for x := 0; x < w; x++ {
			r := src[so+x*4+0]
			g := src[so+x*4+1]
			b := src[so+x*4+2]
			v := packChannel(vi.Red, r) | packChannel(vi.Green, g) | packChannel(vi.Blue, b)
			o := do + x*bytes
			for i := 0; i < bytes && o+i < len(dst); i++ {
				dst[o+i] = byte(v >> (8 * i))
			}
		}
	}
}

func packChannel(bf fbBitfield, c uint8) uint32 {
	if bf.Length == 0 {
		return 0
	}
	v := uint32(c)
	if bf.Length < 8 {
		v >>= 8 - bf.Length
	}
	return v << bf.Offset
}
