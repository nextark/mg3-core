package lifecycle

import "time"

// ProfilePolicy is the remote-slot profile policy (INV-execution-12): the Device-A
// residency rules (an internal design note §4.1 rules 3 and 4, live-
// verified in the Python the original 2026-10-24/25):
//
//   - rule 3 (chat anchor): chat runs only on the already-loaded chat anchor
//     and NEVER forces a model switch ("model-o IF LOADED");
//   - rule 4 (idle return): an idle backend left on a coding profile settles
//     back to the chat anchor after the idle grace — with NO demand required
//     ("even if no chat requested").
type ProfilePolicy struct {
	// Anchor is the chat anchor profile (the model chat personas bind to).
	Anchor string
	// IdleGrace is the idle-grace window before the idle return (config
	// idle_grace_seconds; the Device-A deployment sets 300s).
	IdleGrace time.Duration
}

// ChatDecision is one chat-demand decision (INV-execution-12).
type ChatDecision struct {
	// Run: the chat demand may run now (rule 3 — only on the already-loaded
	// chat anchor).
	Run bool
	// SwitchTo is the profile switch the demand requests. For chat it is
	// ALWAYS empty: chat never forces a model switch (rule 3).
	SwitchTo string
}

// Chat decides a chat demand (rule 3): run only on the already-loaded chat
// anchor. The decision never names a switch — a chat demand NEVER forces a
// model switch. An unconfigured anchor refuses chat (fail closed: "chat runs
// only on the anchor" with no anchor means nowhere). Both INV-execution-12
// rules are decided without any demand-side pressure.
func (p ProfilePolicy) Chat(loaded string) ChatDecision {
	return ChatDecision{Run: p.Anchor != "" && loaded == p.Anchor, SwitchTo: ""}
}

// IdleReturn reports the profile an idle backend settles back to (rule 4), or
// "" when it must stay. It fires after the idle grace on a non-anchor profile
// with NO demand required — but a live demand keeps the backend where it is
// (the backend is not idle then). The rule holds without any chat demand.
func (p ProfilePolicy) IdleReturn(loaded string, idleFor time.Duration, demand bool) string {
	if demand || p.Anchor == "" || loaded == "" || loaded == p.Anchor {
		return ""
	}
	if idleFor < p.IdleGrace {
		return ""
	}
	return p.Anchor
}

// Switch decides the profile switch target for one idle-wait observation
// (INV-execution-12's rules 3/4 plus INV-execution-18's named-demand
// preemption), or "" when the backend must stay. It is the pure decision half;
// the wiring half (core/execution/lifecycle's IdleRuntime) feeds it the
// real-work activity clock and the standing named-profile demand.
//
// demanded is the registered profile the standing unmet named demand names
// ("" when no standing unmet demand exists); preempt is the queue's verdict
// on that demand's row (wire.ProfileDemand.Preempt, docs/QUEUE_PLAN.md
// A.2-11/A.4: a stronger aged band than the loaded profile's queued work, or
// a foreign job past its band's window); unmetFor is how long that demand
// has been CONTINUOUSLY unmet and preemptDelay the configured preemption
// bound (INV-execution-18; 0 disables preemption).
//
//   - no unmet named demand (demanded == "" or naming the loaded profile):
//     BYTE-IDENTICAL to IdleReturn — the grace and the anchor flip are
//     exactly the pure policy's (rule 4, thrash protection intact);
//   - the queue says the demand preempts: its profile is the target at once
//     (the serial actor applies a switch only between jobs, rule 1);
//   - live work in flight (demand): the backend is not idle, stay (rule 4's
//     demand clause, both branches);
//   - unmet named demand reaching preemptDelay: it PREEMPTS the idle grace
//     (INV-execution-18) — a persistent unmet named demand outranks thrash
//     protection and its profile is the target;
//   - unmet named demand below the preemption delay: the idle grace still
//     governs every switch ("the grace is honored on every switch"), and once
//     the grace expires the DEMAND's profile is the target (the named demand
//     outranks the idle-return to the anchor); before that, stay.
func (p ProfilePolicy) Switch(loaded string, idleFor time.Duration, demand bool, demanded string, preempt bool, unmetFor, preemptDelay time.Duration) (target string, preempted bool) {
	if demanded == "" || demanded == loaded {
		return p.IdleReturn(loaded, idleFor, demand), false
	}
	if preempt {
		return demanded, true
	}
	if demand {
		return "", false
	}
	if preemptDelay > 0 && unmetFor >= preemptDelay {
		return demanded, true
	}
	if idleFor >= p.IdleGrace {
		return demanded, false
	}
	return "", false
}
