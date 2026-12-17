package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// The production lifecycle.VRAMProbe (INV-execution-5's exact-card free-VRAM
// measurement for the drain proof): free VRAM read from nvidia-smi per card.
//
// Why nvidia-smi parsing and not the arbiter's measurement seam: the arbiter's
// vramProbe is an unexported seam of the arbiter's own load-grant machinery
// (INV-arbiter-6) and cannot be imported here, and the execution drain proof
// must measure the card independently of who currently holds leases on it.
// nvidia-smi is already present on the deployment's GPU hosts, adds no
// dependency (ci/frozen_deps.txt is unchanged), and addresses the exact card
// by the operator-pinned GPU UUID from the config registry (config.Card.UUID)
// — never "the first GPU", which would not be an exact-card measurement.
//
// A measurement that cannot be taken returns an error, never a fabricated
// zero: an unproven drain keeps the job boundary fail-closed (INV-execution-4).

// nvidiaSMIProbe is the production VRAMProbe over one nvidia-smi query.
type nvidiaSMIProbe struct {
	reg *config.Registry
	// run executes one measurement command; tests replace it. The production
	// value runs nvidia-smi under the caller's context (a hung query cannot
	// outlive the drain proof's context).
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// newVRAMProbe builds the production exact-card free-VRAM probe over the
// config registry (the card-id -> GPU-UUID map). It is the provider the
// execution composition passes to lifecycle.NewManager (Options.VRAM).
func newVRAMProbe(reg *config.Registry) lifecycle.VRAMProbe {
	return &nvidiaSMIProbe{
		reg: reg,
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
	}
}

// FreeBytes reports the card's free VRAM in bytes from
// `nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits --id=<uuid>`.
// An unknown card, an unmeasurable query, or an unreadable answer is an error
// (never a fabricated zero): the caller treats it as unproven.
func (p *nvidiaSMIProbe) FreeBytes(ctx context.Context, card string) (int64, error) {
	c, ok := p.reg.Card(card)
	if !ok {
		return 0, fmt.Errorf("mg3-execution: vram probe: unknown card %q", card)
	}
	uuid := c.UUID()
	if uuid == "" {
		return 0, fmt.Errorf("mg3-execution: vram probe: card %q carries no GPU uuid", card)
	}
	out, err := p.run(ctx, "nvidia-smi",
		"--query-gpu=memory.free", "--format=csv,noheader,nounits", "--id="+uuid)
	if err != nil {
		return 0, fmt.Errorf("mg3-execution: vram probe on %s: %w", card, err)
	}
	mib, err := parseFreeMiB(out)
	if err != nil {
		return 0, fmt.Errorf("mg3-execution: vram probe on %s: %w", card, err)
	}
	return mib << 20, nil
}

// parseFreeMiB reads the free-memory answer: one csv field of whole mebibytes.
// A wrong shape or a negative value is an error (an unproven measurement is
// never coerced into a number).
func parseFreeMiB(out []byte) (int64, error) {
	first, _, _ := strings.Cut(string(out), "\n")
	first = strings.TrimSpace(first)
	if first == "" {
		return 0, fmt.Errorf("empty nvidia-smi answer")
	}
	v, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("unreadable nvidia-smi free-memory answer %q", first)
	}
	if v < 0 {
		return 0, fmt.Errorf("nvidia-smi reported negative free memory %d", v)
	}
	return v, nil
}
