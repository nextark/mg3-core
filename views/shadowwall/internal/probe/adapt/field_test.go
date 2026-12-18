package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fieldmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromFieldHeroPrecedence(t *testing.T) {
	cases := []struct {
		name string
		snap fieldmon.Snapshot
		want state.FieldHero
	}{
		{
			name: "ui fault beats capture",
			snap: fieldmon.Snapshot{
				Components: fieldmon.Components{Capture: true, WebUI: true},
				UI:         fieldmon.UI{Reachable: false},
			},
			want: state.FieldNeedsAttention,
		},
		{
			name: "capture active",
			snap: fieldmon.Snapshot{Components: fieldmon.Components{Capture: true}},
			want: state.FieldPhoneCaptureActive,
		},
		{
			name: "field active (vm)",
			snap: fieldmon.Snapshot{Components: fieldmon.Components{VM: true}},
			want: state.FieldPhoneLabActive,
		},
		{
			name: "field active (tunnel)",
			snap: fieldmon.Snapshot{Components: fieldmon.Components{Tunnel: true}},
			want: state.FieldPhoneLabActive,
		},
		{
			name: "idle",
			snap: fieldmon.Snapshot{},
			want: state.FieldIdle,
		},
		{
			name: "webui up is not a fault",
			snap: fieldmon.Snapshot{
				Components: fieldmon.Components{WebUI: true},
				UI:         fieldmon.UI{Reachable: true, StatusCode: 200},
			},
			want: state.FieldPhoneLabActive,
		},
	}
	for _, tc := range cases {
		if got := FromField(tc.snap); got.Hero != tc.want {
			t.Errorf("%s: hero = %q, want %q", tc.name, got.Hero, tc.want)
		}
	}
}

func TestFromFieldComponentLabels(t *testing.T) {
	got := FromField(fieldmon.Snapshot{
		Components: fieldmon.Components{VM: true, Capture: true, Tunnel: true, WebUI: true},
		UI:         fieldmon.UI{Reachable: true, StatusCode: 401},
	})
	if got.VM != "ON" || got.Capture != "ON" || got.Tunnel != "UP" {
		t.Errorf("labels = %+v", got)
	}
	if got.WebUI != "UP" {
		t.Errorf("WebUI = %q: a 401 is the UI answering, not a state", got.WebUI)
	}
	down := FromField(fieldmon.Snapshot{})
	if down.VM != "OFF" || down.Capture != "OFF" || down.Tunnel != "DOWN" || down.WebUI != "IDLE" {
		t.Errorf("off labels wrong: %+v", down)
	}
	if fault := FromField(fieldmon.Snapshot{Components: fieldmon.Components{WebUI: true}}); fault.WebUI != "DOWN" {
		t.Errorf("a running UI that does not answer = %q, want DOWN", fault.WebUI)
	}
}
