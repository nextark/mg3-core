package remote

import (
	"strings"
	"testing"
)

func fixtureProvisioning() Provisioning {
	out, err := RenderProvisioning(ProvisioningInput{
		ControlUser:      "mg3-remote-control",
		ControlHome:      "/var/lib/mg3-remote-control",
		Root:             "/usr/local/libexec/mg3-remote",
		FromAddr:         "192.0.2.203",
		Profiles:         []string{"alpha", "beta"},
		AuthorizedKeyPub: fixtureKey,
	})
	if err != nil {
		panic(err)
	}
	return out
}

// TestProvisioningEnumeratesExactActionAllowlist: the sudoers policy is one
// exact argv per request line — lifecycle, status, start, stop, and one
// select line per registered profile — with no wildcard and no fifth class
// (the reviewed install transaction's exact allowlist, per-profile).
func TestProvisioningEnumeratesExactActionAllowlist(t *testing.T) {
	p := fixtureProvisioning()
	want := []string{
		"/usr/local/libexec/mg3-remote/remote-runtime http GET /lifecycle",
		"/usr/local/libexec/mg3-remote/remote-runtime http GET /status",
		"/usr/local/libexec/mg3-remote/remote-runtime http POST /control/start",
		"/usr/local/libexec/mg3-remote/remote-runtime http POST /control/stop",
		"/usr/local/libexec/mg3-remote/remote-runtime http POST /control/select/beta",
		"/usr/local/libexec/mg3-remote/remote-runtime http POST /control/select/alpha",
	}
	for _, cmd := range want {
		if !strings.Contains(p.Sudoers, cmd) {
			t.Errorf("sudoers misses the exact argv %q", cmd)
		}
	}
	if strings.Contains(p.Sudoers, "*") {
		t.Errorf("sudoers carries a wildcard:\n%s", p.Sudoers)
	}
	if strings.Count(p.Sudoers, "NOPASSWD:") != 1 {
		t.Errorf("sudoers is not one allowlist line:\n%s", p.Sudoers)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("rendered provisioning does not validate: %v", err)
	}
}

// TestForcedCommandMapsRequestLines: ssh-control.sh maps exactly the closed
// request-line set to the sudoers argvs and refuses everything else with the
// ported exit 64.
func TestForcedCommandMapsRequestLines(t *testing.T) {
	p := fixtureProvisioning()
	if err := ValidateScript(p.SSHControlScript); err != nil {
		t.Fatalf("rendered script does not parse: %v", err)
	}
	for _, line := range ActionList([]string{"alpha", "beta"}) {
		if !strings.Contains(p.SSHControlScript, `"`+line+`"`) {
			t.Errorf("script misses request line %q", line)
		}
	}
	if !strings.Contains(p.SSHControlScript, "*) exit 64 ;;") {
		t.Errorf("script lacks the exit 64 refusal")
	}
	if strings.Contains(p.SSHControlScript, "python") {
		t.Errorf("script carries the retired python runtime")
	}
}

// TestProvisioningRefusesInjectionByName: profile names, account names and
// paths are interpolated into shell and sudoers text — a name outside the
// registered identity shape is refused before any text is rendered.
func TestProvisioningRefusesInjectionByName(t *testing.T) {
	base := ProvisioningInput{
		ControlUser:      "mg3-remote-control",
		ControlHome:      "/var/lib/mg3-remote-control",
		Root:             "/usr/local/libexec/mg3-remote",
		FromAddr:         "192.0.2.203",
		Profiles:         []string{"alpha"},
		AuthorizedKeyPub: fixtureKey,
	}
	for _, name := range []string{"alpha; reboot", "a b", `x"`, "x\ny", ""} {
		bad := base
		bad.Profiles = []string{name}
		if _, err := RenderProvisioning(bad); err == nil {
			t.Errorf("injection profile name %q rendered", name)
		}
	}
	bad := base
	bad.ControlUser = "root ALL=(root) NOPASSWD: ALL #"
	if _, err := RenderProvisioning(bad); err == nil {
		t.Errorf("injection account name rendered")
	}
	bad = base
	bad.Root = "/usr/local/libexec/mg3-remote /bin/sh"
	if _, err := RenderProvisioning(bad); err == nil {
		t.Errorf("injection root path rendered")
	}
	bad = base
	bad.FromAddr = "192.0.2.203,command=\"sh\""
	if _, err := RenderProvisioning(bad); err == nil {
		t.Errorf("injection ssh source rendered")
	}
}

func TestAuthorizedKeyShape(t *testing.T) {
	if err := ValidateAuthorizedKey(fixtureKey); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
	for _, bad := range []string{
		"ssh-rsa AAAA...",
		"ssh-ed25519 AAAA\nssh-ed25519 BBBB",
		"ssh-ed25519",
		"",
	} {
		if err := ValidateAuthorizedKey(bad); err == nil {
			t.Errorf("bad key %q accepted", bad)
		}
	}
}

func TestForcedCommandKeyLineIsRestricted(t *testing.T) {
	p := fixtureProvisioning()
	if !strings.Contains(p.AuthorizedKeys, `restrict,from="192.0.2.203"`) {
		t.Errorf("key line is not source-restricted: %q", p.AuthorizedKeys)
	}
	if !strings.Contains(p.AuthorizedKeys, `command="/usr/local/libexec/mg3-remote/ssh-control.sh"`) {
		t.Errorf("key line is not command-restricted: %q", p.AuthorizedKeys)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}
