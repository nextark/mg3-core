// Package config implements the MG3 config registry: the single source of
// physical and routing identity (models, cards, personas), loaded and
// validated from three versioned JSON files at install time and reload.
//
// The registry owns every fact the scheduler needs to name who runs where, and
// exposes it only through typed readers. Scheduler code references a persona or
// a capability, never a model name or a card number (INV-config-5); the readers
// here are the only place identity is reachable, so every knob has exactly one
// named reader (INV-config-6).
//
// The schema is the frozen contract at docs/contracts/config-registry.md. The
// three files are models.json (physical artifact facts), cards.json (GPU
// identities, VRAM floors, resident lanes, the queue's per-band wait windows),
// and personas.json (persona -> model/capability/card chain/sampling/priority).
// A file that fails validation names the exact gap
// (INV-config-4). There is exactly one binding concept: the PERSONA (the
// registry's persona runtime entry); the former "role" vocabulary is removed.
//
// ## Named readers (INV-config-6)
//
// Every value the registry exposes is returned through an exported accessor
// method, and each accessor is the one and only reader of its backing field.
// The accessors fall into five groups:
//
//   - Registry: Load, Version, ModelCount, CardCount, PersonaCount,
//     UnknownTopLevel, UnknownKeys, Model, Card, Persona, PersonaNames,
//     ModelForPersona, CardByBDF, NamedModel, Slots, Slot, BandWaitSecs, BandWaits,
//     CapabilityUniverse, CardArbiterBounds, JobWallClockSeconds and
//     HostRAMReserveBytes (the cards.json `host` block's reserve for the
//     arbiter's host-RAM ledger, INV-arbiter-13; ok=false when absent).
//     BandWaitSecs is the single owner of the per-band wait windows
//     (INV-queue-6, docs/QUEUE_PLAN.md R2; BandWaits is the whole table for
//     display). JobWallClockSeconds is the single owner of the job
//     wall-clock bound (INV-config-13): the seconds one job's run may take at
//     the slot boundary (INV-execution-14; 0 disables). CardArbiterBounds
//     returns the per-card arbiter bounds when the file carries them.
//     ModelForPersona is the dispatch lookup for the persona's model binding
//     (INV-config-10).
//   - Model: ID, Path, Quantization, Context, KVType, MTP, Vision,
//     SizeBytes, HostRAMExclusion, HoldsCards/Holds, HostRAMBytes (the declared
//     peak host-RAM anon need, required with a unit — INV-arbiter-13).
//   - Card: ID, UUID, ShortBDF, LongBDF, VRAMFloorMB, ResidentLane,
//     ResidentModelKey, FlipHoldSecs, HeartbeatTimeoutSecs, RefusalFreshSecs,
//     DemandFreshSecs, FlipCooloffSecs, ManagedIdleFlipSecs, AbandonedIdleSecs,
//     RestoreGraceSecs, MinTTL, MaxTTL (the arbiter-bound accessors return a
//     value and a bool that reports whether the bound is present; the four grace knobs carry
//     compiled defaults at the arbiter).
//   - Persona: Name, Capabilities, Model, CardChain, Sampling, Priority,
//     NeverHardPinned, and the optional runtime-entry properties
//     RuntimePinned, Port, OwnedResponseWait, ThinkingBudgetTokens, RawLane,
//     MemoryIndex, TimeoutSecs (zero/absent means not set, never a silent
//     policy default; INV-config-10). Priority exposes Default (the persona's
//     default priority, the scheduling ladder's fallback when a request
//     declares none — operator ruling 2026-10-28; the former
//     `interactive_floor` key died with the P2-cap concept).
//   - Slot: Name, Host, Port, Endpoint, Enabled, Model, Advertised, Wake,
//     IdleGraceSeconds (the loaded-backend idle-grace window; renamed from
//     cold_start_grace_secs, whose spelling is now rejected by name),
//     SwitchBackoffSecs, Drain, Profiles. Profile: Name, Model, ContextTokens,
//     GPUKV, SHA256, Binary, MMProj. Artifact: Path, SHA256. Together they
//     are the INV-config-8 `profiles` registry and INV-config-14's pinned
//     whole-file digest discipline; Registry.NamedModel resolves the opaque
//     named_model identity set (a registered model or profile,
//     INV-queue-14's exact-name namespace).
//
// A knob with no reader would fail CI; keep every new field reachable through
// exactly one of these accessors.
//
// The schema is STRICT: the pre-rename roles.json shape (route/preferred_cards
// spellings, "role"/"roles" keys) is rejected by name (TestOldShapeRejected in
// the contract tests). A persona's model binding and card_chain field are
// required at install, and card_chain is ordered and non-empty — a missing or
// empty chain names its gap (the queue's empty-chain fail-safe is runtime
// defense-in-depth, never a config shape).
package config
