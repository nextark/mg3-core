package main

// Tests for render-provisioning: the fixed-verb refusal discipline (every
// input failure exits 2 with stdout untouched and no channel request), the
// exact verbatim payload (bound to the library's own render output), and the
// valid-empty versus missing-input distinctions.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam (typed client)
	"github.com/nextark/mg3-core/installer/devices/remote"
)

// specStockSha is any well-formed whole-file sha256 pin for fixtures.
const specStockSha = "1111111111111111111111111111111111111111111111111111111111111111"

// specFixtureKey is the repo's fixture-shaped dedicated service public key
// (bundle_test.go): valid shape, not real key material.
const specFixtureKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFixtureKeyMaterialOnly0000000000000000000000 control@x3"

type specParts struct {
	user, home, root, from, profiles, key, unitName, stock string
}

func validParts() specParts {
	return specParts{
		user:     "mg3-remote-control",
		home:     "/var/lib/mg3-remote-control",
		root:     "/usr/local/libexec/mg3-remote",
		from:     "192.0.2.203",
		profiles: `"beta-q8_0", "beta-q4_km"`,
		key:      specFixtureKey,
		unitName: "mg3-remote-model.service",
		stock:    `{"path": "/usr/bin/llama-server", "sha256": "` + specStockSha + `"}`,
	}
}

func (p specParts) json() string {
	return fmt.Sprintf(`{
  "provisioning": {
    "control_user": %q,
    "control_home": %q,
    "root": %q,
    "from_addr": %q,
    "profiles": [%s],
    "authorized_key_pub": %q
  },
  "unit": {
    "unit_name": %q,
    "root": %q,
    "user": "llama",
    "group": "llama",
    "working_dir": "/var/lib/llama",
    "kv_dir_name": "mg3-remote-kv",
    "stock_binary": %s
  }
}`, p.user, p.home, p.root, p.from, p.profiles, p.key, p.unitName, p.root, p.stock)
}

func writeSpec(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runRender(t *testing.T, args ...string) (int, string, string, []string) {
	t.Helper()
	f := &fakeChannel{}
	var out, errw bytes.Buffer
	code := run(seam.Client{Ch: f}, args, &out, &errw)
	return code, out.String(), errw.String(), f.lines
}

// TestRenderProvisioningRefusesBeforeRendering: every bad input — arity, an
// unreadable spec, malformed or closed-shape-violating JSON, and each value
// outside its registered shape — exits 2, prints nothing on stdout and never
// reaches the control channel.
func TestRenderProvisioningRefusesBeforeRendering(t *testing.T) {
	bad := validParts()
	bad.user = "Bad Root"
	badRoot := validParts()
	badRoot.root = "usr/local/libexec/mg3-remote"
	badFrom := validParts()
	badFrom.from = "remote.example.com"
	badKey := validParts()
	badKey.key = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQ deadbeef"
	badProfile := validParts()
	badProfile.profiles = `"beta", "bad;reboot"`
	badUnit := validParts()
	badUnit.unitName = "mg3-remote-model" // no .service suffix
	badStock := validParts()
	badStock.stock = `{"path": "/usr/bin/llama-server", "sha256": "deadbeef"}`

	cases := []struct {
		name string
		args []string
	}{
		{"no verb", nil},
		{"unknown verb", []string{"unknown"}},
		{"render without spec path", []string{"render-provisioning"}},
		{"render with two spec paths", []string{"render-provisioning", "a", "b"}},
		{"render with unreadable spec", []string{"render-provisioning", "/no/such/spec.json"}},
	}
	mustRefuse := map[string]string{
		"malformed JSON":          `{"provisioning": `,
		"trailing data":           validParts().json() + "\n{}",
		"unknown field":           strings.Replace(validParts().json(), `"unit": {`, "\"bogus\": 1,\n  \"unit\": {", 1),
		"duplicate top key":       strings.Replace(validParts().json(), `"unit": {`, "\"provisioning\": {\"control_user\": \"x\"},\n  \"unit\": {", 1),
		"duplicate nested key":    strings.Replace(validParts().json(), `"control_user": "mg3-remote-control"`, "\"control_user\": \"mg3-remote-control\",\n    \"control_user\": \"mg3-remote-control\"", 1),
		"empty spec":              `{}`,
		"bad control user":        bad.json(),
		"non-absolute root":       badRoot.json(),
		"bad from address":        badFrom.json(),
		"wrong key type":          badKey.json(),
		"unsafe profile name":     badProfile.json(),
		"unit name sans .service": badUnit.json(),
		"short stock digest":      badStock.json(),
	}

	for _, tc := range cases {
		code, out, _, lines := runRender(t, tc.args...)
		if code != exitRefused {
			t.Errorf("%s: exited %d, want %d", tc.name, code, exitRefused)
		}
		if out != "" {
			t.Errorf("%s: printed to stdout before refusal: %q", tc.name, out)
		}
		if len(lines) != 0 {
			t.Errorf("%s: reached the device: %v", tc.name, lines)
		}
	}
	for name, body := range mustRefuse {
		code, out, _, lines := runRender(t, "render-provisioning", writeSpec(t, body))
		if code != exitRefused {
			t.Errorf("%s: exited %d, want %d", name, code, exitRefused)
		}
		if out != "" {
			t.Errorf("%s: printed to stdout before refusal: %q", name, out)
		}
		if len(lines) != 0 {
			t.Errorf("%s: reached the device: %v", name, lines)
		}
	}
}

// TestRenderProvisioningPrintsEveryFileVerbatim: the payload is exactly the
// library's own render output, in the fixed section order, with the channel
// untouched — the preview IS the payload.
func TestRenderProvisioningPrintsEveryFileVerbatim(t *testing.T) {
	p := validParts()
	prov, err := remote.RenderProvisioning(remote.ProvisioningInput{
		ControlUser:      p.user,
		ControlHome:      p.home,
		Root:             p.root,
		FromAddr:         p.from,
		Profiles:         []string{"beta-q8_0", "beta-q4_km"},
		AuthorizedKeyPub: p.key,
	})
	if err != nil {
		t.Fatalf("library provisioning render refused: %v", err)
	}
	stock := remote.Artifact{Path: "/usr/bin/llama-server", Sha256: specStockSha}
	unit, err := remote.RenderUnit(remote.UnitInput{
		UnitName: p.unitName, Root: p.root, User: "llama", Group: "llama",
		WorkingDir: "/var/lib/llama", KVDirName: "mg3-remote-kv", StockBinary: &stock,
	})
	if err != nil {
		t.Fatalf("library unit render refused: %v", err)
	}
	want := "=== account ===\n" + fmt.Sprintf("name=%s\nhome=%s\nshell=%s\n", prov.Account.Name, prov.Account.Home, prov.Account.Shell) + "\n" +
		"=== sudoers ===\n" + prov.Sudoers + "\n" +
		"=== sshd-policy ===\n" + prov.SSHDPolicy + "\n" +
		"=== authorized_keys ===\n" + prov.AuthorizedKeys + "\n" +
		"=== ssh-control.sh ===\n" + prov.SSHControlScript + "\n" +
		"=== runtime.service ===\n" + string(unit) + "\n"

	code, out, errw, lines := runRender(t, "render-provisioning", writeSpec(t, p.json()))
	if code != exitOK {
		t.Fatalf("exited %d: %s", code, errw)
	}
	if len(lines) != 0 {
		t.Fatalf("render-provisioning reached the device: %v", lines)
	}
	if out != want {
		t.Errorf("payload differs from the library render\n got:\n%s\nwant:\n%s", out, want)
	}
	// Every file body is present verbatim; the section order is fixed.
	prev := -1
	for _, label := range []string{"account", "sudoers", "sshd-policy", "authorized_keys", "ssh-control.sh", "runtime.service"} {
		idx := strings.Index(out, "=== "+label+" ===\n")
		if idx < 0 {
			t.Errorf("payload lost section %q", label)
			continue
		}
		if idx < prev {
			t.Errorf("section %q out of fixed order", label)
		}
		prev = idx
	}
	for _, body := range []string{prov.Sudoers, prov.SSHDPolicy, prov.AuthorizedKeys, prov.SSHControlScript, string(unit)} {
		if !strings.Contains(out, body) {
			t.Errorf("payload does not carry the file body verbatim:\n%s", body)
		}
	}
}

// TestRenderProvisioningDeterministic: the same spec renders byte-identical
// output (the operator preview must be reproducible).
func TestRenderProvisioningDeterministic(t *testing.T) {
	path := writeSpec(t, validParts().json())
	code1, out1, _, _ := runRender(t, "render-provisioning", path)
	code2, out2, _, _ := runRender(t, "render-provisioning", path)
	if code1 != exitOK || code2 != exitOK {
		t.Fatalf("exited %d and %d, want %d", code1, code2, exitOK)
	}
	if out1 != out2 {
		t.Errorf("render is not deterministic:\n%q\n%q", out1, out2)
	}
}

// TestRenderProvisioningValidEmptyProfiles: a declared-but-empty profile list
// and a missing profiles key both render the four base action lines and no
// select line (valid-empty equals missing at this boundary — the library
// enumerates select lines per registered name).
func TestRenderProvisioningValidEmptyProfiles(t *testing.T) {
	empty := validParts()
	empty.profiles = ""
	missing := strings.Replace(validParts().json(),
		"    \"profiles\": ["+validParts().profiles+"],\n", "", 1)

	code, outEmpty, errw, _ := runRender(t, "render-provisioning", writeSpec(t, empty.json()))
	if code != exitOK {
		t.Fatalf("empty profiles: exited %d: %s", code, errw)
	}
	code, outMissing, errw, _ := runRender(t, "render-provisioning", writeSpec(t, missing))
	if code != exitOK {
		t.Fatalf("missing profiles: exited %d: %s", code, errw)
	}
	if outEmpty != outMissing {
		t.Errorf("valid-empty and missing profiles render differently")
	}
	for _, base := range []string{"GET /lifecycle", "GET /status", "POST /control/start", "POST /control/stop"} {
		if !strings.Contains(outEmpty, base) {
			t.Errorf("payload lost base action %q", base)
		}
	}
	if strings.Contains(outEmpty, "/control/select/") {
		t.Errorf("payload invents a select line with no registered profile:\n%s", outEmpty)
	}
}

// TestDeviceVerb: only render-provisioning runs without the control endpoint.
func TestDeviceVerb(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"status"}, true},
		{[]string{"select", "beta"}, true},
		{[]string{"render-provisioning"}, false},
		{[]string{"render-provisioning", "spec.json"}, false},
	}
	for _, tc := range cases {
		if got := deviceVerb(tc.args); got != tc.want {
			t.Errorf("deviceVerb(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}
