// Package web is the WEB pane: the sites one page at a time, cycling (operator, M12:
// "have a cycle through the websites"), each with what the feed really carries —
// views and uniques over three windows, the top path, and for SITE-A (the main page)
// the countries, the media and the payments. Two sites may share a page (a site marked
// Shared joins the one before it: two small blocks); a site with no visit feed says so.
// The feed carries no visit length and no pages per visit; the pane never invents them
// (DESIGN.md: a pane never invents a number).
package web

import (
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Hold and slide per site (DESIGN §4: a hold of 12 s or more per page).
const (
	siteHold  = 12.0
	siteSlide = 0.5
)

// Sites renders the WEB pane.
type Sites struct {
	pane.Base
	id    string
	web   state.Web
	stale state.DomainStatus
	car   pane.Carousel
	pages []int    // the first site of each page; a page runs to the next one's first
	fact  [12]byte // "2 OF 5"
	factN int
	num   [24]byte // a row's number, formatted on the draw path without allocating
	shown int      // the site on screen, to notice an arrival
	since float64  // seconds since it arrived: its numbers count up over countUp
}

// countUp is how long a site's numbers take to count up to their values as it
// arrives (the numbers alive, operator M15).
const countUp = 0.8

// NewSites builds the pane.
func NewSites(id string, sans, mono *render.Font) *Sites {
	return &Sites{id: id, Base: pane.NewBase(sans, mono), car: pane.NewCarousel(0, siteHold, siteSlide)}
}

// ID implements pane.Pane.
func (s *Sites) ID() string { return s.id }

// Layout implements pane.Pane.
func (s *Sites) Layout(r render.Rect, th config.Theme) { s.Base.Layout(r, th) }

// Update implements pane.Pane.
func (s *Sites) Update(dt float64, view state.View) {
	s.web = view.Web
	s.stale = view.Status(view.Now, state.DomainWeb)
	s.Base.Advance(dt, s.stale.Level != state.LevelFresh)
	s.pages = s.pages[:0]
	for i := range s.web.Sites {
		if i == 0 || !s.web.Sites[i].Shared {
			s.pages = append(s.pages, i)
		}
	}
	s.car.Resize(len(s.pages))
	if s.stale.Level == state.LevelFresh {
		s.car.Update(dt)
	}
	cur := s.car.Current()
	if cur != s.shown {
		s.shown, s.since = cur, 0
	}
	s.since += dt
	b := strconv.AppendInt(s.fact[:0], int64(cur+1), 10)
	b = append(b, " OF "...)
	b = strconv.AppendInt(b, int64(len(s.pages)), 10)
	s.factN = len(b)
}

// Draw implements pane.Pane.
func (s *Sites) Draw(c render.Canvas) {
	r := s.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := s.Th
	s.DrawGlass(c, th.Active, false)
	pad := s.Pad()
	top := s.Title(c, r, "WEB")
	if len(s.web.Sites) == 0 {
		s.StaleTag(c, r, s.stale)
		c.DrawText(s.Sans.Atlas(th.TypeScale.Detail), "NO SITES", r.X+pad, top, s.Tone(th.TextDim))
		return
	}
	if !s.StaleTag(c, r, s.stale) {
		s.TitleFact(c, r, s.fact[:s.factN], s.Tone(th.TextDim))
	}
	body := render.Rect{X: r.X + pad, Y: top, W: r.W - 2*pad, H: r.Y + r.H - pad/2 - top}
	s.car.Draw(c, body, func(c render.Canvas, i int) {
		k := 1.0
		if i == s.shown {
			k = render.EaseOutCubic(min(1, s.since/countUp))
		}
		end := len(s.web.Sites)
		if i+1 < len(s.pages) {
			end = s.pages[i+1]
		}
		if sites := s.web.Sites[s.pages[i]:end]; len(sites) > 1 {
			s.drawShared(c, body, sites, k)
		} else {
			s.drawSite(c, body, sites[0], k)
		}
	})
}

// drawShared is a page of several small sites: each a name over its three windows.
func (s *Sites) drawShared(c render.Canvas, body render.Rect, sites []state.WebSite, k float64) {
	th := s.Th
	name := s.Sans.Atlas(th.TypeScale.Strip)
	x, right := body.X, body.X+body.W
	valX := x + body.W/2
	up := func(v int64) int64 { return int64(float64(v) * k) }
	y := body.Y
	for _, site := range sites {
		render.DrawFit(c, name, site.Name, x, y, body.W, s.Tone(th.Text))
		y += name.LineHeight
		switch {
		case site.NoFeed:
			y = s.KV(c, x, valX, right, y, "VISITS", []byte("NO FEED"), s.Tone(th.TextDim))
		case site.Err != "":
			y = s.KV(c, x, valX, right, y, "FEED", []byte("UNAVAILABLE"), s.Tone(th.Warn))
		default:
			y = s.KV(c, x, valX, right, y, "VISITS 24H", s.n(up(site.Views24h)), s.Tone(th.Active))
			y = s.KV(c, x, valX, right, y, "TODAY", s.n(up(site.ViewsToday)), s.Tone(th.Text))
			y = s.KV(c, x, valX, right, y, "7 DAYS", s.pair(up(site.Views7d), up(site.Uniques7d)), s.Tone(th.Text))
		}
		y += s.Pad() / 2
	}
}

// drawSite is one site's card: its name as the lead, then the windows as rows, the
// top path, and for SITE-A the countries, the media and the payments.
func (s *Sites) drawSite(c render.Canvas, body render.Rect, site state.WebSite, k float64) {
	th := s.Th
	ts := th.TypeScale
	pad := s.Pad()
	x, right := body.X, body.X+body.W
	leadH := s.HeroFont().Atlas(ts.Strip).LineHeight
	col := th.Text
	if site.Err != "" {
		col = th.Stale
	}
	slot := render.Rect{X: x, Y: body.Y, W: body.W, H: leadH}
	var y int
	if a, wrap, ok := pane.HeroFace(s.HeroFont(), site.Name, slot, 1); ok && k < 1 {
		// An arriving site's name resolves from a scramble as its numbers count up.
		y = slot.Y + (slot.H-a.LineHeight)/2
		pane.DrawDecode(c, a, slot.X, y, wrap.Lines[0], k, s.Tone(col), s.Tone(th.TextDim))
		y += a.LineHeight
	} else {
		_, y = s.DrawHeroFit(c, s.HeroFont(), site.Name, slot, 1, s.Tone(col), nil, 0)
	}
	if site.NoFeed {
		s.KV(c, x, x+body.W/2, right, y, "VISITS", []byte("NO FEED"), s.Tone(th.TextDim))
		return
	}
	if site.Err != "" {
		s.KV(c, x, x+body.W/2, right, y, "FEED", []byte("UNAVAILABLE"), s.Tone(th.Warn))
		return
	}
	valX := x + body.W/2
	up := func(v int64) int64 { return int64(float64(v) * k) }
	y = s.KV(c, x, valX, right, y, "VISITS 24H", s.n(up(site.Views24h)), s.Tone(th.Active))
	y = s.KV(c, x, valX, right, y, "TODAY", s.n(up(site.ViewsToday)), s.Tone(th.Text))
	y = s.KV(c, x, valX, right, y, "7 DAYS", s.pair(up(site.Views7d), up(site.Uniques7d)), s.Tone(th.Text))
	y = s.KV(c, x, valX, right, y, "30 DAYS", s.pair(up(site.Views30d), up(site.Uniques30d)), s.Tone(th.Text))
	y = s.KV(c, x, valX, right, y, "UNIQUE 24H", s.n(up(site.Uniques24h)), s.Tone(th.Text))
	if site.TopPath != "" {
		b := append(s.Buf[:0], site.TopPath...)
		b = append(b, ' ', 0xC2, 0xB7, ' ')
		b = strconv.AppendInt(b, site.TopPathViews, 10)
		y = s.KV(c, x, valX, right, y, "TOP PATH", b, s.Tone(th.Text))
	}
	if site.ID != "shop" {
		return
	}
	y += pad / 4
	if g := s.web.Geo; g.OK && len(g.TopCountries) > 0 {
		b := s.Buf[:0]
		for i, cc := range g.TopCountries {
			if i == 3 {
				break
			}
			if i > 0 {
				b = append(b, ' ', 0xC2, 0xB7, ' ')
			}
			b = append(b, cc.Country...)
			b = append(b, ' ')
			b = strconv.AppendInt(b, cc.PageViews, 10)
		}
		y = s.KV(c, x, valX, right, y, "COUNTRIES", b, s.Tone(th.Text))
	}
	if m := s.web.Media; m.OK {
		b := strconv.AppendInt(s.Buf[:0], m.Plays24h, 10)
		b = append(b, " PLAYS"...)
		if m.TopRelease != "" {
			b = append(b, ' ', 0xC2, 0xB7, ' ')
			b = append(b, m.TopRelease...)
		}
		y = s.KV(c, x, valX, right, y, "MEDIA 24H", b, s.Tone(th.Text))
	}
	if p := s.web.Payments; p.OK {
		b := strconv.AppendInt(s.Buf[:0], p.Count, 10)
		b = append(b, ' ', 0xC2, 0xB7, ' ')
		b = strconv.AppendFloat(b, p.UsdtValue, 'f', 0, 64)
		b = append(b, " USDT"...)
		col := th.Text
		if p.Count > 0 {
			col = th.Notable // money is news
		}
		s.KV(c, x, valX, right, y, "PAYMENTS", b, s.Tone(col))
	}
}

// n formats one count without allocating.
func (s *Sites) n(v int64) []byte { return strconv.AppendInt(s.num[:0], v, 10) }

// pair formats "views / uniques".
func (s *Sites) pair(views, uniques int64) []byte {
	b := strconv.AppendInt(s.num[:0], views, 10)
	b = append(b, " / "...)
	return strconv.AppendInt(b, uniques, 10)
}
