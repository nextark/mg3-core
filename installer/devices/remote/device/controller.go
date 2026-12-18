package device

import (
	"encoding/json"
	"fmt"
	"time"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam
	"github.com/nextark/mg3-core/installer/devices/remote"   // parent pack
)

// The device controller's seams. The live implementations (systemctl,
// loopback HTTP, /proc) live in real.go and are wired by the remote-runtime
// binary; tests inject fakes to reach every failure phase.

// System is the device's systemd surface: read-only show plus the two
// mutations a transition may perform (never enable/disable/daemon-reload —
// those are install-side).
type System interface {
	// Show returns the named properties of one `systemctl show` call.
	Show(unit string, props ...string) (map[string]string, error)
	// ShowValue returns one property with --value.
	ShowValue(unit, prop string) (string, error)
	Start(unit string) error
	Stop(unit string) error
}

// Meta is the device-local model endpoint (llama-server on loopback).
type Meta interface {
	Get(path string) (json.RawMessage, error)
	Post(path string, body any) (json.RawMessage, error)
	// PortOpen reports whether something is listening (the "unowned model
	// listener" check).
	PortOpen() (bool, error)
}

// Proc reads a process's argv (the physical-identity check).
type Proc interface {
	Cmdline(pid int) ([]string, error)
}

// Controller is the device-side model controller. Every field is injected:
// nothing here reaches the live device on its own.
type Controller struct {
	Cfg   Config
	Sys   System
	Meta  Meta
	Proc  Proc
	Exec  func(argv []string) error // serve() exec seam
	Sleep func(time.Duration)       // optional; defaults to time.Sleep
}

func (c *Controller) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

// binaryFor resolves the binary a profile is served by: its DECLARED pinned
// binary when the pair is present (INV-config-14), otherwise the
// install-time-pinned stock binary from the device config.
// A014 the device
// never execs an unpinned binary.
func (c *Controller) binaryFor(name string, def remote.Profile) (remote.Artifact, error) {
	if def.Binary != nil {
		return *def.Binary, nil
	}
	if !c.Cfg.stockBinaryPinned() {
		return remote.Artifact{}, fmt.Errorf("profile %q has no declared binary and the stock binary is not pinned in device config (apply-time)", name)
	}
	return c.Cfg.StockBinary, nil
}

// Action is one mutating lifecycle action (the typed port of
// transition(action)'s start|stop|select-<name>).
type Action struct {
	Kind    ActionKind
	Profile string // set only for ActSelect
}

// ActionKind discriminates a mutating action.
type ActionKind int

const (
	ActStart ActionKind = iota
	ActStop
	ActSelect
)

// String renders the action spelling (used in receipts and errors).
func (a Action) String() string {
	switch a.Kind {
	case ActStart:
		return "start"
	case ActStop:
		return "stop"
	default:
		return "select-" + a.Profile
	}
}

// TransitionResult is the typed result of one transition: the resulting
// status plus the KV receipts (nil where no save/restore happened).
type Result struct {
	Status    seam.Status
	KVSave    *seam.SaveReceipt
	KVRestore *seam.RestoreReceipt
}
