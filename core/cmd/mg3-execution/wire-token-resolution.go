package main

// Wake-token resolution (the runtime.wake wire demand's credential,
// INV-execution-10). The token is RUNTIME STATE (deployment-owned): never a
// compiled constant, never printed, never committed — the
// MG3_GATEWAY_CREDENTIAL / `gateway-credential` precedent (resolveGatewayCredential
// in main.go) and the control side's mirror reader
// (core/cmd/mg3-control/wiring.go's resolveWakeToken). Both ends read the SAME two
// sources into one provisioned secret: the control side PRESENTS it on the
// wake demand, this side authorizes the actor's wake seam with it.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// wakeTokenEnv names the environment source of the wake token; the state-dir
// file below is the alternative source.
const wakeTokenEnv = "MG3_WAKE_TOKEN"

// wakeTokenFile is the state-dir file source of the same token (relative to
// -state-dir).
const wakeTokenFile = "wake-token"

// resolveWakeToken reads the wake token from runtime state: the environment
// first, then the state-dir file. Unlike the gateway credential (every lease
// call needs it) the wake seam is an optional recovery surface: an ABSENT
// source reads as "" and plane.Options.WakeAuth then refuses every wake at the
// actor's seam (fail closed — ErrWakeUnauthorized, never a fake success). A
// present-but-unreadable or empty file is a named error surfaced as a loud
// composition failure: a mis-provisioned credential never silently downgrades.
// The value is a secret surface: it is returned, never formatted into an error
// or a log line.
func resolveWakeToken(stateDir string) (string, error) {
	if tok := strings.TrimSpace(os.Getenv(wakeTokenEnv)); tok != "" {
		return tok, nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, wakeTokenFile))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read the wake token file: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("the wake token file %s is empty",
			filepath.Join(stateDir, wakeTokenFile))
	}
	return tok, nil
}
