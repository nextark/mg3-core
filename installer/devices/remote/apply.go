package remote

import (
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// The apply orchestration (P6): RenderRootScript renders THE root script —
// the one operator-run artifact that upgrades the device's previous
// Python control pack to the Go pack in place (swap on :9096). Everything
// the script writes is pinned by whole-file sha256; every embedded payload
// self-checks against its pin before install; the pre-install state must be
// the REVIEWED baseline (the deployed pack's pinned originals) or the
// already-installed target (idempotent re-run) — anything else aborts before
// the first write.
//
// This file RENDERS AND VALIDATES only (the package's standing rule: nothing
// here installs anything). The script is run by the operator as root on the
// device; the device-side unit swap runs the reviewed remote.SwapUnit + Backup
// transactions through the `remote-runtime install-unit` verb
// (device.InstallUnit), so the transactional half is never reimplemented in
// shell.

// Deployed is the GENERIC example deployed identity the renders draw from
// (the deployed values are registry/config data a deployment supplies and
// never ship). remote-runtime's device config and every rendered artifact
// draw from here — one source, no drift.
const (
	DeployedRoot         = "/usr/local/libexec/mg3-remote"
	DeployedUnitName     = "mg3-remote-model.service"
	DeployedUnitPath     = "/etc/systemd/system/" + DeployedUnitName
	DeployedControlUser  = "mg3-remote-control"
	DeployedControlHome  = "/var/lib/mg3-remote-control"
	DeployedFromAddr     = "192.0.2.203"
	DeployedServiceUser  = "llama"
	DeployedServiceGroup = "llama"
	DeployedWorkingDir   = "/var/lib/llama"
	DeployedKVDirName    = "mg3-remote-kv"
	DeployedSelection    = "/var/lib/mg3-remote/selected.json"
	DeployedBackupDir    = "/var/lib/mg3-remote/backups/remote-pack"
	DeployedModelRoot    = "/var/lib/mg3-remote/models"
	DeployedSudoersPath  = "/etc/sudoers.d/94-mg3-remote-model-control"
	DeployedSSHDPolicy   = "/etc/ssh/sshd_config.d/91-mg3-remote-control.conf"
	DeployedStockBinary  = "/usr/bin/llama-server"
	DeployedStaticDest   = DeployedRoot + "/bin/llama-server"
	DeployedPort         = 9096
	// DeployedControlPort is the device's control sshd port — distinct from
	// DeployedPort, the llama-server serving port. The reviewed transport
	// pins it at 19322; it is part of the reviewed deployed identity above,
	// so callers (remotectl's flag default, the execution composition's
	// client) draw it from here and cannot wire the serving port into the
	// ssh channel.
	DeployedControlPort = 19322
)

// OriginalPin is one reviewed pre-install baseline entry: the live file's
// path and its pinned whole-file sha256. The script's preflight accepts a
// live file equal to this pin OR to the to-be-installed target digest (the
// idempotent re-run; computed from the rendered targets, never declared
// twice). A file with no render-time pin (SHA == "") is BOOKED LIVE at
// install time only (the root-only sudoers file) and named as such.
type OriginalPin struct {
	Name string // backup booking name, e.g. "root-profiles.json.original"
	Path string
	SHA  string // reviewed baseline digest ("" = book live, no pin)
}

// DeployedOriginals is the reviewed pre-upgrade baseline (the example
// deployment's pinned originals): the exact pre-install state the root
// script accepts before its first write.
func DeployedOriginals() []OriginalPin {
	return []OriginalPin{
		{Name: "unit.service.original", Path: DeployedUnitPath,
			SHA: "7b2d67545c6e7b1316568c9df9f7a329cb5090975cb90bc45e7bd4ac7bd3cf55"},
		{Name: "root-runtime.py.original", Path: DeployedRoot + "/runtime.py",
			SHA: "b600abaa3a63c385511d5257f1bc6de6341d0d22041616b05c5082a217b5096c"},
		{Name: "root-profiles.json.original", Path: DeployedRoot + "/profiles.json",
			SHA: "847ec5b225a6b705f6edf2f0a913ab88ebbb5f9a104a488dcfea2a7a999fb6dc"},
		{Name: "root-ssh-control.sh.original", Path: DeployedRoot + "/ssh-control.sh",
			SHA: "ed72570e3e46f467abbbc717b979a1d889bd9b2eb2dd99cf7b86f06cc91eb209"},
		{Name: "sudoers.94-mg3-remote-model-control.original", Path: DeployedSudoersPath, SHA: ""},
		{Name: "control.authorized_keys.original", Path: DeployedControlHome + "/.ssh/authorized_keys",
			SHA: "44decf6fd398a7c01acacf490478d8b726164711b555e6f760bfb1bd5ec20b66"},
	}
}

// InstallRow is one model-artifact install: a staged source on the device to
// a pinned destination under the model root (the staged model set needs
// only whole-file verification at install).
type InstallRow struct {
	Source string
	Dest   string
}

// ApplyInput parameterises the root-script render. Every interpolated value
// is validated before a byte is written (the render boundary's own text
// protection): protected absolute paths, 64-lowercase-hex pins, registered
// profile names, and a validated authorized_keys public key.
type ApplyInput struct {
	// Anchor is the registered anchor profile (the slot `model` identity,
	// INV-execution-12 rule 4's idle-return target).
	Anchor string
	// Profiles is the registered profile set (the registry parse's shape).
	Profiles Profiles
	// Install is the model-artifact install table (staged -> destination).
	Install []InstallRow
	// StagingRoot bounds every install source (the sanctioned staging tree).
	StagingRoot string
	// StaticSource is the device-side path of the rebuilt static llama-server
	// (staged from the build tree); StaticDest/StaticSHA its pinned install.
	StaticSource string
	StaticDest   string
	StaticSHA    string
	// StockBinary is the unit's default stock-binary pin.
	StockBinary Artifact
	// AuthorizedKeyPub is the dedicated control keypair's public key
	// (generated at apply time into the site secrets home, never in the repo).
	AuthorizedKeyPub string
	// PayloadDir is the device-side staged payload directory holding the
	// built remote-runtime binary; RemoteRuntimeSHA is its pinned install hash
	// (verify_pin remote-runtime at the script's self-check boundary).
	PayloadDir       string
	RemoteRuntimeSHA string
	// Originals are the reviewed pre-install baseline pins.
	Originals []OriginalPin
}

// renderTarget is one embedded payload: exact file bytes plus the pin the
// script self-checks before install.
type renderTarget struct {
	name    string
	tag     string
	mode    string
	content string
	sha     string
}

var shellNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// RenderRootScript renders the root script and validates it end to end:
// every interpolated value's shape, the profile/install-table consistency
// (INV-config-14's per-artifact pin discipline at the install boundary), the
// embedded payload pins, and `bash -n` over the rendered script. The result
// is deterministic: the same input renders byte-identical output, so the
// script's own sha256 means one thing.
func RenderRootScript(in ApplyInput) ([]byte, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	prov, unit, profilesJSON, targets, err := in.renderArtifacts()
	if err != nil {
		return nil, err
	}
	_ = prov
	_, _ = unit, profilesJSON // rendered artifacts travel inside targets
	script := buildScript(in, targets)
	if err := ValidateBashScript(script); err != nil {
		return nil, err
	}
	return []byte(script), nil
}

// validate checks every input shape and the install/registry consistency.
func (in ApplyInput) validate() error {
	if !ProfileNameRE.MatchString(in.Anchor) {
		return fmt.Errorf("apply: anchor profile name %q is outside the registered identity shape", in.Anchor)
	}
	if err := in.Profiles.Validate(); err != nil {
		return err
	}
	if _, ok := in.Profiles[in.Anchor]; !ok {
		names := sortedNames(in.Profiles)
		return fmt.Errorf("apply: anchor profile %q is not registered (registered: %v)", in.Anchor, names)
	}
	for _, p := range []string{in.StagingRoot, in.StaticSource, in.StaticDest, in.PayloadDir} {
		if !absolutePathRE.MatchString(p) {
			return fmt.Errorf("apply: path %q is not a protected absolute path", p)
		}
	}
	if !hex64RE.MatchString(in.StaticSHA) {
		return fmt.Errorf("apply: static binary pin %q is not a whole-file sha256", in.StaticSHA)
	}
	if !hex64RE.MatchString(in.RemoteRuntimeSHA) {
		return fmt.Errorf("apply: remote-runtime payload pin %q is not a whole-file sha256", in.RemoteRuntimeSHA)
	}
	if !strings.HasPrefix(in.StaticSource, in.StagingRoot) {
		// The static binary's own tree is its own sanctioned root; a source
		// outside the two named roots is refused by name.
		if !strings.HasPrefix(in.StaticSource, "/home/") {
			return fmt.Errorf("apply: static binary source %q is outside the sanctioned staging roots", in.StaticSource)
		}
	}
	if err := ValidateAuthorizedKey(in.AuthorizedKeyPub); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	// Every profile must be servable by the artifacts this apply installs:
	// its declared binary is the one pinned static binary (or absent, in
	// which case the stock pin must be recorded), and its model/mmproj
	// destinations are covered by the install table exactly once.
	dests := map[string]string{}
	for i, row := range in.Install {
		if !absolutePathRE.MatchString(row.Source) || !absolutePathRE.MatchString(row.Dest) {
			return fmt.Errorf("apply: install row %d carries a non-protected path (%q -> %q)", i, row.Source, row.Dest)
		}
		if !strings.HasPrefix(row.Source, in.StagingRoot) {
			return fmt.Errorf("apply: install row %d source %q is outside the staging root %s", i, row.Source, in.StagingRoot)
		}
		if prev, dup := dests[row.Dest]; dup {
			return fmt.Errorf("apply: install destination %s is declared twice (sources %s and %s)", row.Dest, prev, row.Source)
		}
		dests[row.Dest] = row.Source
	}
	covered := map[string]bool{}
	for _, name := range sortedNames(in.Profiles) {
		p := in.Profiles[name]
		if p.Binary != nil {
			if p.Binary.Path != in.StaticDest || p.Binary.Sha256 != in.StaticSHA {
				return fmt.Errorf("apply: profile %q declares binary %s (%s); this apply provisions exactly %s (%s)",
					name, p.Binary.Path, p.Binary.Sha256, in.StaticDest, in.StaticSHA)
			}
		} else if in.StockBinary.Path == "" || !hex64RE.MatchString(in.StockBinary.Sha256) {
			return fmt.Errorf("apply: profile %q has no declared binary and no stock-binary pin is recorded", name)
		}
		if name != in.Anchor {
			if _, ok := dests[p.Model]; !ok {
				return fmt.Errorf("apply: model artifact %s (profile %q) has no install row", p.Model, name)
			}
			covered[p.Model] = true
		}
		if p.MMProj != nil {
			if _, ok := dests[p.MMProj.Path]; !ok {
				return fmt.Errorf("apply: mmproj artifact %s (profile %q) has no install row", p.MMProj.Path, name)
			}
			covered[p.MMProj.Path] = true
		}
	}
	for _, row := range in.Install {
		if !covered[row.Dest] {
			return fmt.Errorf("apply: install row destination %s names no registered profile artifact", row.Dest)
		}
	}
	// Reviewed-baseline pins: names are shell-safe booking names, paths are
	// protected, pins are whole-file sha256 (or the named empty-pin booking).
	seen := map[string]bool{}
	for _, o := range in.Originals {
		if !shellNameRE.MatchString(o.Name) {
			return fmt.Errorf("apply: original booking name %q is not shell-safe", o.Name)
		}
		if seen[o.Name] {
			return fmt.Errorf("apply: original booking name %q is declared twice", o.Name)
		}
		seen[o.Name] = true
		if !absolutePathRE.MatchString(o.Path) {
			return fmt.Errorf("apply: original %s path %q is not a protected absolute path", o.Name, o.Path)
		}
		if o.SHA != "" && !hex64RE.MatchString(o.SHA) {
			return fmt.Errorf("apply: original %s pin %q is not a whole-file sha256", o.Name, o.SHA)
		}
	}
	return nil
}

// renderArtifacts renders the provisioning set, the device unit and the
// device profiles.json from the one registered profile set, and returns the
// embedded targets (each with the pin the script self-checks).
func (in ApplyInput) renderArtifacts() (Provisioning, string, string, []renderTarget, error) {
	names := make([]string, 0, len(in.Profiles))
	for name := range in.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	prov, err := RenderProvisioning(ProvisioningInput{
		ControlUser:      DeployedControlUser,
		ControlHome:      DeployedControlHome,
		Root:             DeployedRoot,
		FromAddr:         DeployedFromAddr,
		Profiles:         names,
		AuthorizedKeyPub: in.AuthorizedKeyPub,
	})
	if err != nil {
		return Provisioning{}, "", "", nil, fmt.Errorf("apply: provisioning: %w", err)
	}
	stock := (*Artifact)(nil)
	if in.StockBinary.Path != "" {
		s := in.StockBinary
		stock = &s
	}
	unitBytes, err := RenderUnit(UnitInput{
		UnitName:    DeployedUnitName,
		Root:        DeployedRoot,
		User:        DeployedServiceUser,
		Group:       DeployedServiceGroup,
		WorkingDir:  DeployedWorkingDir,
		KVDirName:   DeployedKVDirName,
		StockBinary: stock,
	})
	if err != nil {
		return Provisioning{}, "", "", nil, fmt.Errorf("apply: unit: %w", err)
	}
	profilesJSON, err := in.Profiles.Render()
	if err != nil {
		return Provisioning{}, "", "", nil, fmt.Errorf("apply: profiles.json: %w", err)
	}
	targets := []renderTarget{
		{name: "profiles.json", tag: "REMOTEEOF_profiles_json", mode: "0644", content: string(profilesJSON)},
		{name: "ssh-control.sh", tag: "REMOTEEOF_ssh_control", mode: "0755", content: prov.SSHControlScript},
		{name: "authorized_key.pub", tag: "REMOTEEOF_authorized_key_pub", mode: "0644", content: strings.TrimSuffix(in.AuthorizedKeyPub, "\n") + "\n"},
		{name: "authorized_keys", tag: "REMOTEEOF_authorized_keys", mode: "0644", content: prov.AuthorizedKeys},
		{name: "sudoers", tag: "REMOTEEOF_sudoers", mode: "0440", content: prov.Sudoers},
		{name: "sshd-policy", tag: "REMOTEEOF_sshd_policy", mode: "0644", content: prov.SSHDPolicy},
		{name: "runtime.service", tag: "REMOTEEOF_unit", mode: "0644", content: string(unitBytes)},
	}
	for i := range targets {
		if err := heredocSafe(targets[i].tag, targets[i].content); err != nil {
			return Provisioning{}, "", "", nil, fmt.Errorf("apply: %w", err)
		}
		targets[i].sha = sha256Hex([]byte(targets[i].content))
	}
	return prov, string(unitBytes), string(profilesJSON), targets, nil
}

// ValidateBashScript is `bash -n` over the rendered root script (syntax
// only, never execution — the ValidateScript discipline at the bash
// boundary; the script uses pipefail).
func ValidateBashScript(script string) error {
	cmd := exec.Command("/bin/bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("remote-apply.sh does not parse: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
