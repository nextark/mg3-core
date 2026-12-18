package console

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// TestStartupForRefusesALauncherThatDisagreesWithItsProfilePins: the launcher
// registry and the slot's profile pins meet in StartupFor, which refuses to
// render anything unless every launcher is a registered profile and vice
// versa, and each launcher's -m / -c equal the profile's model /
// context_tokens (FINISH_PLAN CO-31).
func TestStartupForRefusesALauncherThatDisagreesWithItsProfilePins(t *testing.T) {
	t.Parallel()
	const model = "/data/console-app/models/a.gguf"
	pins := map[string]lifecycle.SwitchTarget{"a": {Model: model, ContextTokens: 65536}}
	cases := map[string]struct {
		launchers string
		pins      map[string]lifecycle.SwitchTarget
		profile   string
		flag      string // "" = no error expected when profile is ""
	}{
		"agree":                {`{"a":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"-c","value":"65536"}]}}`, pins, "", ""},
		"long spellings agree": {`{"a":{"args":[{"flag":"--model","value":"` + model + `"},{"flag":"--ctx-size","value":"65536"}]}}`, pins, "", ""},
		"-m differs":           {`{"a":{"args":[{"flag":"-m","value":"/data/console-app/models/b.gguf"},{"flag":"-c","value":"65536"}]}}`, pins, "a", "-m"},
		"-c differs":           {`{"a":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"-c","value":"262144"}]}}`, pins, "a", "-c"},
		"-c missing":           {`{"a":{"args":[{"flag":"-m","value":"` + model + `"}]}}`, pins, "a", "-c"},
		"-m twice":             {`{"a":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"--model","value":"` + model + `"},{"flag":"-c","value":"65536"}]}}`, pins, "a", "-m"},
		"missing profile": {`{"a":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"-c","value":"65536"}]}}`,
			map[string]lifecycle.SwitchTarget{"a": pins["a"], "b": {Model: model, ContextTokens: 65536}}, "b", ""},
		"extra launcher": {`{"a":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"-c","value":"65536"}]},
			"z":{"args":[{"flag":"-m","value":"` + model + `"},{"flag":"-c","value":"65536"}]}}`, pins, "z", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "launchers.json")
			if err := os.WriteFile(path, []byte(tc.launchers), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := StartupFor(path, tc.pins)
			if tc.profile == "" {
				if err != nil {
					t.Fatalf("agreeing registries refused: %v", err)
				}
				return
			}
			var pe *PinError
			if !errors.As(err, &pe) {
				t.Fatalf("want a PinError for profile %q flag %q, got %v", tc.profile, tc.flag, err)
			}
			if pe.Profile != tc.profile || pe.Flag != tc.flag {
				t.Fatalf("PinError names profile %q flag %q, want %q %q (%v)", pe.Profile, pe.Flag, tc.profile, tc.flag, pe)
			}
		})
	}
}
