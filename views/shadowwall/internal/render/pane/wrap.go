package pane

import (
	"strings"
	"unicode/utf8"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// BreakLine splits text for a two-line row: after the last space or hyphen that
// fits, else at the last rune that fits, because a unit name has no spaces and its
// tail is what tells units apart. What overflows the second line, DrawFit ellipsizes.
func BreakLine(atlas *render.Atlas, text string, w int) (string, string) {
	if atlas.MeasureString(text) <= w {
		return text, ""
	}
	cut, hard := 0, 0
	for i, r := range text {
		end := i + utf8.RuneLen(r)
		if atlas.MeasureString(text[:end]) > w {
			break
		}
		hard = end
		if r == ' ' || r == '-' {
			cut = end
		}
	}
	if cut == 0 {
		cut = hard
	}
	// A separator never ends a line.
	return strings.TrimRight(text[:cut], " \u00b7"), text[cut:]
}
