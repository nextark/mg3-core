package arbiter

import (
	"errors"
	"time"
)

// errVRAMUnproven is returned when the free-VRAM measurement cannot be taken
// (INV-arbiter-6): an unproven probe never fabricates a zero — the caller treats
// it as unproven and fences.
var errVRAMUnproven = errors.New("vram measurement unavailable")

// vramProbe reports free VRAM on a card (INV-arbiter-6: the arbiter proves
// positive exact-card VRAM/drain before load). The production view reads nvml;
// tests inject a fake.
type vramProbe interface {
	// FreeMB returns the free VRAM in megabytes on cardID at now. It returns an
	// error when the measurement cannot be taken — the caller treats that as
	// "unknown", never a fabricated zero.
	FreeMB(cardID string, now time.Time) (int, error)
}
