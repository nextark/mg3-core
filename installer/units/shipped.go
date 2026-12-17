package units

import _ "embed"

// The one unit table, compiled into the binaries that must enforce it. The
// mgctl permissioned set (INV-installer-5) comes from this file at build
// time, so a deployed mgctl cannot drift from the table it was built against:
// the set is fixed and enumerated, not read from wherever the binary happens
// to be installed.
//
//go:embed manifest.json
var shippedManifest []byte

// ShippedTable strictly decodes the embedded unit table. It holds the same
// discipline as LoadTable: an unknown row field is a gap, never ignored.
func ShippedTable() (*Table, []Gap) {
	return decodeTable(shippedManifest, fileTable)
}
