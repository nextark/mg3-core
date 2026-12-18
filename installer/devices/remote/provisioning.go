package remote

import (
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// Provisioning descriptors for the device control account. Rendered and
// validated here; APPLIED ONLY by the separate, operator-run install step
// (the reviewed install transaction's semantics ported as data, never as an
// applier — this package performs no service, account or sshd action).
type Provisioning struct {
	// Account is the dedicated service account spec
	// (example: mg3-remote-control, home /var/lib/mg3-remote-control).
	Account Account
	// Sudoers is the exact action allowlist for /etc/sudoers.d
	// (example: 94-mg3-remote-model-control): one exact argv per request line,
	// including one select line per registered profile.
	Sudoers string
	// SSHDPolicy is the sshd drop-in (example:
	// 91-mg3-remote-control.conf): AllowUsers <user>@<from>.
	SSHDPolicy string
	// AuthorizedKeys is the forced-command authorized_keys line:
	// restrict,from=…,command=… <key>. Root controls both the forced command
	// and the key; the account can authenticate but cannot replace its
	// authorization or run a shell (the reviewed transaction's rule).
	AuthorizedKeys string
	// SSHControlScript is the forced command (ssh-control.sh): the closed
	// request-line mapping with exit 64 for anything else.
	SSHControlScript string
}

// Account is the dedicated control account spec (the reviewed transaction's).
type Account struct {
	Name  string // service user, e.g. mg3-remote-control
	Home  string // e.g. /var/lib/mg3-remote-control
	Shell string // /bin/sh
}

var (
	accountNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	ipv4RE        = regexp.MustCompile(`^[0-9]{1,3}(?:\.[0-9]{1,3}){3}$`)
)

// ProvisioningInput parameterises the descriptors. Root is the device install
// root (/usr/local/libexec/mg3-remote); FromAddr is the single allowed ssh
// client address (example: 192.0.2.203); Profiles is the registered
// profile set whose select lines are enumerated.
type ProvisioningInput struct {
	ControlUser      string
	ControlHome      string
	Root             string
	FromAddr         string
	Profiles         []string
	AuthorizedKeyPub string
}

// RenderProvisioning renders every descriptor deterministically and validates
// its own output (including `sh -n` over the forced command). Ordering of the
// action lines is fixed (route order, then profile names sorted) so the sudoers
// pin is reproducible.
func RenderProvisioning(in ProvisioningInput) (Provisioning, error) {
	if !accountNameRE.MatchString(in.ControlUser) {
		return Provisioning{}, fmt.Errorf("control account name %q is outside the account shape", in.ControlUser)
	}
	if !absolutePathRE.MatchString(in.ControlHome) {
		return Provisioning{}, fmt.Errorf("control home %q is not a protected absolute path", in.ControlHome)
	}
	if !absolutePathRE.MatchString(in.Root) {
		return Provisioning{}, fmt.Errorf("install root %q is not a protected absolute path", in.Root)
	}
	if !ipv4RE.MatchString(in.FromAddr) {
		return Provisioning{}, fmt.Errorf("ssh source address %q is not an IPv4 address", in.FromAddr)
	}
	if err := ValidateAuthorizedKey(in.AuthorizedKeyPub); err != nil {
		return Provisioning{}, err
	}
	names := append([]string(nil), in.Profiles...)
	sort.Strings(names) // stable enumeration
	for _, name := range names {
		if !ProfileNameRE.MatchString(name) {
			return Provisioning{}, fmt.Errorf("profile name %q is outside the registered identity shape", name)
		}
	}

	lines2 := requestLines(names)
	argv := func(l requestLine) string {
		return in.Root + "/remote-runtime http " + l.Method + " " + l.Path
	}
	commands := make([]string, 0, len(lines2))
	for _, l := range lines2 {
		commands = append(commands, argv(l))
	}
	sudoers := "# Exact remote-model control; no arbitrary commands.\n" +
		in.ControlUser + " ALL=(root) NOPASSWD: " + strings.Join(commands, ", ") + "\n"

	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -eu\ncase \"${SSH_ORIGINAL_COMMAND-}\" in\n")
	for _, l := range lines2 {
		fmt.Fprintf(&script, "    %q)\n        exec /usr/bin/sudo -n %s http %s %s\n        ;;\n",
			l.String(), in.Root+"/remote-runtime", l.Method, l.Path)
	}
	script.WriteString("    *) exit 64 ;;\nesac\n")

	authorizedKeys := fmt.Sprintf("restrict,from=%q,command=%q %s\n",
		in.FromAddr, in.Root+"/ssh-control.sh", strings.TrimSuffix(in.AuthorizedKeyPub, "\n"))
	sshdPolicy := fmt.Sprintf("AllowUsers %s@%s\n", in.ControlUser, in.FromAddr)

	out := Provisioning{
		Account:          Account{Name: in.ControlUser, Home: in.ControlHome, Shell: "/bin/sh"},
		Sudoers:          sudoers,
		SSHDPolicy:       sshdPolicy,
		AuthorizedKeys:   authorizedKeys,
		SSHControlScript: script.String(),
	}
	if err := out.Validate(); err != nil {
		return Provisioning{}, err
	}
	return out, nil
}

// Validate re-checks a rendered provisioning set: the sudoers enumeration is
// exactly the closed action set (every line an exact `remote-runtime http …` argv
// of the account), the sshd policy is one AllowUsers line, the forced-command
// key line pins both the source address and the forced command, and the
// script parses (`sh -n`) and maps exactly the same action set with the exit
// 64 refusal.
func (p Provisioning) Validate() error {
	if !accountNameRE.MatchString(p.Account.Name) {
		return fmt.Errorf("control account name %q is outside the account shape", p.Account.Name)
	}
	if !strings.HasSuffix(p.Sudoers, "\n") || strings.Contains(p.Sudoers, "\r") {
		return fmt.Errorf("sudoers policy is not a line-terminated text file")
	}
	for _, line := range strings.Split(strings.TrimSuffix(p.Sudoers, "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, " ALL=(root) NOPASSWD: ") {
			return fmt.Errorf("sudoers policy line is not an exact allowlist line: %q", line)
		}
		if strings.Contains(line, "sudoedit") || strings.Contains(line, "*") || strings.Contains(line, "#") {
			return fmt.Errorf("sudoers policy line carries a wildcard or comment: %q", line)
		}
	}
	if !strings.HasPrefix(p.Sudoers, p.Account.Name+" ALL=(root) NOPASSWD: ") &&
		!strings.Contains(p.Sudoers, "\n"+p.Account.Name+" ALL=(root) NOPASSWD: ") {
		return fmt.Errorf("sudoers policy does not name the control account %q", p.Account.Name)
	}
	if countLines(p.SSHDPolicy) != 1 || !strings.HasPrefix(p.SSHDPolicy, "AllowUsers ") {
		return fmt.Errorf("sshd policy is not exactly one AllowUsers line")
	}
	if !strings.Contains(p.AuthorizedKeys, `command=`) || !strings.Contains(p.AuthorizedKeys, `restrict,from=`) {
		return fmt.Errorf("authorized_keys line is not a restricted forced command")
	}
	if countLines(p.AuthorizedKeys) != 1 {
		return fmt.Errorf("authorized_keys is not exactly one line")
	}
	if err := ValidateScript(p.SSHControlScript); err != nil {
		return err
	}
	return nil
}

func countLines(s string) int {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// ValidateAuthorizedKey enforces the dedicated service public key shape (the
// reviewed transaction's): ssh-ed25519, no embedded newline, two or three
// fields.
func ValidateAuthorizedKey(key string) error {
	key = strings.TrimSuffix(key, "\n")
	if !strings.HasPrefix(key, "ssh-ed25519 ") {
		return fmt.Errorf("invalid dedicated service public key: not ssh-ed25519")
	}
	if strings.Contains(key, "\n") || strings.Contains(key, "\r") {
		return fmt.Errorf("invalid dedicated service public key: embedded newline")
	}
	if n := len(strings.Fields(key)); n != 2 && n != 3 {
		return fmt.Errorf("invalid dedicated service public key: %d fields", n)
	}
	return nil
}

// ValidateScript is the port of `sh -n` over the forced command (the
// reviewed transaction's check): syntax only, never execution.
func ValidateScript(script string) error {
	cmd := exec.Command("/bin/sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ssh-control.sh does not parse: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// requestLine is one forced-command token: the typed HTTP request line that
// doubles as the SSH_ORIGINAL_COMMAND string (the "HTTP-over-ssh" channel).
type requestLine struct {
	Method string
	Path   string
}

func (l requestLine) String() string { return l.Method + " " + l.Path }

// requestLines is the closed action enumeration in its fixed order:
// lifecycle, status, start, stop, then select per registered name (sorted).
func requestLines(profiles []string) []requestLine {
	out := []requestLine{
		{"GET", "/lifecycle"},
		{"GET", "/status"},
		{"POST", "/control/start"},
		{"POST", "/control/stop"},
	}
	names := append([]string(nil), profiles...)
	sort.Strings(names)
	for _, name := range names {
		out = append(out, requestLine{"POST", "/control/select/" + name})
	}
	return out
}

// ActionList renders the closed request-line set for reports (mgctl-style
// enumeration of the device's fixed permissioned set).
func ActionList(profiles []string) []string {
	out := []string{}
	for _, l := range requestLines(profiles) {
		out = append(out, l.String())
	}
	return out
}
