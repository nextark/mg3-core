// Package device is the remote device-side model controller: the device box's
// runtime, installed root-owned and serving as the model-service user. It owns
// the device's model-profile state: profiles.json and
// selected.json are device-owned state mutated only through this controller's
// atomic transitions; the model service is the device's own managed unit.
//
// Preserved semantics (the ported semantics): strict selected.json
// shape; physical-identity status (/proc cmdline + /props + /slots + unit
// identity); wait_ready's positive-readiness loop; atomic selection writes;
// KV slot save/restore receipts with tmpfs save path; refusal when busy;
// full rollback of a failed switch. Intentional differences: the serve argv
// executes a sha256-pinned binary — the profile's DECLARED `binary` pair, or
// for a stock-binary profile the install-time-pinned stock binary recorded in
// the device config at APPLY time — verified before every exec
// (INV-config-14: the device never execs an unpinned binary,
// /usr/bin/llama-server is never replaced on disk) — plus an optional --mmproj
// pair, and the KV receipts are returned typed rather than
// validated-and-discarded. The llama-server receipt decode is
// consumed-fields-strict / unknown-siblings-tolerant (see transition.go): the
// response schema is llama.cpp's, not ours.
//
// This package never dials anything but the device's own loopback model
// endpoint (config-declared port); control arrives over the ssh
// forced-command channel via Controller.Handle.
package device

import (
	"fmt"
	"time"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// Config is the device controller's typed configuration. The deployed values
// are registry/config data (the defaults here are generic examples); tests
// point every path at temporary directories.
type Config struct {
	// Unit is the managed model service name (identity-checked in Status).
	Unit string
	// UnitPath is the expected FragmentPath of that unit.
	UnitPath string
	// Root is the install root holding profiles.json
	// (/usr/local/libexec/mg3-remote).
	Root string
	// SelectionPath is the device-owned selection state
	// (/var/lib/mg3-remote/selected.json).
	SelectionPath string
	// KVDir is the llama-server --slot-save-path (the unit's tmpfs
	// RuntimeDirectory /run/mg3-remote-kv).
	KVDir string
	// Port is the model service's local port (the serve argv and the
	// loopback metadata endpoint; config-declared, never a literal).
	Port int
	// StockBinary is the install-time pin of the device's stock model binary
	// (path + whole-file sha256), recorded at APPLY time. A profile that
	// declares no `binary` pair is served by this stock binary; the pin is
	// verified immediately before every exec,
	// and the binary on disk is never replaced. Unset refuses stock profiles
	// by name — the device never execs an unpinned binary.
	StockBinary remote.Artifact
	// ReadyTimeout bounds WaitReady (the Python's 90s).
	ReadyTimeout time.Duration
	// PollInterval is WaitReady's poll period (the Python's 1s).
	PollInterval time.Duration
}

// Validate checks the config before the controller will act. The stock-binary
// pin is optional as config (a profile that declares its own binary never
// needs it) but must be a complete pin when recorded.
func (c Config) Validate() error {
	if c.Unit == "" || c.UnitPath == "" {
		return fmt.Errorf("device config: unit identity not set")
	}
	if c.Root == "" || c.SelectionPath == "" || c.KVDir == "" {
		return fmt.Errorf("device config: root/selection/kv paths not set")
	}
	if c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("device config: port %d out of range", c.Port)
	}
	if (c.StockBinary.Path == "") != (c.StockBinary.Sha256 == "") {
		return fmt.Errorf("device config: stock binary pin is a path+sha256 pair or absent")
	}
	if c.ReadyTimeout <= 0 || c.PollInterval <= 0 {
		return fmt.Errorf("device config: readiness clock not set")
	}
	return nil
}

// stockBinaryPinned reports whether the install-time stock-binary pin is
// recorded.
func (c Config) stockBinaryPinned() bool {
	return c.StockBinary.Path != "" && c.StockBinary.Sha256 != ""
}

// MetadataBase is the device-local model endpoint (loopback only).
func (c Config) MetadataBase() string {
	return "http://127.0.0.1:" + fmt.Sprint(c.Port)
}

// MetadataURL joins the loopback base with a metadata path.
func (c Config) MetadataURL(path string) string {
	return c.MetadataBase() + path
}
