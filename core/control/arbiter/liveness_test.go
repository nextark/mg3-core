package arbiter

// liveness_test.go — the owner-identity parser's field contract (INV-arbiter-1:
// PID + start-ticks). Field 22 (starttime) is the identity half; field 21
// (itrealvalue, hardcoded 0 on Linux) is NOT — reading it recorded 0 for every
// owner, which made every holder provably-dead and the owner proof never
// prove (the 2026-10-29 fix's regression guard).

import "testing"

// TestParseProcStatStartTimeReadsField22 pins the parse against the real
// /proc/<pid>/stat layout: a comm in parentheses (spaces allowed), then the
// leading separator, then fields 3.. — starttime is field 22.
func TestParseProcStatStartTimeReadsField22(t *testing.T) {
	// The fixture is the kernel's exact shape: pid (comm with spaces) then
	// fields 3..52. starttime (field 22) = 48626397; field 21 (itrealvalue)
	// = 0 — the exact wrong value the old index read.
	line := "1234 (my worker) S 1 1234 1234 0 -1 4194304 100 0 0 0 5 7 0 0 20 0 11 0 48626397 226377728 1234 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0"
	if got := parseProcStatStartTime([]byte(line)); got != 48626397 {
		t.Fatalf("starttime = %d, want 48626397 (field 22 — never field 21's 0)", got)
	}

	// NEG: a comm with parentheses inside is still resolved from the LAST
	// closing paren (the kernel's comm-quoting rule).
	nested := "9 (a )b() S 1 9 9 0 -1 0 0 0 0 0 0 0 0 20 0 1 0 0 111 0 0 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0"
	if got := parseProcStatStartTime([]byte(nested)); got != 111 {
		t.Fatalf("starttime with a parenthesized comm = %d, want 111", got)
	}

	// NEG: malformed input reads 0 (the caller treats it as not-live).
	if got := parseProcStatStartTime([]byte("no parens here")); got != 0 {
		t.Fatalf("malformed stat line = %d, want 0", got)
	}
}
