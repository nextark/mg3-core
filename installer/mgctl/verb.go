package main

import (
	"strings"

	"github.com/nextark/mg3-core/installer/units"
)

// verb is one service-control action. Typed so control flow never switches on
// a raw string: a raw argument becomes a verb only through verbByArg.
type verb string

// The fixed, permissioned action set (INV-installer-5) — service control and
// nothing else. These four and no fifth.
const (
	verbStatus  verb = "status"
	verbStart   verb = "start"
	verbStop    verb = "stop"
	verbRestart verb = "restart"
)

// verbByArg is the one boundary conversion from raw argument to typed verb.
var verbByArg = map[string]verb{
	"status":  verbStatus,
	"start":   verbStart,
	"stop":    verbStop,
	"restart": verbRestart,
}

// installVerbs are mg3-install's verbs (install/uninstall/verify/render/
// apply-state). They are refused by name here — with the pointer to where
// they live — so asking mgctl for one is a precise error, never a silent
// unknown.
var installVerbs = map[string]bool{
	"install":     true,
	"uninstall":   true,
	"verify":      true,
	"render":      true,
	"apply-state": true,
}

// verbList renders the permissioned set for messages, from the one source of
// truth the sudoers profile is generated from.
func verbList() string {
	return strings.Join(units.ControlVerbs, "|")
}
