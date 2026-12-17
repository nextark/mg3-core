// Package validate is the installer's install-time validation entrypoint. It
// checks the unit table and site declarations against each other (units.Validate),
// the unit binaries the skeletons' ExecStart convention expects
// (UnitBinaryGaps), and the complete site-path inventory (siteInventoryGaps).
// The report is the contract's shape:
//
//	{"ok": false, "gaps": [{"file": "manifest.json", "gap": "..."}]}
//
// A gap names the exact file and the exact problem; a gap fails the install
// before anything is written (never a partial install).
//
// The registry semantics of a deployment's models/cards/personas are NOT
// checked here: that is core/config's job at boot (the kernel validates its own
// registry), and a kernel self-hoster may not have a full registry at install
// time. The installer's job is the table, the site and the binaries.
package validate

import (
	"github.com/nextark/mg3-core/installer/units"
)

// Result is the validation report: ok plus every gap found (ok is false iff at
// least one gap exists).
type Result struct {
	OK   bool        `json:"ok"`
	Gaps []units.Gap `json:"gaps"`
}

func result(gaps []units.Gap) Result {
	return Result{OK: len(gaps) == 0, Gaps: gaps}
}
