package console

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// StartupFor returns the app-args.txt bytes for one profile: the registry's
// argv in order, ONE TOKEN PER LINE (the reviewed transport's startup
// contract — one token per line, trailing newline).
// The registry is config/launchers.json: FLAT (the profile -> launcher map at
// the top level, underscore-prefixed keys are comments) or wrapped in a
// "launchers" key — both shapes are the same registry.
//
// profiles is the slot's registered profile set (the registry's slot profile
// pins). The two registries meet here and must agree
// before anything is rendered (PinError): the launcher keys are exactly the
// profile names, and each launcher's `-m` is its profile's `model` pin and its
// `-c` the profile's `context_tokens` — exactly one readiness-probe identity
// per profile.
func StartupFor(path string, profiles map[string]lifecycle.SwitchTarget) (func(string) ([]byte, error), error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("console: launchers registry: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("console: launchers registry: %w", err)
	}
	if inner, ok := top["launchers"]; ok {
		if err := json.Unmarshal(inner, &top); err != nil {
			return nil, fmt.Errorf("console: launchers registry: %w", err)
		}
	}
	tokens := map[string][]string{}
	for name, rawEntry := range top {
		if strings.HasPrefix(name, "_") {
			continue
		}
		var l struct {
			Args []struct {
				Flag  string `json:"flag"`
				Value string `json:"value"`
			} `json:"args"`
		}
		if err := json.Unmarshal(rawEntry, &l); err != nil {
			return nil, fmt.Errorf("console: launcher %q: %w", name, err)
		}
		var t []string
		for _, a := range l.Args {
			if a.Flag == "" {
				return nil, fmt.Errorf("console: launcher %q carries an empty flag", name)
			}
			t = append(t, a.Flag)
			if a.Value != "" {
				t = append(t, a.Value)
			}
		}
		if len(t) == 0 {
			return nil, fmt.Errorf("console: launcher %q carries no argv", name)
		}
		tokens[name] = t
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("console: launchers registry has no launchers")
	}
	if err := checkPins(tokens, profiles); err != nil {
		return nil, err
	}
	return func(profile string) ([]byte, error) {
		t, ok := tokens[profile]
		if !ok {
			return nil, fmt.Errorf("console: profile %q is not a registered launcher", profile)
		}
		return []byte(strings.Join(t, "\n") + "\n"), nil
	}, nil
}
