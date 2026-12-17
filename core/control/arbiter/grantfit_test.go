package arbiter

// grantfit_test.go: AA-6 (CORE_REQUESTS 2026-11-26) — a grant logs its host-RAM
// fit numbers as a refusal does, and a grant whose runtime record cannot be
// completed is refused, never answered granted-without-record.
//
// Mutation notes (the plan's §3): reverting the fitLine return (empty on admit)
// makes the first two tests fail on the missing figures; reverting the
// invalid-record refusal (the granted-with-nil-record path answered granted)
// makes the third answer granted.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// TestGrantedExternalClaimCarriesTheFitLine: a ledger-on arbiter, a fitting
// external need refused by the blanket rule, then admitted by the ledger — the
// granted external_claim line carries the ledger's exact figures as
// host_ram_admitted need/reserved/available, the refusal line's own shape.
func TestGrantedExternalClaimCarriesTheFitLine(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	// The exclusion's own lease (the an excluded runtime shape): it arms the host lock, so
	// the blanket rule refuses a declared render on ANY card — the ledger is
	// the only path that admits it, and the admission weighs RAM.
	f.grantProfileS(t, 2, 31*gib)
	f.avail = 30 * gib // after an excluded runtime loaded; it may still grow 3 GiB
	var logged strings.Builder
	f.a.logf = func(format string, args ...any) { logged.WriteString(sprintf(format, args...)) }
	f.a.extOutcome = nil
	flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 2, 18*gib)
	res := f.a.Acquire(flux)
	if res.State != "granted" {
		t.Fatalf("an 18 GiB render beside an excluded runtime with the ledger on = %q (%+v), want granted", res.State, res.Refusal)
	}
	got := logged.String()
	if !strings.Contains(got, "external_claim") {
		t.Fatalf("no external_claim line logged, got %q", got)
	}
	if !strings.Contains(got, sprintf("host_ram_admitted need=%d reserved=", 18*gib)) {
		t.Fatalf("the granted line must carry the admission's fit figures (host_ram_admitted need=… reserved=… available=…), got %q", got)
	}
	if !strings.Contains(got, "outcome=granted") {
		t.Fatalf("the line must be the grant's, got %q", got)
	}
}

// TestGrantedManagedClaimCarriesTheFitLine: a managed zero-need unit admitted
// beside a live exclusion carries host_ram_undeclared_need=0 (it took no fit;
// the line says so honestly), and a managed need>0 unit admitted beside an
// exclusion through the ledger's fit carries the ledger's figures.
func TestGrantedManagedClaimCarriesTheFitLine(t *testing.T) {
	t.Parallel()
	// (a) the zero-need shape: model-1-class, declares 0, runs beside the
	// exclusion on the other card — the honest no-fit line.
	f := newZeroRAMArb(t, reserve4, 0, false)
	f.avail = 55 * gib
	grantPeerLease(t, f)
	var logged strings.Builder
	f.a.logf = func(format string, args ...any) { logged.WriteString(sprintf(format, args...)) }
	azReq := reqUnit(thirdCard, "az", zeroRAMKey, 2, 1001)
	res := f.a.Acquire(azReq)
	if res.State != "granted" {
		t.Fatalf("the zero-need managed unit = %q (%+v), want granted", res.State, res.Refusal)
	}
	// The grant's own line: the spare event carries the honest no-fit line
	// (AA-6 — a grant logs its figures as a refusal does; a managed grant that
	// never logged a wait logs no managed_claim line, CO-12, so the spare
	// event IS the grant's line).
	if !strings.Contains(logged.String(), "host_lock_spared") || !strings.Contains(logged.String(), "host_ram_undeclared_need=0") {
		t.Fatalf("the zero-need grant must carry the honest no-fit line on its spare line, got %q", logged.String())
	}

	// (b) the managed need>0 shape: an EXCLUDED admission the ledger admits by
	// fit (the INV-arbiter-13 path) — its grant line carries the figures. A
	// managed non-excluded request beside the exclusion keeps INV-arbiter-12's
	// blanket rule (the ledger weighs declared EXTERNAL needs and excluded
	// admissions; AA-6's clause names those two admits).
	g := newLedgerArb(t, reserve4)
	var logged2 strings.Builder
	g.a.logf = func(format string, args ...any) { logged2.WriteString(sprintf(format, args...)) }
	g.avail = 55 * gib
	excludedRuntimeReq := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
	excluded_runtime := g.a.Acquire(excludedRuntimeReq)
	if excluded_runtime.State != "granted" {
		t.Fatalf("an excluded runtime on a free host = %q (%+v), want granted", excluded_runtime.State, excluded_runtime.Refusal)
	}
	if !strings.Contains(logged2.String(), sprintf("host_ram_admitted need=%d", 34*gib)) {
		t.Fatalf("the excluded grant must carry the ledger's fit figures, got %q", logged2.String())
	}
}

// TestGrantWithAnInvalidRuntimeRecordIsRefused: a grant whose runtime record
// cannot be completed is refused naming runtime_record_invalid, never answered
// granted-without-record (AA-6's second clause). The record cannot be completed
// when the identity it must name is not one the registry can mint: a grant on
// a card with no configured resident mints a record whose runtime identity is
// empty, which the record's own Validate refuses — the grant path answers the
// named refusal instead of granted-with-no-record.
func TestGrantWithAnInvalidRuntimeRecordIsRefused(t *testing.T) {
	t.Parallel()
	// The fixture's card serves a registered resident, so build a registry whose
	// third card names no resident: a plain grant's record falls back to the
	// card's resident key, finds nothing, and the record is invalid.
	dir := t.TempDir()
	if raw, err := os.ReadFile(filepath.Join("regdir", "personas.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "personas.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join("regdir", "models.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "models.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cards := `{
  "cards": [
    {"uuid": "` + fixtureCard + `", "bdf": "00000000:03:00.0",
     "vram_floor_mb": 1000, "resident_lane": "model-coding",
     "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
     "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200}
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(cards), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	vr := newFakeVram()
	vr.free[fixtureCard] = 40000
	a, err := NewWithDeps(reg, []string{fixtureCard}, nil, newFakeLiveness(), vr, newRegistryHostram(reg), "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	// Drive the grant path: an EXTERNAL request (no unit) on the card with no
	// configured resident — the plain-start record's runtime identity falls
	// back to the card's resident key, finds nothing, and the record's Validate
	// refuses an empty runtime. The decision answers the named refusal, never
	// granted-with-no-record.
	req := render(fixtureCard, "gpu-nosuchresid", "probe", 2, 0)
	req.HostRAMBytes = 0
	res := a.Acquire(req)
	if res.State == "granted" {
		t.Fatalf("a grant whose record cannot be completed answered granted; want the named refusal, grant=%+v", res.Grant)
	}
	if res.Refusal == nil || !strings.Contains(res.Refusal.Message, "runtime_record_invalid") {
		t.Fatalf("the refusal must name runtime_record_invalid, got %+v", res.Refusal)
	}
	// And no row stands behind it: a second ask is refused the same way, never
	// answered by a lease the first refusal left behind.
	res2 := a.Acquire(req)
	if res2.State == "granted" {
		t.Fatalf("the refused grant left a row behind: a second ask answered granted, grant=%+v", res2.Grant)
	}
}
