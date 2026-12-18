package pane

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// HeatRamp maps a reading to a color along five stops: the first color below the first
// stop, the last above the last, linear between neighbours. The wall's readings heat
// up through cool, the text, amber, coral and red (operator: the temperatures and the
// load rings change color as they rise).
type HeatRamp struct {
	Stops  [5]float64
	Colors [5]render.Color
}

// At is the ramp's color for v.
func (r HeatRamp) At(v float64) render.Color {
	if v <= r.Stops[0] {
		return r.Colors[0]
	}
	for i := 1; i < len(r.Stops); i++ {
		if v <= r.Stops[i] {
			span := r.Stops[i] - r.Stops[i-1]
			if span <= 0 {
				return r.Colors[i]
			}
			return render.Lerp(r.Colors[i-1], r.Colors[i], (v-r.Stops[i-1])/span)
		}
	}
	return r.Colors[len(r.Colors)-1]
}

// GPUTempRamp is a graphics card's temperature in degrees: cool to 35, the text at 55,
// amber at 70, coral at 80, red from 88.
func GPUTempRamp(th config.Theme) HeatRamp {
	return HeatRamp{
		Stops:  [5]float64{35, 55, 70, 80, 88},
		Colors: [5]render.Color{th.Cool, th.Text, th.Notable, th.Warn, th.Crit},
	}
}

// CPUTempRamp is the host CPU's temperature in degrees, which runs hotter: cool to 40,
// the text at 60, amber at 78, coral at 88, red from 95.
func CPUTempRamp(th config.Theme) HeatRamp {
	return HeatRamp{
		Stops:  [5]float64{40, 60, 78, 88, 95},
		Colors: [5]render.Color{th.Cool, th.Text, th.Notable, th.Warn, th.Crit},
	}
}

// LoadRamp is a gauge's share in [0,1] in its own identity tint up to half, then the
// heat: amber at 70 %, coral at 85 %, red from 95 %.
func LoadRamp(th config.Theme, tint render.Color) HeatRamp {
	return HeatRamp{
		Stops:  [5]float64{0, 0.5, 0.7, 0.85, 0.95},
		Colors: [5]render.Color{tint, tint, th.Notable, th.Warn, th.Crit},
	}
}
