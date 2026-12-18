package console

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// TestStartupBytesAreTheLineForm pins the app-args.txt bytes to the
// reviewed transport's startup contract:
// the registry's argv tokens in order, ONE TOKEN PER LINE, trailing newline.
// The box's app helper reads each line as one argv element — a deviation
// (flag-value pairing on one line, missing trailing newline) silently
// mislaunches the model runtime.
func TestStartupBytesAreTheOracleLineForm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "launchers.json")
	registry := `{"_comment":"test","coder-a":{"args":[
		{"flag":"-m","value":"/data/console-app/models/model-a.gguf"},
		{"flag":"-ngl","value":"999"},
		{"flag":"--metrics"},
		{"flag":"-c","value":"65536"}]}}`
	if err := os.WriteFile(path, []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	startupFor, err := StartupFor(path, map[string]lifecycle.SwitchTarget{
		"coder-a": {Model: "/data/console-app/models/model-a.gguf", ContextTokens: 65536}})
	if err != nil {
		t.Fatalf("StartupFor: %v", err)
	}
	got, err := startupFor("coder-a")
	if err != nil {
		t.Fatalf("startupFor: %v", err)
	}
	want := "-m\n/data/console-app/models/model-a.gguf\n-ngl\n999\n--metrics\n-c\n65536\n"
	if string(got) != want {
		t.Fatalf("startup bytes = %q, want %q", got, want)
	}
	if _, err := startupFor("unknown"); err == nil {
		t.Fatal("an unregistered profile must be refused, not rendered")
	}
}
