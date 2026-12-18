package main

// render-provisioning is remotectl's one print-only verb. It renders the device
// provisioning payload (account spec, sudoers allowlist, sshd policy, the
// forced-command authorized_keys line and ssh-control.sh) plus the device
// unit to stdout and does nothing else: no device contact, no file write, no
// service action. The payload text comes from the same
// remote.RenderProvisioning/remote.RenderUnit the bundle assembles from, so the
// preview IS the payload — verbatim and deterministic.
//
// The input is one JSON spec file (this render boundary's closed shape).
// Unknown fields, duplicate keys at any depth, trailing data and values
// outside their registered shapes are refused BEFORE any byte is written to
// stdout (the fixed-verb refusal discipline: refusal exits 2).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nextark/mg3-core/installer/devices/remote"
)

// renderSpec is the closed input shape of render-provisioning: exactly the
// two renderable payloads and nothing else.
type renderSpec struct {
	Provisioning provisioningSpec `json:"provisioning"`
	Unit         unitSpec         `json:"unit"`
}

// provisioningSpec mirrors remote.ProvisioningInput's parameterisation.
type provisioningSpec struct {
	ControlUser      string   `json:"control_user"`
	ControlHome      string   `json:"control_home"`
	Root             string   `json:"root"`
	FromAddr         string   `json:"from_addr"`
	Profiles         []string `json:"profiles"`
	AuthorizedKeyPub string   `json:"authorized_key_pub"`
}

// unitSpec mirrors remote.UnitInput's parameterisation; the optional stock-binary
// pin is the shared Artifact pair (path + whole-file sha256).
type unitSpec struct {
	UnitName    string           `json:"unit_name"`
	Root        string           `json:"root"`
	User        string           `json:"user"`
	Group       string           `json:"group"`
	WorkingDir  string           `json:"working_dir"`
	KVDirName   string           `json:"kv_dir_name"`
	StockBinary *remote.Artifact `json:"stock_binary"`
}

// runRenderProvisioning renders the payload named by the spec file. Every
// input failure is a refusal (exit 2) with stdout left untouched; only a
// stdout write failure is a run failure (exit 1).
func runRenderProvisioning(specPath string, out, errw io.Writer) int {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(errw, "render-provisioning: cannot read spec %s: %v\n", specPath, err)
		return exitRefused
	}
	text, err := renderPayload(raw)
	if err != nil {
		fmt.Fprintf(errw, "render-provisioning: %v\n", err)
		return exitRefused
	}
	if _, err := io.WriteString(out, text); err != nil {
		fmt.Fprintln(errw, err)
		return exitFailed
	}
	return exitOK
}

// renderPayload validates the spec body and renders every payload file in
// its fixed section order: account, sudoers, sshd-policy, authorized_keys,
// ssh-control.sh, then the device unit. Each section body is the file's
// exact bytes; the section header and blank line are separators, not file
// content.
func renderPayload(raw []byte) (string, error) {
	if err := rejectDuplicateSpecKeys(raw); err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec renderSpec
	if err := dec.Decode(&spec); err != nil {
		return "", fmt.Errorf("spec: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("spec: trailing data after the JSON object")
	}
	prov, err := remote.RenderProvisioning(remote.ProvisioningInput{
		ControlUser:      spec.Provisioning.ControlUser,
		ControlHome:      spec.Provisioning.ControlHome,
		Root:             spec.Provisioning.Root,
		FromAddr:         spec.Provisioning.FromAddr,
		Profiles:         spec.Provisioning.Profiles,
		AuthorizedKeyPub: spec.Provisioning.AuthorizedKeyPub,
	})
	if err != nil {
		return "", fmt.Errorf("spec.provisioning: %w", err)
	}
	unit, err := remote.RenderUnit(remote.UnitInput{
		UnitName:    spec.Unit.UnitName,
		Root:        spec.Unit.Root,
		User:        spec.Unit.User,
		Group:       spec.Unit.Group,
		WorkingDir:  spec.Unit.WorkingDir,
		KVDirName:   spec.Unit.KVDirName,
		StockBinary: spec.Unit.StockBinary,
	})
	if err != nil {
		return "", fmt.Errorf("spec.unit: %w", err)
	}
	sections := []struct{ label, body string }{
		{"account", fmt.Sprintf("name=%s\nhome=%s\nshell=%s\n",
			prov.Account.Name, prov.Account.Home, prov.Account.Shell)},
		{"sudoers", prov.Sudoers},
		{"sshd-policy", prov.SSHDPolicy},
		{"authorized_keys", prov.AuthorizedKeys},
		{"ssh-control.sh", prov.SSHControlScript},
		{"runtime.service", string(unit)},
	}
	var b strings.Builder
	for _, s := range sections {
		fmt.Fprintf(&b, "=== %s ===\n", s.label)
		b.WriteString(s.body)
		if !strings.HasSuffix(s.body, "\n") {
			b.WriteByte('\n')
		}
		b.WriteByte('\n') // one blank line after every section body
	}
	return b.String(), nil
}

// rejectDuplicateSpecKeys is the registry parse's duplicate-key rule
// (profile.go's rejectDuplicateJSONKeys) at this boundary too: encoding/json
// would silently last-win, and a duplicated provisioning key is exactly the
// copy-paste failure class this render must refuse by name.
func rejectDuplicateSpecKeys(raw []byte) error {
	return rejectDuplicateKeysIn(json.NewDecoder(bytes.NewReader(raw)), "spec")
}

func rejectDuplicateKeysIn(dec *json.Decoder, field string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: must be a JSON value: %w", field, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // scalar: nothing nested to check
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%s: invalid object: %w", field, err)
			}
			key, _ := keyTok.(string)
			if seen[key] {
				return fmt.Errorf("%s: contains a duplicate key %q", field, key)
			}
			seen[key] = true
			if err := rejectDuplicateKeysIn(dec, field+"."+key); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing '}'
			return fmt.Errorf("%s: invalid object: %w", field, err)
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := rejectDuplicateKeysIn(dec, fmt.Sprintf("%s[%d]", field, i)); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // closing ']'
			return fmt.Errorf("%s: invalid array: %w", field, err)
		}
	}
	return nil
}
