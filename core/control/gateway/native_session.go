package gateway

import (
	"net/http"
	"regexp"
	"strings"
)

// Native-session extraction (INV-gateway-9).
//
// INV-gateway-9 keeps two identities strictly separate:
//
//   - the actual native session, read ONLY from the `x-opencode-session-id`
//     header (OpenCode installs it for the actual child), is admitted into the
//     durable row as `native_session` (an advisory identity carried as row
//     data; the continuation state machine that once read it was deleted by
//     the 2026-10-28 operator ruling). A missing or malformed value disables
//     it for the admission (empty native session) — it never 400s, never
//     invents a model, never replaces session_id, never cancels dispatch.
//
//   - `X-Session-Id` / `x-opencode-session` remain fork-ROOT affinity: they
//     feed `session_id` (and the session-lock / parent-job derivation), never
//     the native-session identity.
//
// The canonical job id (the queue's deriveJobID) includes neither header's
// value; adding the header across a restart/retry adopts the existing job
// without changing its canonical id (INV-queue-1).

// nativeSession is the pair of identities extracted from a chat request
// (INV-gateway-9). Native is the actual-child continuation identity (advisory);
// fork is the fork-root affinity identity (session_id / session-lock).
type nativeSession struct {
	// Native is the actual native session, admitted as the continuation
	// identity (empty when the header is absent, malformed, or over the cap).
	Native string
	// Fork is the fork-root session identity (session_id). Empty when absent.
	Fork string
}

// extractNativeSession reads the two distinct session identities from the chat
// request's headers (INV-gateway-9). It returns empty values for either when
// the header is absent, malformed, or over the length cap — the fail-safe
// direction, never an error.
func extractNativeSession(r *http.Request) nativeSession {
	ns := nativeSession{
		Native: validatedNativeSession(r.Header.Get("x-opencode-session-id")),
		Fork:   validatedForkSession(r.Header.Get("X-Session-Id")),
	}
	// x-opencode-session is a second fork-root affinity header; use it only
	// when X-Session-Id is absent, so the two never conflate.
	if ns.Fork == "" {
		ns.Fork = validatedForkSession(r.Header.Get("x-opencode-session"))
	}
	return ns
}

// nativeSessionGrammar is the INV-gateway-9 admission grammar for the native
// session (and, per the comment below, the fork session): an alnum seed then
// up to 127 of [A-Za-z0-9_.:-], i.e. up to 128 chars total. A value outside
// this grammar reads as absent — the continuation preference is disabled,
// never invented, and never a 400 (INV-gateway-9).
var nativeSessionGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// validatedNativeSession returns the actual native session only from the
// x-opencode-session-id header, validated against the INV-gateway-9 grammar
// (trimmed, non-empty, within the grammar). Anything else (absent, blank,
// malformed by grammar) yields empty — the continuation preference is disabled,
// never invented (INV-gateway-9).
func validatedNativeSession(h string) string {
	v := trimSpace(h)
	if v == "" || !nativeSessionGrammar.MatchString(v) {
		return ""
	}
	return v
}

// validatedForkSession returns the fork-root affinity session identity,
// validated against the same grammar as the native session (a token; anything
// else reads as absent — the fail-safe direction, never an error, INV-gateway-9).
func validatedForkSession(h string) string {
	v := trimSpace(h)
	if v == "" || !nativeSessionGrammar.MatchString(v) {
		return ""
	}
	return v
}

// trimSpace trims surrounding whitespace for robust decoding of a header value.
func trimSpace(s string) string { return strings.TrimSpace(s) }
