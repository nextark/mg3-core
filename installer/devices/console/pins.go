package console

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// PinError names the profile and flag where config/launchers.json and the
// slot's profile pins (the registry's slot profile pins) disagree.
// Flag is "" when the profile is registered in only one of the two files.
type PinError struct {
	Profile string
	Flag    string
	Reason  string
}

func (e *PinError) Error() string {
	if e.Flag == "" {
		return fmt.Sprintf("console: profile %q %s", e.Profile, e.Reason)
	}
	return fmt.Sprintf("console: profile %q launcher %s %s", e.Profile, e.Flag, e.Reason)
}

// identityFlags are the llama-server flags that carry a profile's pinned
// identity, each with its long spelling (llama.cpp's `-m, --model` and
// `-c, --ctx-size`): either spelling counts toward "exactly once".
var identityFlags = []struct {
	flag    string
	aliases []string
	pin     func(lifecycle.SwitchTarget) string
}{
	{"-m", []string{"-m", "--model"}, func(p lifecycle.SwitchTarget) string { return p.Model }},
	{"-c", []string{"-c", "--ctx-size"}, func(p lifecycle.SwitchTarget) string { return strconv.Itoa(p.ContextTokens) }},
}

// checkPins proves the launcher argv and the profile pins agree, profile by
// profile in name order, and returns the first disagreement.
func checkPins(tokens map[string][]string, profiles map[string]lifecycle.SwitchTarget) error {
	seen := map[string]bool{}
	var names []string
	for n := range tokens {
		seen[n] = true
		names = append(names, n)
	}
	for n := range profiles {
		if !seen[n] {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		t, launched := tokens[name]
		p, pinned := profiles[name]
		switch {
		case !pinned:
			return &PinError{Profile: name, Reason: "has a launcher but is not a registered profile of the slot"}
		case !launched:
			return &PinError{Profile: name, Reason: "is a registered profile of the slot but has no launcher"}
		}
		for _, f := range identityFlags {
			values := flagValues(t, f.aliases)
			if len(values) != 1 {
				return &PinError{Profile: name, Flag: f.flag,
					Reason: fmt.Sprintf("must appear exactly once, appears %d times", len(values))}
			}
			if want := f.pin(p); values[0] != want {
				return &PinError{Profile: name, Flag: f.flag,
					Reason: fmt.Sprintf("is %q but the profile pins %q", values[0], want)}
			}
		}
	}
	return nil
}

// flagValues returns the token after every occurrence of any alias ("" when
// the flag is the last token).
func flagValues(t []string, aliases []string) []string {
	var out []string
	for i, tok := range t {
		for _, a := range aliases {
			if tok != a {
				continue
			}
			v := ""
			if i+1 < len(t) {
				v = t[i+1]
			}
			out = append(out, v)
		}
	}
	return out
}
