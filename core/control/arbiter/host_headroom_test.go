package arbiter

import "testing"

func TestDeclaredFreeHeadroomPreservesBothFloors(t *testing.T) {
	t.Parallel()
	const admitted = 36507222016 + 3491192832
	// 02:15:24 available was already net of the 3 GiB host reserve.
	for _, tc := range []struct {
		name                     string
		avail, reserve, declared int64
		unknown                  string
		want                     bool
	}{
		{"historical figures with explicit headroom", 39906439168 + 3*gib, 3 * gib, 4 * gib, "", true},
		{"old declaration stays additive", 39906439168 + 3*gib, 3 * gib, 0, "", false},
		{"model floor still applies", admitted - 1, 3 * gib, 4 * gib, "", false},
		{"larger host floor still applies", admitted, 5 * gib, 4 * gib, "", false},
		{"unknown never fits", 55 * gib, 3 * gib, 4 * gib, "unreadable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := ramLedger{available: tc.avail, reserve: tc.reserve, unknown: tc.unknown}
			if fit, _, _ := l.fit(admitted, ramCredit{freeHeadroom: tc.declared}); fit != tc.want {
				t.Fatalf("fit = %v, want %v", fit, tc.want)
			}
		})
	}
}

func TestSharedHeadroomIsReprovedByRootPreflight(t *testing.T) {
	t.Parallel()
	l := ramLedger{reserve: 5 * gib}
	if got := l.excludedStartFloor(34*gib, 2*gib, ramCredit{freeHeadroom: 4 * gib}); got != 37*gib {
		t.Fatalf("ticket = %d, want 30 GiB use + 2 GiB other reservations + 5 GiB free", got)
	}
}
