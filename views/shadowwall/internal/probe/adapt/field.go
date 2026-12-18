package adapt

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fieldmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromField maps one field sample into domain "field".
//
// Hero follows the old story_builders.py precedence
// (needs_attention > capture > field-active > idle):
//
//	condition                                  state.FieldHero
//	web UI process up but unreachable          needs_attention
//	capture process running                    phone_capture_active
//	any of vm/capture/webui/tunnel running     phone_lab_active
//	otherwise                                  idle
//
// Component labels are states, never a transport detail: any HTTP answer proves
// the web UI is up (a 401 is its auth doing its job), and a running UI process
// that does not answer is DOWN.
//
//	fieldmon.Components   state.Field field
//	VM                   VM "ON"/"OFF"
//	Capture              Capture "ON"/"OFF"
//	Tunnel               Tunnel "UP"/"DOWN"
//	UI                   WebUI "UP"/"DOWN"/"IDLE"
func FromField(s fieldmon.Snapshot) state.Field {
	c := s.Components
	uiFault := c.WebUI && !s.UI.Reachable
	fieldActive := c.VM || c.Capture || c.WebUI || c.Tunnel

	var hero state.FieldHero
	switch {
	case uiFault:
		hero = state.FieldNeedsAttention
	case c.Capture:
		hero = state.FieldPhoneCaptureActive
	case fieldActive:
		hero = state.FieldPhoneLabActive
	default:
		hero = state.FieldIdle
	}

	webUI := "IDLE"
	switch {
	case s.UI.Reachable:
		webUI = "UP"
	case c.WebUI:
		webUI = "DOWN"
	}
	return state.Field{
		Hero:    hero,
		VM:      onOff(c.VM),
		Capture: onOff(c.Capture),
		Tunnel:  upDown(c.Tunnel),
		WebUI:   webUI,
	}
}

// onOff is the old _on_off label.
func onOff(v bool) string {
	if v {
		return "ON"
	}
	return "OFF"
}

// upDown is the old tunnel label.
func upDown(v bool) string {
	if v {
		return "UP"
	}
	return "DOWN"
}
