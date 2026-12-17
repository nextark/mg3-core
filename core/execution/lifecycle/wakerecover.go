package lifecycle

// The wake-recover executor (INV-execution-10's demand-path relaunch): the
// slot actor's Options.Recover seam over the entry's device control channel.
// A wake whose readiness probe found the endpoint down runs ONE bounded
// relaunch attempt here — single-flight per instance, paced by an attempt
// cooldown, and safe on a live box because the device pack's own launch-
// authority guard sits inside Start (installer/device-a: ready is a no-op, and a
// stopped box relaunches only on positively refused + no pending quit + a
// byte-identical NAMED startup — "a timeout, loading response or unrecognized
// startup is not permission to launch", the original device_control.py recover()).
//
// Pacing divergence (recorded on purpose): the original's recover() enforces a
// 600s cooldown between device launches; that pacing belongs to the not-yet-
// ported watchdog loop and is NOT implemented here. This is the DEMAND path's
// pacing: DefaultWakeRecoverCooldown (60s since the last attempt's start or
// failure) keeps the normal wake storm (the device-a client's 2s wake poll) from
// hammering the app loader.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DefaultWakeRecoverCooldown is the demand path's attempt pacing (see the
// file comment for the original's 600s watchdog divergence): a wake inside the
// window since the last attempt's start or failure is suppressed with
// evidence, never a new launch attempt.
const DefaultWakeRecoverCooldown = 60 * time.Second

// wakeRecoverBound bounds one relaunch attempt (the device pack's 300s
// readyTimeout plus probe margin).
const wakeRecoverBound = 320 * time.Second

// The typed wake_recover evidence vocabulary (WakeRecoverNotice.Line): one
// line per wake attempt, greppable.
const (
	WakeOutcomeRecovered  = "recovered"
	WakeOutcomeSuppressed = "suppressed"
	WakeOutcomeDenied     = "denied"
	WakeOutcomeFailed     = "failed"
)

// The typed short codes of the wake_recover line: the suppression reasons,
// the generic launch failure, and — for a denied attempt — the device pack's
// own LaunchDenialCode echoed verbatim.
const (
	WakeCodeCooldown   = "cooldown"
	WakeCodeInFlight   = "in_flight"
	WakeCodeStartError = "start_error"
)

// Typed suppression results (a suppressed wake is a typed outcome, never a
// silent no-op): ErrWakeRecoverBusy reports a wake that arrived while an
// attempt was in flight (fire-and-forget demand — the caller's bounded retry
// re-drives it); ErrWakeRecoverCooling reports a wake inside the attempt
// cooldown.
var (
	ErrWakeRecoverBusy    = errors.New("wake_recover: suppressed code=in_flight: a relaunch attempt is already in flight")
	ErrWakeRecoverCooling = errors.New("wake_recover: suppressed code=cooldown: wake inside the attempt cooldown")
)

// WakeRecoverNotice is the typed log evidence of one wake-recover
// adjudication (exactly one line per call).
type WakeRecoverNotice struct {
	// Outcome is the closed adjudication: recovered | suppressed | denied |
	// failed.
	Outcome string
	// Code is the typed short code ("" when recovered): cooldown | in_flight
	// | start_error, or the device pack's own denial code echoed.
	Code string
	// Detail names the exact gap ("" when recovered).
	Detail string
}

// Line renders the structured, greppable evidence line:
// `wake_recover outcome=recovered code= detail=""`.
func (n WakeRecoverNotice) Line() string {
	return fmt.Sprintf("wake_recover outcome=%s code=%s detail=%q",
		n.Outcome, n.Code, n.Detail)
}

// LaunchDenial is the typed launch-authority denial shape: the device pack's
// launch guard (installer/device-a's Start) returns one when its evidence does not
// authorize a launch. It is asserted STRUCTURALLY so this executor stays
// device-pack agnostic; the denial's own code names the reason in the
// evidence line.
type LaunchDenial interface {
	error
	LaunchDenialCode() string
}

// NewWakeRecover builds the actor's relaunch seam over the device control
// channel. Single-flight per instance: while one attempt runs, another wake
// returns ErrWakeRecoverBusy immediately (never two concurrent relaunches);
// a wake inside the cooldown of the last attempt (its start or failure)
// returns ErrWakeRecoverCooling. The attempt is ctl.Start(ctx) under
// wakeRecoverBound. Every call renders exactly one typed evidence line and
// Start's error propagates unchanged (a typed denial stays detectable through
// LaunchDenial).
func NewWakeRecover(ctl DeviceControl, cooldown time.Duration, log func(string)) func(ctx context.Context) error {
	if cooldown <= 0 {
		cooldown = DefaultWakeRecoverCooldown
	}
	var mu sync.Mutex
	inFlight := false
	var lastAttempt time.Time
	emit := func(outcome, code, detail string) {
		if log != nil {
			log(WakeRecoverNotice{Outcome: outcome, Code: code, Detail: detail}.Line())
		}
	}
	return func(ctx context.Context) error {
		mu.Lock()
		if inFlight {
			mu.Unlock()
			emit(WakeOutcomeSuppressed, WakeCodeInFlight,
				"a relaunch attempt is already in flight; this wake is dropped (fire-and-forget demand, the caller re-drives it)")
			return ErrWakeRecoverBusy
		}
		now := time.Now()
		if !lastAttempt.IsZero() && now.Sub(lastAttempt) < cooldown {
			mu.Unlock()
			emit(WakeOutcomeSuppressed, WakeCodeCooldown,
				fmt.Sprintf("wake inside the %s attempt cooldown (%s since the last attempt); paced, never launched",
					cooldown, now.Sub(lastAttempt).Round(time.Millisecond)))
			return ErrWakeRecoverCooling
		}
		inFlight = true
		lastAttempt = now // the cooldown anchors at the attempt's start …
		mu.Unlock()

		bound, cancel := context.WithTimeout(ctx, wakeRecoverBound)
		defer cancel()
		_, err := ctl.Start(bound)

		mu.Lock()
		inFlight = false
		if err != nil {
			lastAttempt = time.Now() // … and at its failure: pace from the failure
		}
		mu.Unlock()

		if err == nil {
			emit(WakeOutcomeRecovered, "", "")
			return nil
		}
		var denial LaunchDenial
		if errors.As(err, &denial) {
			emit(WakeOutcomeDenied, denial.LaunchDenialCode(), err.Error())
			return err
		}
		emit(WakeOutcomeFailed, WakeCodeStartError, err.Error())
		return err
	}
}
