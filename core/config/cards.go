package config

import (
	"encoding/json"
	"fmt"
	"time"
)

// Card is one GPU identity and its resident-lane fact (INV-config-2). Every
// field is exposed only through the exported accessor below (INV-config-6).
type Card struct {
	id                  string
	uuid                string
	shortBDF            string
	longBDF             string
	vramFloorMB         int
	residentStartVRAMMB int
	residentLane        string
	residentModelKey    string
	// swappableModelKeys are the card's swappable peer runtimes (the retired
	// card_config.py `swappable_peer_units`: "exactly one of resident_unit /
	// these peers may be loaded at a time"). The card SERVES resident + peers
	// (the slot actor's serve-set); what is LOADED at a moment is the
	// lifecycle's swap transaction (Manager.Swap).
	swappableModelKeys  []string
	residentUnit        string
	flipHoldSecs        int
	heartbeatTimeout    int
	refusalFresh        int
	demandFresh         int
	flipCooloff         int
	managedIdleFlip     int
	externalBoundaryGrace int
	rootLaneHold        int
	abandonedIdle       int
	restoreGrace        int
	batchGap            int
	minTTL              int
	maxTTL              int
	hasBounds           bool
}

// ID is the card key the registry references it by.
func (c *Card) ID() string { return c.id }

// UUID is the operator-pinned GPU UUID.
func (c *Card) UUID() string { return c.uuid }

// ShortBDF is the short bus-device-function of the GPU.
func (c *Card) ShortBDF() string { return c.shortBDF }

// LongBDF is the fully-extended bus-device-function.
func (c *Card) LongBDF() string { return c.longBDF }

// VRAMFloorMB is the effective VRAM floor the arbiter proves before loading
// (INV-arbiter-6).
func (c *Card) VRAMFloorMB() int { return c.vramFloorMB }

// ResidentStartVRAMMB is the optional extra free-VRAM requirement for a cold resident launch.
func (c *Card) ResidentStartVRAMMB() int { return c.residentStartVRAMMB }

// ResidentLane is the lane that persists on the card (e.g. "model-chat").
func (c *Card) ResidentLane() string { return c.residentLane }

// ResidentModelKey is the model the resident lane loads, when the file names it.
func (c *Card) ResidentModelKey() string { return c.residentModelKey }

// SwappableModelKeys are the card's swappable peer runtime keys (empty = the
// card serves only its resident). Never defaulted (INV-config-4/6).
func (c *Card) SwappableModelKeys() []string {
	return append([]string(nil), c.swappableModelKeys...)
}

// ServeSet is the exact runtime-key set this card can serve: its resident
// model plus its swappable peers. It is the swap path's ONE membership
// definition — the execution actor's RuntimeSet gate (plane/cardclient) and
// the queue's named-model hold (INV-queue-14's serve-set release) both derive
// from THIS, so queue eligibility can never diverge from what the card can
// actually run. Members are opaque keys, compared never interpreted.
func (c *Card) ServeSet() []string {
	keys := make([]string, 0, 1+len(c.swappableModelKeys))
	if c.residentModelKey != "" {
		keys = append(keys, c.residentModelKey)
	}
	for _, k := range c.swappableModelKeys {
		if k != "" && k != c.residentModelKey {
			keys = append(keys, k)
		}
	}
	return keys
}

// Serves reports whether modelKey is a member of the card's ServeSet.
func (c *Card) Serves(modelKey string) bool {
	if modelKey == "" {
		return false
	}
	if c.residentModelKey == modelKey {
		return true
	}
	for _, k := range c.swappableModelKeys {
		if k == modelKey {
			return true
		}
	}
	return false
}

// ResidentUnit is the mg3-* systemd unit of the card's resident: the
// resident model's own `unit` (models.json), derived at load (CO-14,
// 2026-11-12: one model record, every local model names its unit). The
// unit-aware resident stop/restore and the warm adopt use it. "" = the
// resident model names no unit.
func (c *Card) ResidentUnit() string { return c.residentUnit }

// FlipHoldSecs is the post-flip hold window (INV-arbiter-5).
func (c *Card) FlipHoldSecs() (int, bool) { return c.flipHoldSecs, c.hasBounds }

// HeartbeatTimeoutSecs is the lease heartbeat timeout (INV-arbiter-8).
func (c *Card) HeartbeatTimeoutSecs() (int, bool) { return c.heartbeatTimeout, c.hasBounds }

// RefusalFreshSecs is the refusal cooloff window (mg3 REFUSAL_FRESH_SECS,
// INV-arbiter-11). The waiting-claim window is DemandFreshSecs.
func (c *Card) RefusalFreshSecs() (int, bool) { return c.refusalFresh, c.hasBounds }

// DemandFreshSecs is the waiting-claim freshness window (mg3
// DEMAND_FRESH_SECS, default 120).
func (c *Card) DemandFreshSecs() (int, bool) { return c.demandFresh, c.hasBounds }

// FlipCooloffSecs is the hot-model flip cool-off (operator 2026-10-29). The
// arbiter applies its compiled default (120) when the file omits the field or
// carries a non-positive value — absent/wrong never zeroes a grace.
func (c *Card) FlipCooloffSecs() (int, bool) { return c.flipCooloff, c.hasBounds }

// ManagedIdleFlipSecs is the managed idle-flip threshold (operator
// 2026-11-01) as the file carries it; ArbiterBounds.ManagedIdleFlip is the
// value with its default applied.
func (c *Card) ManagedIdleFlipSecs() (int, bool) { return c.managedIdleFlip, c.hasBounds }

// AbandonedIdleSecs is the G2 abandoned-idle fence (ABANDONED_IDLE_SECS=420).
// The arbiter applies its compiled default (420) when the file omits the field
// or carries a non-positive value.
func (c *Card) AbandonedIdleSecs() (int, bool) { return c.abandonedIdle, c.hasBounds }

// RestoreGraceSecs is how long a freed card waits before its owed resident
// restore (operator 2026-11-06). The arbiter applies its compiled default
// (60) when the file omits the field or carries a non-positive value.
func (c *Card) RestoreGraceSecs() (int, bool) { return c.restoreGrace, c.hasBounds }

// BatchGapSecs is the card's batch more-gap window (docs/BATCH_RELEASE_PLAN.md
// R3): while a batch job that said `more: true` has just ended, its model
// stays loaded for at most this window against a WEAKER waiter — a stronger
// waiter always ships at once. The arbiter applies its compiled default (540)
// when the file omits the field or carries a non-positive value; the default
// is the measured p90 gap between consecutive same-model grants of a batch
// persona with a backlog (2026-11-26 journal, card-a-vision p90 507 s, rounded
// to 540), recorded on the key's `_comment` in the deployed config/cards.json.
func (c *Card) BatchGapSecs() (int, bool) { return c.batchGap, c.hasBounds }

// RootLaneHoldSecs is the card's post-turn root-lane keep-warm window (the P0
// root lane, operator 2026-12-14, docs/GRACE.md §3.1): after the operator's
// P0 turn finishes, the card stays warm this long for his follow-up — nobody
// else takes it unless the operator releases it early. The arbiter applies its
// compiled default (180) when the file omits the field or carries a
// non-positive value.
func (c *Card) RootLaneHoldSecs() (int, bool) { return c.rootLaneHold, c.hasBounds }

// MinTTL is the lease minimum TTL (INV-arbiter-9).
func (c *Card) MinTTL() (int, bool) { return c.minTTL, c.hasBounds }

// MaxTTL is the lease maximum TTL (INV-arbiter-9).
func (c *Card) MaxTTL() (int, bool) { return c.maxTTL, c.hasBounds }

// ArbiterBounds returns the per-card arbiter bounds as a struct when the file
// carries them (INV-config-2); the bool reports whether any bound is present.
func (c *Card) ArbiterBounds() (ArbiterBounds, bool) {
	return ArbiterBounds{
		FlipHoldSecs:            c.flipHoldSecs,
		HeartbeatTimeout:        c.heartbeatTimeout,
		RefusalFresh:            c.refusalFresh,
		DemandFresh:             c.demandFresh,
		FlipCooloffSecs:         c.flipCooloff,
		ManagedIdleFlipSecs:     c.managedIdleFlip,
		ExternalBoundaryGraceSecs: c.externalBoundaryGrace,
		RootLaneHoldSecs:        c.rootLaneHold,
		AbandonedIdleSecs:       c.abandonedIdle,
		RestoreGraceSecs:        c.restoreGrace,
		BatchGapSecs:            c.batchGap,
		MinTTL:                  c.minTTL,
		MaxTTL:                  c.maxTTL,
	}, c.hasBounds
}

// ArbiterBounds is the set of per-card arbiter bounds (INV-arbiter-5/8/9/11).
// The grace knobs (FlipCooloffSecs/ManagedIdleFlipSecs/AbandonedIdleSecs/
// RestoreGraceSecs) are
// data with compiled defaults at the arbiter (a non-positive/absent value never
// zeroes a grace).
type ArbiterBounds struct {
	FlipHoldSecs            int `json:"flip_hold_secs"`
	HeartbeatTimeout        int `json:"heartbeat_timeout_secs"`
	RefusalFresh            int `json:"refusal_fresh_secs"`
	DemandFresh             int `json:"demand_fresh_secs"`
	FlipCooloffSecs         int `json:"flip_cooloff_secs"`
	ManagedIdleFlipSecs     int `json:"managed_idle_flip_secs"`
	ExternalBoundaryGraceSecs int `json:"external_boundary_grace_secs"`
	RootLaneHoldSecs        int `json:"root_lane_hold_secs"`
	AbandonedIdleSecs       int `json:"abandoned_idle_secs"`
	RestoreGraceSecs        int `json:"restore_grace_secs"`
	BatchGapSecs            int `json:"batch_gap_secs"`
	MinTTL                  int `json:"min_ttl_secs"`
	MaxTTL                  int `json:"max_ttl_secs"`
}

// DefaultManagedIdleFlip is the managed idle-flip threshold's ABSENT-CONFIG
// default (operator 2026-11-01: "when the managed holder is idle (not actively
// in a job), let a same-or-higher-priority external request flip it at the
// next cycle instead of parking 300s"). The value is the measured p95 of the
// coder's tool-call gaps (operator 2026-11-02: 671 gaps, p90 2 s, p95 28 s; a
// flip inside a gap costs the coder a ~2 min reload) and is also the post-ESC
// grace. config/cards.json `managed_idle_flip_secs` carries it per card.
const DefaultManagedIdleFlip = 30 * time.Second

// ManagedIdleFlip is the card's managed idle-flip threshold: the configured
// `managed_idle_flip_secs`, or DefaultManagedIdleFlip when the field is absent
// or non-positive (a missing value never zeroes a grace). It is the one reader
// both sides use: the arbiter's idle flip and its ask-again hint, and the slot's
// same-priority park grace (CO-63), so the two cannot disagree on a card.
func (b ArbiterBounds) ManagedIdleFlip() time.Duration {
	if b.ManagedIdleFlipSecs > 0 {
		return time.Duration(b.ManagedIdleFlipSecs) * time.Second
	}
	return DefaultManagedIdleFlip
}

// decode reads a card entry, reading the id from the element's own "id" key in
// array form. Object form supplies the id via setID. The GPU identity is taken
// verbatim from the file: the uuid is never defaulted or regenerated from the
// registry id (INV-config-2), and the bdf spellings (bdf, short_bdf/long_bdf)
// are aliases of one operator-pinned value.
func (c *Card) decode(raw json.RawMessage) error {
	var r rawCard
	if err := json.Unmarshal(raw, &r); err != nil {
		return newConfigError("cards", fmt.Sprintf("invalid card: %v", err))
	}
	c.id = firstNonEmpty(r.Id, r.UUID)
	c.uuid = r.UUID
	c.shortBDF = firstNonEmpty(r.ShortBDF, r.BDF)
	c.longBDF = firstNonEmpty(r.LongBDF, r.BDF)
	c.vramFloorMB = firstNonZero(r.VRAMFloorMB, r.VRAMFloorMBAlt)
	c.residentStartVRAMMB = r.ResidentStartVRAMMB
	if c.residentStartVRAMMB < 0 {
		return newConfigError("cards.resident_start_vram_mb", "must be non-negative")
	}
	c.residentLane = r.ResidentLane
	c.residentModelKey = r.ResidentModelKey
	c.swappableModelKeys = r.SwappableModelKeys
	if len(r.ResidentUnit) > 0 {
		return newConfigError("cards.resident_unit",
			"resident_unit is retired (CO-14): a card names only its resident model, and that model's own `unit` (models.json) is its runner")
	}
	c.hasBounds = r.FlipHoldSecs != 0 || r.HeartbeatTimeout != 0 ||
		r.RefusalFreshSecs != 0 || r.DemandFreshSecs != 0 || r.MinTTL != 0 || r.MaxTTL != 0 ||
		r.FlipCooloffSecs != 0 || r.ManagedIdleFlipSecs != 0 || r.AbandonedIdleSecs != 0 ||
		r.RestoreGraceSecs != 0 || r.BatchGapSecs != 0 || r.ExternalBoundaryGraceSecs != 0 ||
		r.RootLaneHoldSecs != 0
	c.flipHoldSecs = r.FlipHoldSecs
	c.heartbeatTimeout = r.HeartbeatTimeout
	c.refusalFresh = r.RefusalFreshSecs
	c.demandFresh = r.DemandFreshSecs
	c.flipCooloff = r.FlipCooloffSecs
	c.managedIdleFlip = r.ManagedIdleFlipSecs
	c.externalBoundaryGrace = r.ExternalBoundaryGraceSecs
	c.rootLaneHold = r.RootLaneHoldSecs
	c.abandonedIdle = r.AbandonedIdleSecs
	c.restoreGrace = r.RestoreGraceSecs
	c.batchGap = r.BatchGapSecs
	c.minTTL = r.MinTTL
	c.maxTTL = r.MaxTTL
	return nil
}

func (c *Card) setID(id string) { c.id = id }

func decodeCard(raw json.RawMessage) (Card, error) {
	var c Card
	err := c.decode(raw)
	return c, err
}

// rawCard accepts the contract field names (uuid, bdf, vram_floor_mb) and the
// deployed aliases (id for the entry key in array form, short_bdf/long_bdf for
// the one pinned bdf, min_vram_mb). The id is a registry key, never an identity
// substitute: uuid and bdf come only from their own fields (INV-config-2).
type rawCard struct {
	Id                  string   `json:"id"`
	UUID                string   `json:"uuid"`
	ShortBDF            string   `json:"short_bdf"`
	LongBDF             string   `json:"long_bdf"`
	BDF                 string   `json:"bdf"`
	VRAMFloorMB         int      `json:"vram_floor_mb"`
	VRAMFloorMBAlt      int      `json:"min_vram_mb"`
	ResidentStartVRAMMB int      `json:"resident_start_vram_mb"`
	ResidentLane        string   `json:"resident_lane"`
	ResidentModelKey    string   `json:"resident_model_key"`
	SwappableModelKeys  []string `json:"swappable_model_keys"`
	// ResidentUnit is read only to refuse the retired field by name (decode).
	ResidentUnit            json.RawMessage `json:"resident_unit"`
	FlipHoldSecs            int             `json:"flip_hold_secs"`
	HeartbeatTimeout        int             `json:"heartbeat_timeout_secs"`
	RefusalFreshSecs        int             `json:"refusal_fresh_secs"`
	DemandFreshSecs         int             `json:"demand_fresh_secs"`
	FlipCooloffSecs         int             `json:"flip_cooloff_secs"`
	ManagedIdleFlipSecs     int             `json:"managed_idle_flip_secs"`
	ExternalBoundaryGraceSecs int             `json:"external_boundary_grace_secs"`
	RootLaneHoldSecs        int             `json:"root_lane_hold_secs"`
	AbandonedIdleSecs       int             `json:"abandoned_idle_secs"`
	RestoreGraceSecs        int             `json:"restore_grace_secs"`
	BatchGapSecs            int             `json:"batch_gap_secs"`
	MinTTL                  int             `json:"min_ttl_secs"`
	MaxTTL                  int             `json:"max_ttl_secs"`
}
