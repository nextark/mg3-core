package main

// apply-prep is remotectl's root-script render verb (print-only): it renders THE
// operator-run root script (remote.RenderRootScript) from a closed JSON spec to
// stdout and does nothing else — no device contact, no file write, no
// service action, no key generation. The control keypair is an INPUT (the
// spec carries its public half; the private half lives at the site secrets
// path and is never read here). Refusals exit 2 before any stdout byte.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/nextark/mg3-core/installer/devices/remote"
)

// applySpec is the closed input shape of apply-prep.
type applySpec struct {
	// Anchor is the registered anchor profile name (the slot `model`).
	Anchor string `json:"anchor"`
	// Profiles is the registered profile set in the registry entry shape.
	Profiles json.RawMessage `json:"profiles"`
	// Install is the model-artifact install table (staged source on the
	// device -> destination under the model root).
	Install []remote.InstallRow `json:"install"`
	// StagingRoot bounds the install sources (the sanctioned staging tree).
	StagingRoot string `json:"staging_root"`
	// StaticSource/StaticDest/StaticSHA pin the rebuilt static llama-server.
	StaticSource string          `json:"static_source"`
	StaticDest   string          `json:"static_dest"`
	StaticSHA    string          `json:"static_sha"`
	StockBinary  remote.Artifact `json:"stock_binary"`
	// AuthorizedKeyPub is the generated control keypair's public half (the
	// rendered authorized_keys/authorized_key.pub payload).
	AuthorizedKeyPub string `json:"authorized_key_pub"`
	// RemoteRuntimeSHA pins the remote-runtime payload the script installs.
	RemoteRuntimeSHA string `json:"remote_runtime_sha"`
	// PayloadDir is the device-side staged payload directory.
	PayloadDir string `json:"payload_dir"`
}

// runApplyPrep renders the root script from the spec file. Every input
// failure is a refusal (exit 2) with stdout untouched.
func runApplyPrep(specPath string, out, errw io.Writer) int {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(errw, "apply-prep: cannot read spec %s: %v\n", specPath, err)
		return exitRefused
	}
	script, err := renderRootFromSpec(raw)
	if err != nil {
		fmt.Fprintf(errw, "apply-prep: %v\n", err)
		return exitRefused
	}
	if _, err := io.WriteString(out, script); err != nil {
		fmt.Fprintln(errw, err)
		return exitFailed
	}
	return exitOK
}

// renderRootFromSpec validates the closed spec and renders the script.
func renderRootFromSpec(raw []byte) (string, error) {
	if err := rejectDuplicateSpecKeys(raw); err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec applySpec
	if err := dec.Decode(&spec); err != nil {
		return "", fmt.Errorf("spec: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("spec: trailing data after the JSON object")
	}
	profiles, err := remote.ParseProfiles(spec.Profiles)
	if err != nil {
		return "", fmt.Errorf("spec.profiles: %w", err)
	}
	script, err := remote.RenderRootScript(remote.ApplyInput{
		Anchor:           spec.Anchor,
		Profiles:         profiles,
		Install:          spec.Install,
		StagingRoot:      spec.StagingRoot,
		StaticSource:     spec.StaticSource,
		StaticDest:       spec.StaticDest,
		StaticSHA:        spec.StaticSHA,
		StockBinary:      spec.StockBinary,
		AuthorizedKeyPub: spec.AuthorizedKeyPub,
		PayloadDir:       spec.PayloadDir,
		RemoteRuntimeSHA: spec.RemoteRuntimeSHA,
		Originals:        remote.DeployedOriginals(),
	})
	if err != nil {
		return "", err
	}
	return string(script), nil
}
