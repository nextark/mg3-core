package arbiter

import (
	"sort"
	"time"
)

// The host-RAM ledger (INV-arbiter-13, operator 2026-11-14: "why would we
// block something on RAM that doesn't need RAM"; "yes fix all of that stuff ram
// budget"). It amends INV-arbiter-12's blanket rule, under which every
// an excluded runtime-class lease refused every Persona-A lease on both cards and vice versa.
//
// Every consumer mg3 admits declares its peak host-RAM need in bytes (anon,
// never page cache): a managed runtime in models.json `host_ram_bytes`, an
// external borrower in its acquire body. The ledger is DERIVED state, rebuilt
// at every decision like hostLockHolder, from these holders:
//   - each card's loaded runtime, and each live managed lease's runtime that is
//     not loaded yet (one runtime is one holder);
//   - each host-RAM-excluded runtime whose unit is not positively stopped;
//   - every live external lease, together ONE holder: the external runtime
//     (Comfy), its declarations summed against its slice's anon;
//   - the external runtime up with no lease, counted at its usage only;
//   - host leases (hostLeaseHolders), none until that packet lands.
// A holder reserves its growth, max(0, declared - used); an unreadable usage
// reserves its whole declaration. A request with need n fits iff
//
//	n + Σ reserved(other holders) <= MemAvailable - reserve
//
// where the reserve is the host's one config fact for what nobody declares
// (cards.json host.ram_reserve_bytes). A holder the grant itself replaces (a
// swap's stopped runtime, a held card's loaded runtime, the external runtime an
// excluded admission shuts down) leaves the sum and its usage returns to the
// available figure, since its stop runs before the start. Unknown never fits:
// no probe answer for MemAvailable, no reserve, no figure for a runtime, an
// unreadable lease row or excluded residency.
//
// A composition with no probe (SetHostRAMProbe never called) has no ledger:
// every request is undeclared and INV-arbiter-12's blanket rule applies, as
// before 2026-11-14. Production wires it (core/cmd/mg3-control).

// HostRAMProbe is the host's measured RAM truth the ledger reads (wired in
// core/cmd/mg3-control, faked in tests). Every answer is in bytes.
type HostRAMProbe struct {
	// Available reads /proc/meminfo MemAvailable.
	Available func() (int64, error)
	// Anon reads one systemd unit's cgroup anon (memory.stat `anon`); a
	// positively stopped unit reads 0.
	Anon func(unit string) (int64, error)
	// ExternalAnon reads the external runtime's anon (Comfy's whole slice).
	ExternalAnon func() (int64, error)
}

// SetHostRAMProbe wires the ledger's host facts. A probe missing any reader is
// not a probe: the ledger stays off rather than half-measure.
func (a *Arbiter) SetHostRAMProbe(p HostRAMProbe) {
	if p.Available == nil || p.Anon == nil || p.ExternalAnon == nil {
		a.ramProbe = nil
		return
	}
	a.ramProbe = &p
}

// ledgerOn reports whether this composition accounts host RAM.
func (a *Arbiter) ledgerOn() bool { return a.ramProbe != nil }

// declaredExternal reports an unnamed borrower that declared its need: the
// ledger admits it; an undeclared one keeps INV-arbiter-12's blanket rule.
func (a *Arbiter) declaredExternal(req Request) bool {
	return a.ledgerOn() && req.Unit == "" && req.HostRAMBytes > 0
}

// ramHolder is one ledger holder.
type ramHolder struct {
	name     string           // journal and test name: a runtime key, "external", "host:<id>"
	runtime  string           // the model key of a runtime holder, "" otherwise
	owners   map[string]int64 // the external holder's live leases and their declarations
	declared int64
	used     int64
	usedRead bool // the usage reading succeeded
	// undeclared marks an undeclared lease inside the external holder: the
	// slice's anon is then no measure of the declared leases' growth, so they
	// reserve in full.
	undeclared bool
	warm       bool // the external runtime up with no lease: counted at its usage only
}

// reserved is the growth the holder may still take.
func (h *ramHolder) reserved() int64 {
	switch {
	case h.warm:
		return 0
	case !h.usedRead || h.undeclared:
		return h.declared
	case h.declared > h.used:
		return h.declared - h.used
	}
	return 0
}

// ramLedger is one decision's view of the host.
type ramLedger struct {
	available int64 // MemAvailable
	reserve   int64
	holders   []*ramHolder
	unknown   string // non-empty: a fact is unreadable and nothing fits
}

// ramCredit names what a grant replaces, or a yield would free.
type ramCredit struct {
	runtimes     map[string]bool // runtime holders the grant stops (their usage returns)
	owner        string          // an external lease the grant replaces or the yield releases
	evictWarm    bool            // the external runtime shut down when it has no lease left
	freeHeadroom int64           // included in this excluded start’s declared need
}

// fit reports whether need fits beside every holder the credit does not
// replace, with the reserved growth and the available figure it was weighed
// against (MemAvailable minus the reserve, plus credited usage).
func (l *ramLedger) fit(need int64, cr ramCredit) (ok bool, reserved, available int64) {
	if l.unknown != "" {
		return false, 0, 0
	}
	// The same free bytes can satisfy both floors. Preserve the greater of
	// the host reserve and the floor already part of this launch's need.
	available = l.available - l.reserve + min(l.reserve, cr.freeHeadroom)
	for _, h := range l.holders {
		if h.runtime != "" && cr.runtimes[h.runtime] {
			if h.usedRead {
				available += h.used
			}
			continue
		}
		e := h
		if _, ok := h.owners[cr.owner]; ok && cr.owner != "" {
			e = h.without(cr.owner)
		}
		if e.warm && cr.evictWarm {
			if e.usedRead {
				available += e.used
			}
			continue
		}
		reserved += e.reserved()
	}
	return need+reserved <= available, reserved, available
}

// excludedStartFloor is what root preflight re-proves after the card clears.
// Legacy declarations keep the existing ticket contract.
func (l *ramLedger) excludedStartFloor(need, reserved int64, cr ramCredit) int64 {
	if cr.freeHeadroom > 0 {
		return need + reserved + max(0, l.reserve-cr.freeHeadroom)
	}
	return need + reserved
}

// without is the external holder with one lease released: its declaration
// leaves the sum, and with no lease left the runtime is warm.
func (h *ramHolder) without(owner string) *ramHolder {
	c := *h
	c.owners = map[string]int64{}
	c.declared = 0
	c.undeclared = false
	for o, n := range h.owners {
		if o == owner {
			continue
		}
		c.owners[o] = n
		c.declared += n
		c.undeclared = c.undeclared || n == 0
	}
	c.warm = len(c.owners) == 0
	return &c
}

// withExternal is the ledger with one more external lease declared: a request
// about to be granted, weighed against a waiting claim.
func (l *ramLedger) withExternal(owner string, need int64) *ramLedger {
	c := *l
	c.holders = nil
	found := false
	for _, h := range l.holders {
		if h.name != "external" {
			c.holders = append(c.holders, h)
			continue
		}
		e := *h
		e.owners = map[string]int64{owner: need}
		for o, n := range h.owners {
			if o != owner {
				e.owners[o] = n
			}
		}
		e.declared = 0
		e.undeclared = false
		for _, n := range e.owners {
			e.declared += n
			e.undeclared = e.undeclared || n == 0
		}
		e.warm = false
		c.holders = append(c.holders, &e)
		found = true
	}
	if !found {
		c.holders = append(c.holders, &ramHolder{name: "external", owners: map[string]int64{owner: need}, declared: need})
	}
	return &c
}

// buildLedger rebuilds the ledger from the lease rows, the loaded runtimes and
// the probe. It is only called with the ledger on.
func (a *Arbiter) buildLedger(now time.Time) *ramLedger {
	l := &ramLedger{}
	reserve, ok := a.reg.HostRAMReserveBytes()
	if !ok {
		l.unknown = "host_ram_reserve_unconfigured"
		return l
	}
	l.reserve = reserve
	avail, err := a.hostMemo.askRamAvailable(a.ramProbe.Available)
	if err != nil {
		l.unknown = "mem_available_unreadable"
		return l
	}
	l.available = avail
	runtimes := map[string]*ramHolder{}
	addRuntime := func(key string) {
		if key == "" || runtimes[key] != nil || l.unknown != "" {
			return
		}
		m, ok := a.reg.Model(key)
		if !ok || m.HostRAMBytes() < 0 {
			l.unknown = "host_ram_undeclared=" + key
			return
		}
		h := &ramHolder{name: key, runtime: key, declared: m.HostRAMBytes()}
		if u := a.reg.ManagedUnits()[key]; u != nil {
			if used, err := a.hostMemo.askAnon(u.Name, a.ramProbe.Anon); err == nil {
				h.used, h.usedRead = used, true
			}
		}
		runtimes[key] = h
	}
	ext := &ramHolder{name: "external", owners: map[string]int64{}}
	for _, card := range a.cards {
		addRuntime(a.loadedRuntimeKey(card))
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			l.unknown = "lease_rows_unreadable=" + card
			return l
		}
		for _, row := range rows {
			h := holderFromRow(row, card, a.liveness, a.hostram, now)
			if !h.leaseLive(a.checkerFor(card), now) {
				continue
			}
			if h.role != "" {
				addRuntime(h.role)
				continue
			}
			ext.owners[h.id] = h.hostRAMBytes
			ext.declared += h.hostRAMBytes
			ext.undeclared = ext.undeclared || h.hostRAMBytes == 0
		}
	}
	if rt, err := a.loadedExcludedRuntime(); err != nil {
		l.unknown = "excluded_residency_unreadable"
		return l
	} else {
		addRuntime(rt)
	}
	if l.unknown != "" {
		return l
	}
	keys := make([]string, 0, len(runtimes))
	for k := range runtimes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		l.holders = append(l.holders, runtimes[k])
	}
	up := len(ext.owners) > 0
	if !up && a.externalUp != nil {
		// Unknown reads as up: an unread Comfy is counted, never assumed gone.
		// A6: the up-read is the hold's picture (one ask per hold; the ledger
		// is built at most once per hold by its callers, so this changes the
		// answer for no one — it removes the duplicate forks).
		upProbe := a.externalUp
		isUp, err := a.hostMemo.askExternalUp(upProbe)
		up = err != nil || isUp
		ext.warm = up
	}
	if up {
		if used, err := a.hostMemo.askExternalAnon(a.ramProbe.ExternalAnon); err == nil {
			ext.used, ext.usedRead = used, true
		}
		l.holders = append(l.holders, ext)
	}
	l.holders = append(l.holders, a.hostLeaseHolders(now)...)
	return l
}

// hostLeaseHolders are the live host leases (RAM-light CPU work on the host,
// the arbiter TODO's 2026-11-14 entry): a holder kind of their own, declared
// and measured like the others. Their route and verification are the next
// packet; until it lands there are none.
func (a *Arbiter) hostLeaseHolders(time.Time) []*ramHolder { return nil }

// servingCard is the card whose serve set holds a runtime (config truth).
func (a *Arbiter) servingCard(key string) string {
	for _, card := range a.cards {
		if c, ok := a.reg.Card(card); ok && c.Serves(key) {
			return card
		}
	}
	return ""
}

// claimNeed is what a waiting claim needs: its runtime's figure for a managed
// claim, its declaration for an external one (0 = undeclared).
func (a *Arbiter) claimNeed(c waitClaim) int64 {
	if c.Unit == "" {
		return c.HostRAMBytes
	}
	if m, ok := a.reg.Model(c.Unit); ok {
		return m.HostRAMBytes()
	}
	return 0
}

// replacedBy is what a request for unit on card stops before it starts: the
// card's loaded runtime (a swap or flip) and, for a runtime that holds other
// cards, theirs; an excluded runtime also replaces its own unit if it is up.
func (a *Arbiter) replacedBy(card, unit string) map[string]bool {
	out := map[string]bool{}
	if unit != "" {
		out[unit] = true
	}
	if loaded := a.loadedRuntimeKey(card); loaded != "" && loaded != unit && !a.isExcluded(loaded) {
		out[loaded] = true
	}
	for _, held := range a.heldCards(unit) {
		if loaded := a.loadedRuntimeKey(held); loaded != "" {
			out[loaded] = true
		}
	}
	return out
}

// runtimeCredit uses the same declaration for exclusion admission, waiting
// reservations and boundary-yield fit. Without explicit headroom the full
// host reserve is additive.
func (a *Arbiter) runtimeCredit(card, unit string) ramCredit {
	cr := ramCredit{runtimes: a.replacedBy(card, unit)}
	if m, ok := a.reg.Model(unit); ok {
		cr.freeHeadroom = m.HostRAMFreeHeadroomBytes()
	}
	return cr
}

// claimCredit is what a waiting claim's grant would replace.
func (a *Arbiter) claimCredit(card string, c waitClaim) ramCredit {
	cr := a.runtimeCredit(card, c.Unit)
	if c.Unit == "" {
		cr.owner = c.OwnerID
	} else {
		cr.evictWarm = a.isExcluded(c.Unit)
	}
	return cr
}

// ramYieldOwed reports whether releasing holder h makes a waiting claim fit that
// does not fit now (INV-arbiter-13's renewal yield): only then is the claim
// waiting on the RAM h holds. An undeclared claim is no ledger demand.
func (a *Arbiter) ramYieldOwed(l *ramLedger, card string, c waitClaim, h *holder) bool {
	need := a.claimNeed(c)
	if need <= 0 {
		return false
	}
	cr := a.claimCredit(card, c)
	if ok, _, _ := l.fit(need, cr); ok {
		return false
	}
	if h.role != "" {
		cr.runtimes[h.role] = true
	} else {
		if cr.owner != "" && cr.owner != h.id {
			// The claim's own lease and the yielding one are both released.
			return a.fitsWithoutTwo(l, need, cr, h.id)
		}
		cr.owner = h.id
	}
	ok, _, _ := l.fit(need, cr)
	return ok
}

// fitsWithoutTwo weighs an external claim that would replace its own lease
// once another external holder released its lease too.
func (a *Arbiter) fitsWithoutTwo(l *ramLedger, need int64, cr ramCredit, released string) bool {
	trimmed := *l
	trimmed.holders = nil
	for _, h := range l.holders {
		if _, ok := h.owners[released]; ok {
			trimmed.holders = append(trimmed.holders, h.without(released))
			continue
		}
		trimmed.holders = append(trimmed.holders, h)
	}
	ok, _, _ := trimmed.fit(need, cr)
	return ok
}

// fitWhy is the named refusal of a request that does not fit. It names the
// runtimes the credit returned and the usage each added to available
// ("unread" adds nothing), or "-": on 2026-11-16 a zero credit and a real one
// read the same, and the refusal was blamed on a credit it had applied.
func fitWhy(l *ramLedger, need, reserved, available int64, cr ramCredit) string {
	if l.unknown != "" {
		return "host_ram_unknown=" + l.unknown
	}
	credited := ""
	for _, h := range l.holders {
		if h.runtime == "" || !cr.runtimes[h.runtime] {
			continue
		}
		if credited != "" {
			credited += ","
		}
		if h.usedRead {
			credited += sprintf("%s:%d", h.runtime, h.used)
		} else {
			credited += h.runtime + ":unread"
		}
	}
	if credited == "" {
		credited = "-"
	}
	return sprintf("host_ram_fit need=%d reserved=%d available=%d credited=%s", need, reserved, available, credited)
}
