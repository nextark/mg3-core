package main

// The wake-token resolution's contract (INV-execution-10): the token is
// runtime state read from the MG3_WAKE_TOKEN env or the state-dir `wake-token`
// file (the resolveGatewayCredential precedent and the control side's mirror
// reader), never a compiled constant. The wiring test family's token cases:
// the env wins, the file is the alternative source, an ABSENT source reads as
// "" (the actor's wake seam then refuses every wake — fail closed), and a
// present-but-empty or unreadable source fails LOUDLY (a mis-provisioned
// credential never silently downgrades).

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWakeTokenEnvironmentWins(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, wakeTokenFile), []byte("file-token\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", wakeTokenFile, err)
	}
	t.Setenv(wakeTokenEnv, "  env-token  ")
	tok, err := resolveWakeToken(state)
	if err != nil {
		t.Fatalf("resolveWakeToken: %v", err)
	}
	if tok != "env-token" {
		t.Errorf("token = %q, want the env value (whitespace-trimmed), winning over the file", tok)
	}
}

func TestResolveWakeTokenFileSource(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, wakeTokenFile), []byte("file-token\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", wakeTokenFile, err)
	}
	t.Setenv(wakeTokenEnv, "") // the file source is the one under test
	tok, err := resolveWakeToken(state)
	if err != nil {
		t.Fatalf("resolveWakeToken: %v", err)
	}
	if tok != "file-token" {
		t.Errorf("token = %q, want the file's value (whitespace-trimmed)", tok)
	}
}

func TestResolveWakeTokenAbsentReadsAsEmpty(t *testing.T) {
	t.Setenv(wakeTokenEnv, "")
	tok, err := resolveWakeToken(t.TempDir())
	if err != nil {
		t.Fatalf("an absent wake token source must read as empty, not error (the seam then refuses every wake — fail closed): %v", err)
	}
	if tok != "" {
		t.Errorf("token = %q, want \"\" (nothing provisioned)", tok)
	}
}

func TestResolveWakeTokenEmptyFileFailsLoudly(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, wakeTokenFile), []byte("\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", wakeTokenFile, err)
	}
	t.Setenv(wakeTokenEnv, "")
	if tok, err := resolveWakeToken(state); err == nil {
		t.Fatalf("a present-but-empty wake token file must fail loudly (a mis-provisioned credential never silently downgrades), got %q", tok)
	}
}

func TestResolveWakeTokenUnreadableFileFailsLoudly(t *testing.T) {
	// A directory in the file's place is the portable unreadable-source case.
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, wakeTokenFile), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", wakeTokenFile, err)
	}
	t.Setenv(wakeTokenEnv, "")
	if tok, err := resolveWakeToken(state); err == nil {
		t.Fatalf("an unreadable wake token source must fail loudly, got %q", tok)
	}
}
