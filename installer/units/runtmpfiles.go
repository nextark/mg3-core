package units

import (
	"fmt"
	"strings"
)

// RunTmpfilesPath is where the root step installs the run root's tmpfiles.d
// declaration. /run is tmpfs: without it the directories (and the default ACL
// the access policy gives them) are gone after every boot until the next root
// step.
const RunTmpfilesPath = "/etc/tmpfiles.d/mg3-run.conf"

// RunSubdirs are the directories under the run root the execution plane creates
// at runtime and needs present with the group's access: the unit-admission
// ticket directory (core/execution/lifecycle).
var RunSubdirs = []string{"unit-admission"}

// RunTmpfiles renders the run root and its declared subdirectories as a
// tmpfiles.d file: each `d` line gives the service account the directory at
// mode 2750 (the mode the root step's re-assert uses), each `a+` line the
// collaborative group's access and default ACL (group r-x, inherited). The
// account is the units' own (serviceAccountFromUnits), never a literal.
func RunTmpfiles(s *Site, user, group string) (string, error) {
	if s == nil || s.RunRoot == "" {
		return "", fmt.Errorf("no run root is declared: the run directories have no tmpfiles.d line")
	}
	if user == "" || group == "" {
		return "", fmt.Errorf("the run directories need the service account's user and group")
	}
	var b strings.Builder
	b.WriteString("# mg3 run root and its subdirectories — GENERATED (installer/units.RunTmpfiles) from\n")
	b.WriteString("# installer/site.toml run_root. Do not hand-edit. Installed at " + RunTmpfilesPath + "\n")
	acl := "group:" + group + ":r-x,default:group:" + group + ":r-x"
	dirs := []string{s.RunRoot}
	for _, d := range RunSubdirs {
		dirs = append(dirs, strings.TrimRight(s.RunRoot, "/")+"/"+d)
	}
	for _, dir := range dirs {
		fmt.Fprintf(&b, "d %s 2750 %s %s -\n", dir, user, group)
		fmt.Fprintf(&b, "a+ %s - - - - %s\n", dir, acl)
	}
	return b.String(), nil
}
