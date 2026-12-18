package recent

import (
	"strconv"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// inbox.go — the INBOXES // OPERATIONS lane block (PLAN.md panes,
// row 5, ported to the deployed wall's orders surface): site-b-tours
// booking-inquiry counts + feed freshness + the mail-relay watcher lanes.
// Counts, timestamps and status labels only — mailbox content stays
// private. The honesty pattern mirrors the order feed: staleness is
// displayed, never hidden, and missing data renders as the explicit
// UNAVAILABLE/OFFLINE/UNKNOWN state — never a fabricated zero.
//
// The block is a value line with its freshness beside it, then label/value rows in
// two columns, sized to fit the pane on the production type scale.

// lineFace selects the type tier of one lane line.
type lineFace int

const (
	faceLabel lineFace = iota // plain/letterspaced small label face
	faceValue                 // the lane's value face (mono title)
)

// lineTone selects the semantic tone of one lane line (rows: the value
// half; plain lines: the whole line).
type lineTone int

const (
	toneLabel    lineTone = iota // section label (dim)
	toneValue                    // live value (glow)
	toneValueOff                 // absent value (dim placeholder)
	toneDim                      // dim data line
	toneOK                       // healthy state (bright)
	toneWarn                     // degraded state (amber)
	toneCrit                     // failed state (red)
	toneMuted                    // unknown state (stale gray)
)

// inboxLine is one rendered lane line: either a plain line (value == "")
// or a label/value instrument row. The projection (inboxLines) is pure —
// the draw layer only measures and paints these strings, so "what the
// wall can ever say" is exactly testable.
type inboxLine struct {
	text   string // plain-line text, or the row's label
	value  string // right-aligned row value ("" = plain line)
	face   lineFace
	tone   lineTone
	inline bool // draws right-aligned on the previous line's row
}

// row builds one label/value instrument row.
func row(label string, value string, tone lineTone) inboxLine {
	return inboxLine{text: label, value: value, face: faceLabel, tone: tone}
}

// inboxLines projects the inquiry + watcher state into the lane's display
// lines. Counts render ONLY when the feed has real data (including a real
// zero); otherwise the lane shows the explicit absent state.
func inboxLines(inq state.Inquiries, watch state.InboxWatchers, now time.Time) []inboxLine {
	out := make([]inboxLine, 0, 10)

	if inq.HasData() {
		out = append(out, inboxLine{
			text: strconv.Itoa(inq.Total) + " INQUIRIES", face: faceValue, tone: toneValue})
		out = append(out,
			row("RECEIVED", strconv.Itoa(inq.Received), toneDim),
			row("IN PROGRESS", strconv.Itoa(inq.InProgress), toneDim),
			row("COMPLETED", strconv.Itoa(inq.Completed), toneDim),
			row("OTHER", strconv.Itoa(inq.Other), toneDim))
	} else {
		out = append(out, inboxLine{
			text: pane.EmDash() + " INQUIRIES", face: faceValue, tone: toneValueOff})
	}

	// Feed freshness: the explicit honesty tag (never hidden, never
	// fabricated). Ages render from the report's generatedAt.
	tag, tone := feedTag(inq.State)
	if (inq.State == state.InqOK || inq.State == state.InqStale) && !inq.GeneratedAt.IsZero() {
		buf := make([]byte, 0, 24)
		buf = append(buf, tag...)
		buf = append(buf, ' ', 0xC2, 0xB7, ' ')
		age := now.Sub(inq.GeneratedAt).Seconds()
		if age < 0 {
			age = 0
		}
		tag = string(pane.AppendAge(buf, age))
	}
	// The tag sits on the value line, whatever row order the counts took.
	tagLine := inboxLine{text: tag, face: faceLabel, tone: tone, inline: true}
	out = append(out[:1], append([]inboxLine{tagLine}, out[1:]...)...)

	// Mail watcher lanes (availability only).
	for _, name := range []string{"SITE-B", "SITE-C"} {
		st := watch.Watch(name)
		if st == "" {
			st = "UNKNOWN"
		}
		out = append(out, row(name, st, watchTone(st)))
	}
	return out
}

// feedTag maps the feed state to its explicit display tag. It shares a row with the
// inquiry count, so it carries the state alone.
func feedTag(s state.InquiriesState) (string, lineTone) {
	switch s {
	case state.InqOK:
		return "FRESH", toneOK
	case state.InqStale:
		return "STALE", toneWarn
	case state.InqUnavailable:
		return "UNAVAILABLE", toneWarn
	case state.InqOffline:
		return "OFFLINE", toneCrit
	case state.InqFeedError:
		return "FAILED", toneCrit
	}
	return "UNKNOWN", toneMuted
}

// watchTone maps a watcher display label to its tone.
func watchTone(st string) lineTone {
	switch st {
	case "WATCHING":
		return toneOK
	case "FAILED":
		return toneCrit
	case "OFFLINE", "NOT INSTALLED":
		return toneWarn
	}
	return toneMuted
}

// inboxToneColor resolves a line tone to the theme color.
func (l *List) inboxToneColor(t lineTone) render.Color {
	th := l.Th
	switch t {
	case toneValue, toneOK:
		return th.Text
	case toneWarn:
		return th.Warn
	case toneCrit:
		return th.Crit
	case toneMuted:
		return th.Stale
	}
	return th.TextDim
}

// inboxHeight is the block's height for the current state: the value line plus
// its rows, two to a line.
func (l *List) inboxHeight() int {
	ts := l.Th.TypeScale
	rows := 0
	for i := range l.lines {
		if l.lines[i].value != "" {
			rows++
		}
	}
	return l.Mono.Atlas(ts.Detail).LineHeight + (rows+1)/2*l.Sans.Atlas(ts.Micro).LineHeight
}

// drawInbox draws the lane block at (x, y). The block dims as one unit when the
// feed has no data while the explicit FEED tag stays full-strength: the honesty
// label is the reading.
func (l *List) drawInbox(c render.Canvas, x, right, y int) {
	th := l.Th
	ts := th.TypeScale
	micro := l.Sans.Atlas(ts.Micro)
	microM := l.Mono.Atlas(ts.Micro)
	value := l.Mono.Atlas(ts.Detail)
	mix := l.StaleMix()
	if !l.inq.HasData() {
		mix = 1
	}
	half := (right - x - l.Pad()/2) / 2
	col2 := 0
	for i := range l.lines {
		ln := &l.lines[i]
		col := l.inboxToneColor(ln.tone)
		if ln.tone != toneWarn && ln.tone != toneCrit && ln.tone != toneMuted {
			col = pane.ToneWith(th, col, mix)
		}
		switch {
		case ln.face == faceValue:
			c.DrawText(value, ln.text, x, y, col)
		case ln.inline:
			w := micro.MeasureString(ln.text)
			c.DrawText(micro, ln.text, right-w, y+value.Ascent-micro.Ascent, col)
			y += value.LineHeight
		case ln.value != "":
			rowX := x + col2*(half+l.Pad()/2)
			adv := microM.MeasureString(ln.value)
			vx := rowX + half - adv
			lcol := pane.ToneWith(th, l.inboxToneColor(toneDim), mix)
			render.DrawFit(c, micro, ln.text, rowX, y, vx-rowX-l.Pad()/4, lcol)
			c.DrawText(microM, ln.value, vx, y, col)
			if col2 = 1 - col2; col2 == 0 {
				y += micro.LineHeight
			}
		}
	}
}
