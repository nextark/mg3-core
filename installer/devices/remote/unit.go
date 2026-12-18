package remote

import (
	"fmt"
	"strings"
)

// The device unit is rendered here — installer/ is the only place a systemd
// unit is ever rendered (INV-installer-2's renderer rule), and the device
// unit is rendered from the bundle, not from this host's unit table. The
// text is the reviewed unit shape with exactly one
// change: ExecStart runs the pinned Go controller binary
// (`remote-runtime serve`) instead of the retired python runtime.

// UnitInput parameterises the device unit render.
type UnitInput struct {
	// UnitName is the managed model service name (the device controller's
	// identity check; example: mg3-remote-model.service).
	UnitName string
	// Root is the device install root; ExecStart is <Root>/remote-runtime serve.
	Root string
	// User/Group run the model service (example: llama/llama).
	User  string
	Group string
	// WorkingDir is the service's working directory (/var/lib/llama).
	WorkingDir string
	// KVDirName is the tmpfs RuntimeDirectory name holding the llama-server
	// slot-save path (mg3-remote-kv).
	KVDirName string
	// StockBinary records the install-time stock-binary pin in the unit's
	// ExecStart ("the stock binary is pinned at install").
	// Nil leaves serve unpinned and stock profiles refuse by name — the
	// device never execs an unpinned binary.
	StockBinary *Artifact
}

// RenderUnit renders the device's managed unit deterministically.
func RenderUnit(in UnitInput) ([]byte, error) {
	if !strings.HasSuffix(in.UnitName, ".service") || strings.ContainsAny(in.UnitName, "\n\r\t ") {
		return nil, fmt.Errorf("unit name %q is not a plain service name", in.UnitName)
	}
	if !absolutePathRE.MatchString(in.Root) || !absolutePathRE.MatchString(in.WorkingDir) {
		return nil, fmt.Errorf("unit paths are not protected absolute paths")
	}
	if !accountNameRE.MatchString(in.User) || !accountNameRE.MatchString(in.Group) {
		return nil, fmt.Errorf("unit user/group outside the account shape")
	}
	if !ProfileNameRE.MatchString(in.KVDirName) {
		return nil, fmt.Errorf("runtime directory name %q is outside the identity shape", in.KVDirName)
	}
	exec := in.Root + `/remote-runtime serve`
	if in.StockBinary != nil {
		if !absolutePathRE.MatchString(in.StockBinary.Path) {
			return nil, fmt.Errorf("stock binary path %q cannot be named in the unit", in.StockBinary.Path)
		}
		if !hex64RE.MatchString(in.StockBinary.Sha256) {
			return nil, fmt.Errorf("stock binary pin %q is not a whole-file sha256", in.StockBinary.Sha256)
		}
		exec += " -stock-binary " + in.StockBinary.Path + " -stock-sha256 " + in.StockBinary.Sha256
	}
	text := `[Unit]
Description=MG3 remote selectable model profile
After=network.target

[Service]
Type=simple
User=` + in.User + `
Group=` + in.Group + `
WorkingDirectory=` + in.WorkingDir + `
RuntimeDirectory=` + in.KVDirName + `
RuntimeDirectoryMode=0700
RuntimeDirectoryPreserve=yes
ExecStart=` + exec + `
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`
	return []byte(text), nil
}
