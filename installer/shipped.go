// Package installer carries the installer's SHIPPED data: this host's site
// declarations (site.toml) and the unit skeletons, compiled into mg3-install
// exactly like the unit table (units.ShippedTable) — a deployed installer must
// render the table, site and skeletons it was built against, never whatever
// happens to sit next to the binary at run time. Rendering itself is
// installer/render's; this package only holds the bytes and decodes them
// through the one decoder (units.ParseSite).
package installer

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"

	"github.com/nextark/mg3-core/installer/units"
)

//go:embed site.toml
var shippedSite []byte

//go:embed units/skeletons/*.service
var shippedSkeletons embed.FS

// ShippedSite decodes the compiled-in site.toml. Gaps name the file exactly as
// the on-disk loader does, so the shipped copy is never weaker than a file.
func ShippedSite() (*units.Site, []units.Gap) {
	return units.ParseSite(shippedSite, "site.toml")
}

// ShippedSkeletons returns every compiled-in unit skeleton keyed by its unit
// name (the file name). The map is a copy; callers may keep it.
func ShippedSkeletons() (map[string]string, error) {
	entries, err := fs.ReadDir(shippedSkeletons, "units/skeletons")
	if err != nil {
		return nil, fmt.Errorf("installer: cannot read compiled-in skeletons: %w", err)
	}
	out := make(map[string]string, len(entries))
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		data, err := shippedSkeletons.ReadFile("units/skeletons/" + name)
		if err != nil {
			return nil, fmt.Errorf("installer: cannot read compiled-in skeleton %q: %w", name, err)
		}
		out[name] = string(data)
	}
	return out, nil
}
