package device

import (
	"fmt"
	"strconv"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// serve() is the typed port of the device pack's reviewed runtime: the
// executed binary is the profile's sha256-pinned
// binary, never a fixed /usr/bin/llama-server. The pinned binary's whole-file
// digest is verified immediately before exec — the device never execs an
// unpinned binary. The llama.cpp argv semantics are preserved exactly
// (hybrid-context checkpoints, q8_0 K/V, one slot, tmpfs slot-save path);
// a multimodal profile adds one --mmproj pair. A profile whose
// backend declares engine "pithos" is served by its pinned pithos binary
// instead (per-profile inference backends); an ABSENT backend is
// today's llama.cpp argv byte-for-byte.

// pithosCacheDir is the pithos prompt-reuse cache directory: pithos writes
// its cache next to the model file by default, but the serve unit (User=
// llama) cannot write the root-owned model directory, so the cache lives in
// the unit's llama-writable WorkingDirectory (deploy note: the directory is
// created at deploy).
const pithosCacheDir = "/var/lib/llama/pithos-cache"

// ServeArgv builds the verified serve argv for the current selection. The
// executed binary is the profile's declared pinned binary, or the
// install-time-pinned stock binary for a stock profile (INV-config-14);
// its whole-file sha256 is verified immediately before
// exec in both cases — the device never execs an unpinned binary. The argv
// shape follows the selected profile's backend: absent or "llama-server" is
// today's llama.cpp argv (the optional `llama` knobs override the hardcoded
// placement defaults when present); "pithos" is the pithos server argv.
func (c *Controller) ServeArgv() ([]string, error) {
	profiles, err := c.Profiles()
	if err != nil {
		return nil, err
	}
	name, err := c.Selected()
	if err != nil {
		return nil, err
	}
	definition := profiles[name]
	binary, err := c.binaryFor(name, definition)
	if err != nil {
		return nil, err
	}
	if err := remote.VerifyWholeFile(binary.Path, binary.Sha256); err != nil {
		return nil, fmt.Errorf("refusing to exec an unpinned binary: %w", err)
	}
	if definition.Backend != nil && definition.Backend.Engine == remote.EnginePithos {
		return pithosArgv(binary, definition, c.Cfg.Port), nil
	}
	return llamaArgv(binary, definition, c.Cfg), nil
}

// pithosArgv is the pithos server argv (rev-pinned README CLI contract):
// one slot, no KV/slot flags (pithos has no /slots API), sampling matched to
// the llama path so a benchmark compares engines, not sampling. --alias is
// the profile's MODEL PATH: pithos advertises the alias as its /v1/models id
// AND its /props.model_alias, and the gateway's profiled-slot probe identity
// is the profile's pinned model path (the served artifact path the endpoint's
// /v1/models serves — INV-config-8's documented probe identity). Advertising
// the path makes the gateway probe name this profile exactly as it names a
// llama-server profile (which advertises --model with no --alias). The device
// status check (checkPithosIdentity) compares model_alias against the same
// model path; the argv-ownership pin (model + binary in the process cmdline)
// is the physical pin and is unchanged. The binary is the profile's pinned
// pithos binary (verified before this call).
func pithosArgv(binary remote.Artifact, definition remote.Profile, port int) []string {
	p := definition.Backend.Pithos // parse guarantees this when engine is pithos
	argv := []string{
		binary.Path,
		"-m", definition.Model,
		"--server",
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(port),
		"--gpu", p.Gpu,
		"--gpu-mem", strconv.Itoa(p.VramMB),
		"-c", strconv.Itoa(definition.ContextTokens),
		"-t", strconv.Itoa(p.Threads),
		"--reasoning", p.Reasoning,
		"--alias", definition.Model,
		"--temp", "0.6",
		"--top-p", "0.95",
		"--top-k", "20",
		"--min-p", "0",
		"--seed", "42",
		"--cache-dir", pithosCacheDir,
	}
	return argv
}

// llamaArgv is today's llama.cpp serve argv, unchanged for an absent backend
// or absent llama knobs; each declared knob overrides its hardcoded default
// when present.
func llamaArgv(binary remote.Artifact, definition remote.Profile, cfg Config) []string {
	argv := []string{
		binary.Path,
		"--model", definition.Model,
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(cfg.Port),
		"--ctx-size", strconv.Itoa(definition.ContextTokens),
		"--n-gpu-layers", "all",
		"--device", "CUDA0",
		"--split-mode", "none",
		"--fit", "off",
		"--override-tensor", ".*=CUDA0",
		"--threads", "4",
		"--parallel", "1",
		"--cont-batching",
		"--batch-size", "256",
		"--ubatch-size", "64",
		"--jinja",
		"--flash-attn", "on",
		"--cache-type-k", "q8_0",
		"--cache-type-v", "q8_0",
	}
	if definition.GpuKV {
		argv = append(argv, "--kv-offload")
	} else {
		argv = append(argv, "--no-kv-offload")
	}
	argv = append(argv,
		"--cache-ram", "2048",
		"--cache-idle-slots",
		"--slot-save-path", cfg.KVDir,
		"--reasoning", "on",
		"--temp", "0.6",
		"--top-p", "0.95",
		"--min-p", "0",
		"--top-k", "20",
		"--presence-penalty", "0",
		"--metrics",
		"--slots",
		"--perf",
	)
	if definition.MMProj != nil {
		argv = append(argv, "--mmproj", definition.MMProj.Path)
	}
	if definition.Backend != nil && definition.Backend.Llama != nil {
		applyLlamaKnobs(&argv, definition.Backend.Llama)
	}
	return argv
}

// applyLlamaKnobs overrides the hardcoded placement defaults with the
// profile's declared llama.cpp knobs (schema-expressible fallback). Absent
// keys keep today's defaults exactly.
func applyLlamaKnobs(argv *[]string, l *remote.LlamaBackend) {
	if l.GpuLayersAll {
		replaceArgValue(argv, "--n-gpu-layers", "all")
	} else if l.GpuLayers > 0 {
		replaceArgValue(argv, "--n-gpu-layers", strconv.Itoa(l.GpuLayers))
	}
	if l.CpuMoe > 0 {
		*argv = append(*argv, "--n-cpu-moe", strconv.Itoa(l.CpuMoe))
	}
	if l.Fit != "" {
		replaceArgValue(argv, "--fit", l.Fit)
	}
	if l.OverrideTensor != "" {
		replaceArgValue(argv, "--override-tensor", l.OverrideTensor)
	}
}

// replaceArgValue swaps the value of the first occurrence of flag; a flag
// that is not present is appended as a pair (the argv builder owns the flag
// set, so this only ever rewrites values it knows are there).
func replaceArgValue(argv *[]string, flag, value string) {
	for i := 0; i+1 < len(*argv); i++ {
		if (*argv)[i] == flag {
			(*argv)[i+1] = value
			return
		}
	}
	*argv = append(*argv, flag, value)
}

// Serve verifies the pinned binary and execs it (the managed unit's
// ExecStart). It returns only on exec failure.
func (c *Controller) Serve() error {
	argv, err := c.ServeArgv()
	if err != nil {
		return err
	}
	if c.Exec == nil {
		return fmt.Errorf("serve: no exec implementation wired")
	}
	return c.Exec(argv)
}
