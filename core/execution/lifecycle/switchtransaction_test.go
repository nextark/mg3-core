package lifecycle

// INV-execution-19 tests: the remote profile switch transaction. Every fake
// speaks the REAL control wire (installer/device-b's HTTP-over-ssh message shape via
// device.Response.Encode and the typed bodies' device.StrictBody validation) through
// the real device.Client — the production decode path runs in every test (D14:
// real boundary shapes, no parallel stub). Failure injection reaches each
// named transaction phase (observation, flip, post-verify, rollback).

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/device"
)

// fakeSwitchChannel is a scripted Channel speaking the real wire: each call
// returns the next scripted HTTP/1.1 message (or a transport error) and every
// request line is recorded for phase assertions.
type fakeSwitchChannel struct {
	mu    sync.Mutex
	lines []string
	calls []switchCall
	next  int
}

type switchCall struct {
	response  []byte // the wire message to return
	transport error  // a transport error instead of a message
}

func (f *fakeSwitchChannel) Do(_ context.Context, requestLine string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, requestLine)
	if f.next >= len(f.calls) {
		return nil, fmt.Errorf("switch fake: unexpected call %q (script exhausted)", requestLine)
	}
	c := f.calls[f.next]
	f.next++
	return c.response, c.transport
}

// wireOK encodes one 200 response carrying a typed body (StrictBody proves
// the body is a legal wire shape before the test sends it).
func wireOK(t *testing.T, body any) []byte {
	t.Helper()
	raw, err := device.StrictBody(body)
	if err != nil {
		t.Fatalf("StrictBody(%T): %v", body, err)
	}
	return wireMessage(t, 200, raw)
}

// wireErr encodes one non-2xx response carrying the device's exact reason.
func wireErr(t *testing.T, status int, reason string) []byte {
	t.Helper()
	raw, err := device.StrictBody(device.ErrorBody{Error: reason})
	if err != nil {
		t.Fatalf("StrictBody(ErrorBody): %v", err)
	}
	return wireMessage(t, status, raw)
}

func wireMessage(t *testing.T, status int, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := (device.Response{Status: status, Body: raw}).Encode(&buf); err != nil {
		t.Fatalf("encode response: %v", err)
	}
	return buf.Bytes()
}

// The fixture pins (the registry's registered profile set) and statuses.
const (
	fxEntry   = "remote-device-b"
	fxOwner   = "actor-remote-device-b"
	fxModel   = "/var/lib/mg3/models/model-small.gguf"
	fxChat    = "/var/lib/mg3/models/model-medium-distill/model-Q4_K_M.gguf"
	fxContext = 65536
)

func fxRegistered() map[string]SwitchTarget {
	return map[string]SwitchTarget{
		"model-small": {Model: fxModel, ContextTokens: fxContext},
		"model-chat":      {Model: fxChat, ContextTokens: 43008},
	}
}

// statusReady renders a ready device status (DecodeStatus requires the model
// + positive context identity on ready).
func statusReady(profile, model string, ctxTokens int, busy bool) device.Status {
	return device.Status{State: "ready", Profile: profile, Model: model,
		ContextTokens: ctxTokens, Busy: busy, PID: 7}
}

// switchFixture is one test's switcher + fakes.
type switchFixture struct {
	clock    *switchClock
	latch    *SwitchLatch
	channel  *fakeSwitchChannel
	switcher *Switcher
	reported []string
	logged   []string
}

type switchClock struct{ now time.Time }

func (c *switchClock) Now() time.Time          { return c.now }
func (c *switchClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newSwitchFixture(t *testing.T, calls ...switchCall) *switchFixture {
	t.Helper()
	fx := &switchFixture{
		clock:   &switchClock{now: time.Unix(1_730_000_000, 0)},
		latch:   NewSwitchLatch(60 * time.Second),
		channel: &fakeSwitchChannel{calls: calls},
	}
	sw, err := NewSwitcher(SwitcherOptions{
		Entry:      fxEntry,
		Owner:      fxOwner,
		Registered: fxRegistered(),
		Control:    device.Client{Ch: fx.channel},
		Latch:      fx.latch,
		Now:        fx.clock.Now,
		Report: func(entry, profile string) {
			fx.reported = append(fx.reported, entry+"="+profile)
		},
		Log: func(line string) { fx.logged = append(fx.logged, line) },
	})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}
	fx.switcher = sw
	return fx
}

// okEvidence is the fully positive actor-side evidence.
func okEvidence() SwitchEvidence {
	return SwitchEvidence{Owner: fxOwner, NoDemand: false, LoadedSatisfies: false}
}

// The happy path script: observe model-chat ready+idle, flip to model-small (with the KV
// receipts), post-verify model-small identity-matched.
func happyScript(t *testing.T) []switchCall {
	t.Helper()
	tr := device.TransitionResult{
		Status:    statusReady("model-small", fxModel, fxContext, false),
		KVSave:    &device.SaveReceipt{NSaved: 1, Filename: "/run/mg3-device-b-kv/slot0"},
		KVRestore: &device.RestoreReceipt{NRestored: 1, Filename: "/run/mg3-device-b-kv/slot0"},
	}
	return []switchCall{
		{response: wireOK(t, statusReady("model-chat", fxChat, 43008, false))},
		{response: wireOK(t, tr)},
		{response: wireOK(t, statusReady("model-small", fxModel, fxContext, false))},
	}
}

// TestSwitcherConstructionRequiresEverySeam: a missing seam or identity is a
// construction error, never a silent default (fail-closed startup).
func TestSwitcherConstructionRequiresEverySeam(t *testing.T) {
	base := SwitcherOptions{
		Entry: fxEntry, Owner: fxOwner, Registered: fxRegistered(),
		Control: device.Client{Ch: &fakeSwitchChannel{}}, Latch: NewSwitchLatch(time.Minute),
		Now: time.Now, Report: func(string, string) {}, Log: func(string) {},
	}
	broken := map[string]func(*SwitcherOptions){
		"entry":      func(o *SwitcherOptions) { o.Entry = "" },
		"owner":      func(o *SwitcherOptions) { o.Owner = "" },
		"registered": func(o *SwitcherOptions) { o.Registered = nil },
		"bad pin":    func(o *SwitcherOptions) { o.Registered = map[string]SwitchTarget{"x": {}} },
		"control":    func(o *SwitcherOptions) { o.Control = nil },
		"latch":      func(o *SwitcherOptions) { o.Latch = nil },
		"now":        func(o *SwitcherOptions) { o.Now = nil },
		"report":     func(o *SwitcherOptions) { o.Report = nil },
		"log":        func(o *SwitcherOptions) { o.Log = nil },
	}
	for name, breakIt := range broken {
		opts := base
		breakIt(&opts)
		if _, err := NewSwitcher(opts); err == nil {
			t.Errorf("NewSwitcher with missing %s: accepted, want construction error", name)
		}
	}
	if _, err := NewSwitcher(base); err != nil {
		t.Fatalf("NewSwitcher(valid): %v", err)
	}
}

// TestSwitchRefusesWithoutActorOwnership: a caller that is not the entry's
// serial actor is refused BY NAME before any device call — and a refused
// transaction never latches (it never began).
func TestSwitchRefusesWithoutActorOwnership(t *testing.T) {
	fx := newSwitchFixture(t)
	ev := okEvidence()
	ev.Owner = "actor-other"
	_, err := fx.switcher.Run(context.Background(), "model-small", ev)
	if !IsRefusalCode(err, CodeSwitchNotOwner) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchNotOwner)
	}
	if len(fx.channel.lines) != 0 {
		t.Errorf("device calls %v, want none (a refused transaction never begins)", fx.channel.lines)
	}
	if fx.latch.Latched() {
		t.Error("a precondition refusal must never latch (a refusal is not a failed switch)")
	}
}

// TestSwitchRefusesWithRunningJob: a running job on the entry refuses the
// switch BY NAME, before any device call.
func TestSwitchRefusesWithRunningJob(t *testing.T) {
	fx := newSwitchFixture(t)
	ev := okEvidence()
	ev.RunningJob = "job-42"
	_, err := fx.switcher.Run(context.Background(), "model-small", ev)
	if !IsRefusalCode(err, CodeSwitchRunningJob) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchRunningJob)
	}
	if !strings.Contains(err.Error(), "job-42") {
		t.Errorf("refusal %q must name the running job", err)
	}
	if len(fx.channel.lines) != 0 || fx.latch.Latched() {
		t.Errorf("device calls %v / latched %v: want none and no latch", fx.channel.lines, fx.latch.Latched())
	}
}

// TestSwitchRefusesWithUnresolvedOwnership: open ownership claims refuse the
// switch BY NAME (unknown or unproven ownership is not authority).
func TestSwitchRefusesWithUnresolvedOwnership(t *testing.T) {
	fx := newSwitchFixture(t)
	ev := okEvidence()
	ev.UnresolvedOwnership = []string{"owner-b", "owner-a"}
	_, err := fx.switcher.Run(context.Background(), "model-small", ev)
	if !IsRefusalCode(err, CodeSwitchUnresolvedOwnership) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchUnresolvedOwnership)
	}
	if !strings.Contains(err.Error(), "owner-a") || !strings.Contains(err.Error(), "owner-b") {
		t.Errorf("refusal %q must name the exact claims", err)
	}
	if len(fx.channel.lines) != 0 || fx.latch.Latched() {
		t.Errorf("device calls %v / latched %v: want none and no latch", fx.channel.lines, fx.latch.Latched())
	}
}

// TestSwitchRefusesUnknownProfile: an unregistered target is refused BY NAME
// and never selected blind.
func TestSwitchRefusesUnknownProfile(t *testing.T) {
	fx := newSwitchFixture(t)
	_, err := fx.switcher.Run(context.Background(), "not-registered", okEvidence())
	if !IsRefusalCode(err, CodeSwitchUnknownProfile) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchUnknownProfile)
	}
	if len(fx.channel.lines) != 0 || fx.latch.Latched() {
		t.Errorf("device calls %v / latched %v: want none and no latch", fx.channel.lines, fx.latch.Latched())
	}
}

// TestSwitchRefusesWithoutPositiveIdle: the positive-idle precondition — a
// busy endpoint, a stopped endpoint and an UNOBSERVABLE endpoint all refuse
// BY NAME (absence of evidence never reads idle), and none latches (nothing
// began). A stopped endpoint is the cold-start path, never a warm switch.
func TestSwitchRefusesWithoutPositiveIdle(t *testing.T) {
	cases := []struct {
		name string
		call switchCall
	}{
		{"busy", switchCall{response: wireOK(t, statusReady("model-chat", fxChat, 43008, true))}},
		{"stopped", switchCall{response: wireOK(t, device.Status{State: "stopped", Profile: "model-chat", PID: 0})}},
		{"unobservable", switchCall{transport: fmt.Errorf("ssh: connection refused")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSwitchFixture(t, tc.call)
			_, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
			if !IsRefusalCode(err, CodeSwitchNotIdle) {
				t.Fatalf("err = %v, want %s", err, CodeSwitchNotIdle)
			}
			if len(fx.channel.lines) != 1 || fx.channel.lines[0] != "GET /status" {
				t.Errorf("device calls %v, want exactly the one status observation", fx.channel.lines)
			}
			if fx.latch.Latched() {
				t.Error("a precondition refusal must never latch")
			}
		})
	}
}

// TestSwitchRefusesWhileLatchedWithinBackoff: a latched failure refuses within
// its backoff BY NAME — and the same run PROCEEDS once the backoff expired
// (the latch must never freeze the actor).
func TestSwitchRefusesWhileLatchedWithinBackoff(t *testing.T) {
	fx := newSwitchFixture(t, happyScript(t)...)
	fx.latch.Fail(fx.clock.Now())
	_, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if !IsRefusalCode(err, CodeSwitchLatched) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchLatched)
	}
	if len(fx.channel.lines) != 0 {
		t.Errorf("device calls %v, want none while latched", fx.channel.lines)
	}
	fx.clock.Advance(61 * time.Second)
	if _, err := fx.switcher.Run(context.Background(), "model-small", okEvidence()); err != nil {
		t.Fatalf("run after the backoff: %v, want the switch to proceed", err)
	}
}

// TestSwitchLatchClearsOnNoDemand (clear condition 1): a latched failure is
// moot when no demand remains — the latch clears and the request proceeds
// WITHIN the backoff.
func TestSwitchLatchClearsOnNoDemand(t *testing.T) {
	fx := newSwitchFixture(t, happyScript(t)...)
	fx.latch.Fail(fx.clock.Now())
	ev := okEvidence()
	ev.NoDemand = true
	if _, err := fx.switcher.Run(context.Background(), "model-small", ev); err != nil {
		t.Fatalf("run with no demand remaining: %v, want the latch to clear", err)
	}
	if fx.latch.Latched() {
		t.Error("latch still set after the no-demand clear condition")
	}
}

// TestSwitchLatchClearsWhenLoadedSatisfies (clear condition 2): the loaded
// profile satisfying the request clears the latch within the backoff.
func TestSwitchLatchClearsWhenLoadedSatisfies(t *testing.T) {
	fx := newSwitchFixture(t, happyScript(t)...)
	fx.latch.Fail(fx.clock.Now())
	ev := okEvidence()
	ev.LoadedSatisfies = true
	if _, err := fx.switcher.Run(context.Background(), "model-small", ev); err != nil {
		t.Fatalf("run with the loaded profile satisfying the request: %v, want the latch to clear", err)
	}
	if fx.latch.Latched() {
		t.Error("latch still set after the loaded-satisfies clear condition")
	}
}

// TestSwitchSelectFailureLatchesAndIsNeverBlindlyRetried: the flip's failure
// (the device refuses and rolls its own transition back) latches 60s, keeps
// the device's exact reason, never re-reports profile.state — and a second
// attempt within the backoff is refused, never re-attempted.
func TestSwitchSelectFailureLatchesAndIsNeverBlindlyRetried(t *testing.T) {
	fx := newSwitchFixture(t,
		switchCall{response: wireOK(t, statusReady("model-chat", fxChat, 43008, false))},
		switchCall{response: wireErr(t, 409, "Device-B is busy; refusing model transition")},
	)
	_, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if err == nil || !strings.Contains(err.Error(), "Device-B is busy; refusing model transition") {
		t.Fatalf("err = %v, want the device's exact reason", err)
	}
	if !fx.latch.Latched() {
		t.Error("a failed flip must latch")
	}
	if len(fx.reported) != 0 {
		t.Errorf("reported %v, want no re-report on failure (state is never invented)", fx.reported)
	}
	// Never blindly retried: the second attempt within the backoff is refused.
	if _, err := fx.switcher.Run(context.Background(), "model-small", okEvidence()); !IsRefusalCode(err, CodeSwitchLatched) {
		t.Fatalf("second attempt: err = %v, want %s (no blind retry)", err, CodeSwitchLatched)
	}
}

// TestSwitchPostVerifyMismatchRollsBack: a post-verify identity mismatch (the
// device reports the new profile but the physical identity is not the
// registered pin) drives the compensating rollback Select back to the
// positively-observed previous selection, latches, reports nothing, and
// refuses BY NAME with the exact mismatch.
func TestSwitchPostVerifyMismatchRollsBack(t *testing.T) {
	fx := newSwitchFixture(t,
		switchCall{response: wireOK(t, statusReady("model-chat", fxChat, 43008, false))},
		switchCall{response: wireOK(t, device.TransitionResult{
			Status: statusReady("model-small", fxModel, fxContext, false),
			KVSave: &device.SaveReceipt{NSaved: 1, Filename: "/run/mg3-device-b-kv/slot0"},
		})},
		// Post-verify: the right name but the WRONG model path (pin drift).
		switchCall{response: wireOK(t, statusReady("model-small", "/wrong/model.gguf", fxContext, false))},
		// The compensating rollback to the observed previous selection.
		switchCall{response: wireOK(t, device.TransitionResult{
			Status: statusReady("model-chat", fxChat, 43008, false),
		})},
	)
	receipt, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if !IsRefusalCode(err, CodeSwitchIdentityMismatch) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchIdentityMismatch)
	}
	if !strings.Contains(err.Error(), "/wrong/model.gguf") {
		t.Errorf("refusal %q must name the observed identity", err)
	}
	if !receipt.RollbackAttempted || !receipt.RollbackOK {
		t.Errorf("receipt %+v, want the compensating rollback attempted and ok", receipt)
	}
	if receipt.Previous != "model-chat" {
		t.Errorf("receipt previous = %q, want the positively-observed model-chat", receipt.Previous)
	}
	if receipt.KVSave == nil || receipt.KVSave.NSaved != 1 {
		t.Errorf("receipt %+v, want the flip's KV save receipt retained", receipt)
	}
	if !fx.latch.Latched() {
		t.Error("a post-verify failure must latch")
	}
	if len(fx.reported) != 0 {
		t.Errorf("reported %v, want no re-report on failure", fx.reported)
	}
	lines := fx.channel.lines
	if len(lines) != 4 || lines[3] != "POST /control/select/model-chat" {
		t.Errorf("device calls %v, want the rollback select of the previous selection last", lines)
	}
}

// TestSwitchPostVerifyUnobservableRollsBack: a post-flip verification that
// cannot be observed at all is a failure too — rollback attempted, latched,
// and the error names both phases.
func TestSwitchPostVerifyUnobservableRollsBack(t *testing.T) {
	fx := newSwitchFixture(t,
		switchCall{response: wireOK(t, statusReady("model-chat", fxChat, 43008, false))},
		switchCall{response: wireOK(t, device.TransitionResult{
			Status: statusReady("model-small", fxModel, fxContext, false),
		})},
		switchCall{transport: fmt.Errorf("ssh: connection reset")},
		switchCall{response: wireOK(t, device.TransitionResult{
			Status: statusReady("model-chat", fxChat, 43008, false),
		})},
	)
	receipt, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if err == nil || !strings.Contains(err.Error(), "post-verify observation failed") {
		t.Fatalf("err = %v, want the post-verify observation failure", err)
	}
	if !receipt.RollbackAttempted || !receipt.RollbackOK {
		t.Errorf("receipt %+v, want the compensating rollback attempted and ok", receipt)
	}
	if !fx.latch.Latched() {
		t.Error("a post-verify failure must latch")
	}
	if len(fx.reported) != 0 {
		t.Errorf("reported %v, want no re-report on failure", fx.reported)
	}
}

// TestSwitchSuccessReportsAndRetainsReceipts: the happy path — flip, fresh
// identity-matched post-verify, the profile.state re-report, the retained KV
// receipts, and no latch.
func TestSwitchSuccessReportsAndRetainsReceipts(t *testing.T) {
	fx := newSwitchFixture(t, happyScript(t)...)
	receipt, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if receipt.Verified.Profile != "model-small" || receipt.Verified.Model != fxModel {
		t.Errorf("receipt verified = %+v, want the identity-matched model-small status", receipt.Verified)
	}
	if receipt.KVSave == nil || receipt.KVRestore == nil {
		t.Errorf("receipt %+v, want the device's KV save/restore receipts retained", receipt)
	}
	if len(fx.reported) != 1 || fx.reported[0] != fxEntry+"=model-small" {
		t.Errorf("reported %v, want one re-report (%s=model-small)", fx.reported, fxEntry)
	}
	if fx.latch.Latched() {
		t.Error("a verified switch must not latch")
	}
	lines := fx.channel.lines
	if len(lines) != 3 || lines[1] != "POST /control/select/model-small" {
		t.Errorf("device calls %v, want status / select / status", lines)
	}
}

// TestSwitchIdempotentWhenAlreadyLoaded: the target already loaded AND
// identity-matched is the idempotent no-op (P2's idempotent select): no flip
// is sent, the state is still re-reported.
func TestSwitchIdempotentWhenAlreadyLoaded(t *testing.T) {
	fx := newSwitchFixture(t,
		switchCall{response: wireOK(t, statusReady("model-small", fxModel, fxContext, false))},
	)
	receipt, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !receipt.AlreadyLoaded {
		t.Errorf("receipt %+v, want AlreadyLoaded", receipt)
	}
	if len(fx.channel.lines) != 1 {
		t.Errorf("device calls %v, want exactly the one status observation (no flip)", fx.channel.lines)
	}
	if len(fx.reported) != 1 || fx.reported[0] != fxEntry+"=model-small" {
		t.Errorf("reported %v, want the re-report", fx.reported)
	}
}

// TestSwitchRefusesRegistryDriftOnLoadedTarget: the loaded name matches the
// target but the physical identity does not match the registered pin —
// registry drift is refused BY NAME and never "fixed" by a blind re-select.
func TestSwitchRefusesRegistryDriftOnLoadedTarget(t *testing.T) {
	fx := newSwitchFixture(t,
		switchCall{response: wireOK(t, statusReady("model-small", "/drifted/model.gguf", fxContext, false))},
	)
	_, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
	if !IsRefusalCode(err, CodeSwitchIdentityMismatch) {
		t.Fatalf("err = %v, want %s", err, CodeSwitchIdentityMismatch)
	}
	if len(fx.channel.lines) != 1 || fx.latch.Latched() {
		t.Errorf("device calls %v / latched %v: want one observation and no latch (nothing began)", fx.channel.lines, fx.latch.Latched())
	}
}

// TestRolledBackNoticeDistinguishesCauseAndRollbackOutcome (P3 review
// residual): the rolled_back evidence line distinguishes the failure CAUSE
// (identity mismatch vs an unobservable post-verify) AND the compensating
// rollback outcome (restored vs failed) — one greppable code per case — while
// the receipt stays the authoritative record.
//
// MUTATION: collapsing the codes to one literal (the pre-fix behavior) breaks
// every non-default case below.
func TestRolledBackNoticeDistinguishesCauseAndRollbackOutcome(t *testing.T) {
	cases := []struct {
		name       string
		postVerify switchCall
		rollback   switchCall
		wantCode   string
	}{
		{
			name:       "mismatch, rollback restored",
			postVerify: switchCall{response: wireOK(t, statusReady("model-small", "/wrong/model.gguf", fxContext, false))},
			rollback:   switchCall{response: wireOK(t, device.TransitionResult{Status: statusReady("model-chat", fxChat, 43008, false)})},
			wantCode:   "switch_identity_mismatch_rolled_back",
		},
		{
			name:       "mismatch, rollback failed",
			postVerify: switchCall{response: wireOK(t, statusReady("model-small", "/wrong/model.gguf", fxContext, false))},
			rollback:   switchCall{transport: fmt.Errorf("ssh: connection reset")},
			wantCode:   "switch_identity_mismatch_rollback_failed",
		},
		{
			name:       "unobservable post-verify, rollback restored",
			postVerify: switchCall{transport: fmt.Errorf("ssh: connection reset")},
			rollback:   switchCall{response: wireOK(t, device.TransitionResult{Status: statusReady("model-chat", fxChat, 43008, false)})},
			wantCode:   "switch_postverify_unobservable_rolled_back",
		},
		{
			name:       "unobservable post-verify, rollback failed",
			postVerify: switchCall{transport: fmt.Errorf("ssh: connection reset")},
			rollback:   switchCall{transport: fmt.Errorf("ssh: connection reset")},
			wantCode:   "switch_postverify_unobservable_rollback_failed",
		},
		{
			name:       "not-ready post-verify, rollback restored",
			postVerify: switchCall{response: wireOK(t, device.Status{State: "stopped", Profile: "model-small"})},
			rollback:   switchCall{response: wireOK(t, device.TransitionResult{Status: statusReady("model-chat", fxChat, 43008, false)})},
			wantCode:   "switch_postverify_not_ready_rolled_back",
		},
		{
			name:       "not-ready post-verify, rollback failed",
			postVerify: switchCall{response: wireOK(t, device.Status{State: "stopped", Profile: "model-small"})},
			rollback:   switchCall{transport: fmt.Errorf("ssh: connection reset")},
			wantCode:   "switch_postverify_not_ready_rollback_failed",
		},
	}
	for _, tc := range cases {
		fx := newSwitchFixture(t,
			switchCall{response: wireOK(t, statusReady("model-chat", fxChat, 43008, false))},
			switchCall{response: wireOK(t, device.TransitionResult{
				Status: statusReady("model-small", fxModel, fxContext, false),
			})},
			tc.postVerify,
			tc.rollback,
		)
		_, err := fx.switcher.Run(context.Background(), "model-small", okEvidence())
		if err == nil {
			t.Fatalf("%s: Run succeeded, want the post-flip failure", tc.name)
		}
		var line string
		for _, l := range fx.logged {
			if strings.Contains(l, "phase=rolled_back") {
				line = l
			}
		}
		if !strings.Contains(line, "code="+tc.wantCode) {
			t.Errorf("%s: rolled_back evidence %q, want code=%s", tc.name, line, tc.wantCode)
		}
	}
}
