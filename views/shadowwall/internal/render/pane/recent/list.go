// Package recent is the ORDERS pane, the operator's top signal, cycling through its
// sources one at a time (operator, M12: "instead of having all of them on one card,
// have the card cycle through"): the shop's orders, the booking inquiries with the mail
// watchers, and the payments. A source with something new holds the cycle on itself
// with the unseen count as its hero, set in amber at the strip size; a quiet source
// shows its rows, and an empty one is one calm line.
package recent

import (
	"strconv"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The sources, in cycle order.
const (
	viewOrders = iota
	viewInquiries
	viewPayments
	viewCount
)

// viewTitles are the sources' names on the title row.
var viewTitles = [viewCount]string{"ORDERS", "INQUIRIES", "PAYMENTS"}

// Hold and slide per source (DESIGN §4: a hold of 12 s or more).
const (
	sourceHold  = 12.0
	sourceSlide = 0.5
)

// List renders the ORDERS pane.
type List struct {
	pane.Base
	id        string
	rec       state.Recent
	inq       state.Inquiries
	inbox     state.InboxWatchers
	pays      state.WebPayments
	now       time.Time
	stale     state.DomainStatus
	car       pane.Carousel
	fixedView int // >= 0: a dedicated source (a payments card); -1: cycle through all

	unseenOrders int
	unseenPays   int
	heroOrders   string // "2 NEW", rebuilt when the count changes
	heroPays     string
	seen         *state.Snapshot
	lines        []inboxLine // the inquiry lane, composed when the snapshot changes
	ageBuf       [8]byte     // a row's age text, reused so Draw never allocates
}

// NewList builds the ORDERS pane.
func NewList(id string, sans, mono *render.Font) *List {
	return &List{id: id, Base: pane.NewBase(sans, mono),
		car: pane.NewCarousel(viewCount, sourceHold, sourceSlide), fixedView: -1}
}

// SetView pins the card to one source instead of cycling through all of them
// (a dedicated PAYMENTS card on this wall): the source is named by its title.
// An unknown name leaves the card cycling.
func (l *List) SetView(name string) {
	for i, t := range viewTitles {
		if strings.EqualFold(t, name) {
			l.fixedView = i
			return
		}
	}
}

// ID implements pane.Pane.
func (l *List) ID() string { return l.id }

// Layout implements pane.Pane.
func (l *List) Layout(r render.Rect, th config.Theme) { l.Base.Layout(r, th) }

// Update implements pane.Pane.
func (l *List) Update(dt float64, view state.View) {
	l.rec = view.Recent
	l.inq = view.Inquiries
	l.inbox = view.Inbox
	l.pays = view.Web.Payments
	l.now = view.Now
	l.stale = view.Status(view.Now, state.DomainRecent)
	l.Base.Advance(dt, l.stale.Level != state.LevelFresh)
	if view.Snapshot != l.seen {
		l.seen = view.Snapshot
		l.lines = inboxLines(l.inq, l.inbox, l.now)
	}
	orders, pays := 0, 0
	for i := range l.rec.Orders {
		if l.rec.Orders[i].Unseen {
			orders++
		}
	}
	for i := range l.rec.Payments {
		if l.rec.Payments[i].Unseen {
			pays++
		}
	}
	if orders != l.unseenOrders {
		l.unseenOrders, l.heroOrders = orders, strconv.Itoa(orders)+" NEW"
	}
	if pays != l.unseenPays {
		l.unseenPays, l.heroPays = pays, strconv.Itoa(pays)+" NEW"
	}
	// News holds the cycle: new orders first, then new payments. A pinned card
	// (a dedicated payments card) always holds on its own source.
	switch {
	case l.fixedView >= 0:
		l.car.Pin(l.fixedView)
	case orders > 0:
		l.car.Pin(viewOrders)
	case pays > 0:
		l.car.Pin(viewPayments)
	default:
		l.car.Pin(-1)
	}
	if l.stale.Level == state.LevelFresh {
		l.car.Update(dt)
	}
}

// Draw implements pane.Pane: the source on screen with its title, sliding to the next
// at the end of its hold.
func (l *List) Draw(c render.Canvas) {
	r := l.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := l.Th
	l.DrawGlass(c, th.Notable, l.unseenOrders+l.unseenPays > 0)

	pad := l.Pad()
	x := r.X + pad
	right := r.X + r.W - pad
	cur := l.car.Current()
	top := l.Title(c, r, viewTitles[cur])
	if !l.StaleTag(c, r, l.stale) {
		l.titleFact(c, r, cur)
	}
	body := render.Rect{X: x, Y: top, W: right - x, H: r.Y + r.H - pad/2 - top}
	// Open orders stand on every page, not only on the orders page's turn: an order is
	// not news for long but it is open until it ships (2026-11-17: the payments page
	// said "no payments" while a shop order stood open).
	if l.rec.OpenOrders > 0 {
		la := l.Sans.Atlas(th.TypeScale.Micro)
		body.H -= la.LineHeight + pad/2
		l.drawOpenOrders(c, la, x, body.Y+body.H+pad/2, right-x)
	}
	l.car.Draw(c, body, func(c render.Canvas, v int) {
		switch v {
		case viewOrders:
			l.drawOrders(c, body)
		case viewInquiries:
			l.drawInbox(c, body.X, body.X+body.W, body.Y)
		case viewPayments:
			l.drawPayments(c, body)
		}
	})
}

// titleFact is the source's one fact on the title row: the shop's open count, the
// payments' total; the inquiries carry their freshness on their own line.
func (l *List) titleFact(c render.Canvas, r render.Rect, v int) {
	th := l.Th
	switch v {
	case viewOrders:
		if l.rec.FeedSummary != "" {
			l.TitleFact(c, r, append(l.Buf[:0], l.rec.FeedSummary...), l.Tone(th.TextDim))
		}
	case viewPayments:
		if l.pays.OK {
			b := strconv.AppendInt(l.Buf[:0], l.pays.Count, 10)
			b = append(b, ' ', 0xC2, 0xB7, ' ')
			b = strconv.AppendFloat(b, l.pays.UsdtValue, 'f', 0, 64)
			b = append(b, " USDT"...)
			l.TitleFact(c, r, b, l.Tone(th.TextDim))
		}
	}
}

// drawOrders is the shop's source: the unseen count as the hero while there is one,
// then the newest-first order refs with their ages, an amber dot on the unseen.
func (l *List) drawOrders(c render.Canvas, body render.Rect) {
	y := body.Y
	if l.unseenOrders > 0 {
		y = l.drawHero(c, body, l.heroOrders)
	}
	n := len(l.rec.Orders)
	row := func(i int) (line []byte, age float64, unseen bool) {
		o := l.rec.Orders[i]
		return append(l.Buf[:0], o.Ref...), o.AgeS, o.Unseen
	}
	l.drawRows(c, body, y, n, "NO ORDERS", row)
}

// drawPayments is the payments source: the unseen count as the hero while there is
// one, then the newest-first payment lines (amount · country) with their ages.
func (l *List) drawPayments(c render.Canvas, body render.Rect) {
	y := body.Y
	if l.unseenPays > 0 {
		y = l.drawHero(c, body, l.heroPays)
	}
	n := len(l.rec.Payments)
	row := func(i int) (line []byte, age float64, unseen bool) {
		p := l.rec.Payments[i]
		line = append(append(append(l.Buf[:0], p.Amount...), " · "...), p.Country...)
		return line, p.AgeS, p.Unseen
	}
	l.drawRows(c, body, y, n, "NO PAYMENTS", row)
}

// drawHero sets the unseen count in the display face at the strip size, in amber:
// news, set large, never larger than the rail's numbers. Returns the y below it.
func (l *List) drawHero(c render.Canvas, body render.Rect, text string) int {
	th := l.Th
	heroH := l.HeroFont().Atlas(th.TypeScale.Strip).LineHeight + l.Pad()/4
	if max := body.H * 3 / 5; heroH > max {
		heroH = max
	}
	slot := render.Rect{X: body.X, Y: body.Y, W: body.W, H: heroH}
	a, y := l.DrawHeroFit(c, l.HeroFont(), text, slot, 1, l.Tone(th.Notable), nil, 0)
	if a != nil {
		// A lick of amber flame under the news, now and then: under the glyphs, not
		// along the empty slot.
		slot.W = min(slot.W, a.MeasureString(text))
		render.Flame().DrawLick(c, slot, render.D().Glow, th.Notable, l.GlowScale(), render.FlameNews)
	}
	return y
}

// drawRows places newest-first rows from y: a marker column (an amber dot on an unseen
// row), the identity, the age pinned right. A row's identity takes the largest face
// that fits it whole beside its age, the detail face for a short one and the floor for
// a long reference, never a cut mid-reference. What does not fit is counted; an empty list is one calm line. Rows
// take an even pitch, up to a line and a half, so a short list breathes instead of
// leaving a hole.
func (l *List) drawRows(c render.Canvas, body render.Rect, y, n int, empty string,
	row func(i int) ([]byte, float64, bool)) {
	th := l.Th
	ts := th.TypeScale
	pad := l.Pad()
	micro := l.Sans.Atlas(ts.Micro)
	microM := l.Mono.Atlas(ts.Micro)
	face := l.Mono.Atlas(ts.Detail) // the rows are the operator's top signal
	x, right, bottom := body.X, body.X+body.W, body.Y+body.H
	rowH := face.LineHeight + 4
	if n == 0 {
		if bottom-y >= micro.LineHeight {
			render.DrawSpacedFit(c, micro, empty, x, y, 2, body.W, l.Tone(th.TextDim))
		}
		return
	}
	fit := (bottom - y) / rowH
	shown := n
	if shown > fit {
		shown = fit - 1
	}
	if shown <= 0 {
		return
	}
	rowH = min((bottom-y)/shown, face.LineHeight*3/2)
	dotD := ts.Micro / 2
	textX := x + dotD + pad/2
	for i := 0; i < shown; i++ {
		line, age, unseen := row(i)
		rowCol := l.Tone(th.Text)
		if unseen {
			rowCol = l.Tone(th.Notable)
			render.LED(c, x, y+(face.LineHeight-dotD)/2, dotD, rowCol, 0, nil)
		}
		small := y + face.Ascent - micro.Ascent // the age sits on the row's baseline
		ageTxt := pane.AppendAge(l.ageBuf[:0], age)
		end := right - microM.MeasureBytes(ageTxt)
		c.DrawTextBytes(microM, ageTxt, end, small, l.Tone(th.TextDim))
		lineFace := pane.FitFace(l.Mono, line, ts.Detail, end-pad/2-textX)
		render.DrawFitBytes(c, lineFace, line, textX, y+face.Ascent-lineFace.Ascent, end-pad/2-textX, rowCol)
		y += rowH
	}
	if shown < n {
		more := append(strconv.AppendInt(append(l.Buf[:0], '+'), int64(n-shown), 10), " MORE"...)
		c.DrawTextBytes(micro, more, x, y, l.Tone(th.TextDim))
	}
}

// drawOpenOrders is the shop's standing line: how many orders are open and how long
// the oldest has been. The feed carries no amount, so none is shown.
func (l *List) drawOpenOrders(c render.Canvas, la *render.Atlas, x, y, w int) {
	b := strconv.AppendInt(l.Buf[:0], l.rec.OpenOrders, 10)
	b = append(b, " OPEN ORDER"...)
	if l.rec.OpenOrders != 1 {
		b = append(b, 'S')
	}
	if now := float64(l.now.UnixNano()) / 1e9; l.rec.OldestOpenTS > 0 && now >= l.rec.OldestOpenTS {
		b = append(b, " \u00b7 OLDEST "...)
		b = pane.AppendAge(b, now-l.rec.OldestOpenTS)
	}
	render.DrawFitBytes(c, la, b, x, y, w, l.Tone(l.Th.Notable))
}
