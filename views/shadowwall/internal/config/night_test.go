package config

import (
	"testing"
	"time"
)

// The night light's schedule: day is 0, night is 1, the ramps run linearly from the
// edges, and a span across midnight counts the small hours as night.
func TestNightStrengthFollowsTheSchedule(t *testing.T) {
	t.Parallel()
	n := Night{Enabled: true, From: 19 * 60, To: 7 * 60, Kelvin: 3600, Ramp: 45 * time.Minute}
	at := func(h, m int) time.Time { return time.Date(2026, 11, 3, h, m, 0, 0, time.Local) }
	for _, tc := range []struct {
		h, m int
		want float64
	}{
		{12, 0, 0}, {18, 59, 0}, {19, 0, 0}, {19, 15, 1.0 / 3}, {19, 45, 1}, {23, 30, 1},
		{0, 0, 1}, {3, 0, 1}, {6, 15, 1}, {6, 30, 2.0 / 3}, {7, 0, 0}, {8, 0, 0},
	} {
		if got := n.Strength(at(tc.h, tc.m)); got < tc.want-0.01 || got > tc.want+0.01 {
			t.Errorf("at %02d:%02d strength = %.3f, want %.3f", tc.h, tc.m, got, tc.want)
		}
	}
	if got := (Night{}).Strength(at(23, 0)); got != 0 {
		t.Errorf("a wall without a night light shifts: %v", got)
	}
	sharp := Night{Enabled: true, From: 22 * 60, To: 6 * 60, Kelvin: 3600}
	if got := sharp.Strength(at(22, 0)); got != 1 {
		t.Errorf("without ramps the night starts whole: %v", got)
	}
}

// The schedule on the wire: clock times, a white point from candlelight to daylight,
// ramps that fit the span; an absent section is no night light at all.
func TestNightValidation(t *testing.T) {
	t.Parallel()
	good := nightFile{Enabled: true, From: "19:00", To: "07:00", Kelvin: 3600, RampMinutes: 45}
	n, err := validateNight(good)
	if err != nil || !n.Enabled || n.From != 19*60 || n.To != 7*60 || n.Kelvin != 3600 || n.Ramp != 45*time.Minute {
		t.Fatalf("good schedule = %+v, %v", n, err)
	}
	if n, err := validateNight(nightFile{}); err != nil || n.Enabled {
		t.Fatalf("an absent section should be a wall without a night light, got %+v, %v", n, err)
	}
	for name, bad := range map[string]nightFile{
		"clock":   {Enabled: true, From: "7pm", To: "07:00", Kelvin: 3600},
		"same":    {Enabled: true, From: "19:00", To: "19:00", Kelvin: 3600},
		"cold":    {Enabled: true, From: "19:00", To: "07:00", Kelvin: 9000},
		"candle":  {Enabled: true, From: "19:00", To: "07:00", Kelvin: 500},
		"ramp":    {Enabled: true, From: "19:00", To: "07:00", Kelvin: 3600, RampMinutes: -1},
		"toowide": {Enabled: true, From: "23:00", To: "01:00", Kelvin: 3600, RampMinutes: 90},
	} {
		if _, err := validateNight(bad); err == nil {
			t.Errorf("%s: %+v should not validate", name, bad)
		}
	}
}
