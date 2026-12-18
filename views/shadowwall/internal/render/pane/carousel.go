package pane

import "github.com/nextark/mg3-core/views/shadowwall/internal/render"

// Carousel cycles a pane's views one at a time: a hold on each, then a slide to the
// next, the outgoing view leaving to the left as the incoming one arrives from the
// right (operator: ORDERS cycles through its sources, WEB through the sites). A pinned
// view holds the cycle there, for news that must stay on screen.
type Carousel struct {
	n       int
	cur     int
	next    int
	hold    float64 // seconds a view holds
	slide   float64 // seconds a slide takes
	t       float64 // time on the current view, or into the slide
	sliding bool
	pinned  int // -1 = none
}

// NewCarousel cycles n views, holding each hold seconds and sliding in slide seconds.
func NewCarousel(n int, hold, slide float64) Carousel {
	return Carousel{n: n, hold: hold, slide: slide, pinned: -1}
}

// Resize sets the view count, keeping the current view when it still exists; a slide
// toward a view that no longer exists is dropped.
func (k *Carousel) Resize(n int) {
	k.n = n
	if k.cur >= n {
		k.cur, k.sliding, k.t = 0, false, 0
	}
	if k.sliding && (k.next >= n || n <= 1) {
		k.sliding, k.t = false, 0
	}
}

// Pin holds the cycle on view i (-1 releases it). A pin lands at once, without a
// slide: it is news, not a tour.
func (k *Carousel) Pin(i int) {
	k.pinned = i
	if i >= 0 && i < k.n && (k.cur != i || k.sliding) {
		k.cur, k.sliding, k.t = i, false, 0
	}
}

// Update advances the cycle by dt seconds.
func (k *Carousel) Update(dt float64) {
	if k.n <= 1 || k.pinned >= 0 {
		return
	}
	k.t += dt
	if k.sliding {
		if k.t >= k.slide {
			k.cur, k.sliding, k.t = k.next, false, 0
		}
		return
	}
	if k.t >= k.hold {
		k.next, k.sliding, k.t = (k.cur+1)%k.n, true, 0
	}
}

// View is the view on screen, the one arriving, and the slide's progress in [0,1]
// (0 while holding).
func (k *Carousel) View() (cur, next int, p float64) {
	if !k.sliding || k.slide <= 0 {
		return k.cur, k.cur, 0
	}
	return k.cur, k.next, min(k.t/k.slide, 1)
}

// Current is the view that reads as on screen: the arriving one from the slide's
// midpoint, so a title can switch with the body.
func (k *Carousel) Current() int {
	cur, next, p := k.View()
	if p >= 0.5 {
		return next
	}
	return cur
}

// Draw paints the body: one view while holding, both during a slide, clipped to the
// body and eased.
func (k *Carousel) Draw(c render.Canvas, body render.Rect, draw func(c render.Canvas, view int)) {
	cur, next, p := k.View()
	if p <= 0 {
		draw(c, cur)
		return
	}
	e := render.EaseInOutCubic(p)
	c.Push(0, 0, 1)
	c.Clip(body)
	c.Push(-int(e*float64(body.W)), 0, 1-e)
	draw(c, cur)
	c.Pop()
	c.Push(int((1-e)*float64(body.W)), 0, e)
	draw(c, next)
	c.Pop()
	c.Pop()
}
