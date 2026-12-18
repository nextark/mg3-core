package render

import (
	"errors"
)

// BackendConfig carries the display parameters a backend needs. Zero values
// mean "backend default".
type BackendConfig struct {
	Width, Height int     // memory/software canvas size; GPU uses its KMS mode
	TargetFPS     float64 // pacing for memory/software; 0 = unpaced (tests)
	DRMCard       string  // GPU: card device path
	FBDev         string  // software: framebuffer device
	TTY           string  // software: tty for KDSETMODE (best-effort)
	Logf          func(format string, args ...any)
}

// Backend is the only place the display mechanism appears (PLAN.md
// "Backend swap"). BeginFrame/Canvas/Present bracket one frame; Present
// blocks to pace the loop (vsync page flips on GPU, adaptive frame timer
// elsewhere — see Pacer).
type Backend interface {
	Init(cfg BackendConfig) error
	BeginFrame() error
	Canvas() Canvas
	Present() error
	Shutdown() error
}

// ErrBackend indicates the requested backend cannot run on this host.
var ErrBackend = errors.New("render: backend unavailable")
