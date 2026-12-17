package config

// The managed idle-flip threshold is one value with one default (CO-63
// remainder): the arbiter's idle flip and the slot's same-priority park grace
// both read ArbiterBounds.ManagedIdleFlip. Until 2026-11-13 the 30 s default
// lived only in the arbiter, and the plane wired a card without the field as no
// grace at all.

import (
	"testing"
	"time"
)

func TestManagedIdleFlipHasOneDefault(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		secs int
		want time.Duration
	}{
		"configured":   {25, 25 * time.Second},
		"absent":       {0, DefaultManagedIdleFlip},
		"non-positive": {-5, DefaultManagedIdleFlip},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := (ArbiterBounds{ManagedIdleFlipSecs: tc.secs}).ManagedIdleFlip(); got != tc.want {
				t.Fatalf("ManagedIdleFlip() = %v, want %v", got, tc.want)
			}
		})
	}
	if DefaultManagedIdleFlip <= 0 {
		t.Fatalf("the default must be a grace, got %v", DefaultManagedIdleFlip)
	}
}
