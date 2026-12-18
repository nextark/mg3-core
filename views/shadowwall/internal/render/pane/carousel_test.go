package pane

import "testing"

// A carousel holds each view for its hold, slides to the next in its slide time, and
// a pinned view holds the cycle where the news is.
func TestCarouselHoldsSlidesAndPins(t *testing.T) {
	t.Parallel()
	k := NewCarousel(3, 12, 0.5)
	k.Update(11.9)
	if cur, _, p := k.View(); cur != 0 || p != 0 {
		t.Fatalf("still holding at 11.9 s: view %d p %v", cur, p)
	}
	k.Update(0.2)
	k.Update(0.25)
	cur, next, p := k.View()
	if cur != 0 || next != 1 || p <= 0 || p >= 1 {
		t.Fatalf("mid-slide: %d → %d at %v", cur, next, p)
	}
	if k.Current() != 1 {
		t.Fatalf("past the midpoint the arriving view reads as current")
	}
	k.Update(0.3)
	if cur, _, p := k.View(); cur != 1 || p != 0 {
		t.Fatalf("after the slide: view %d p %v", cur, p)
	}
	k.Pin(0)
	if cur, _, p := k.View(); cur != 0 || p != 0 {
		t.Fatalf("a pin lands at once: view %d p %v", cur, p)
	}
	k.Update(30)
	if cur, _, _ := k.View(); cur != 0 {
		t.Fatalf("a pinned view moved on to %d", cur)
	}
	k.Pin(-1)
	k.Update(12.1)
	k.Update(0.1)
	if _, next, p := k.View(); next != 1 || p <= 0 {
		t.Fatalf("released, the cycle resumes: next %d p %v", next, p)
	}
	k.Resize(1)
	k.Update(20)
	if cur, _, p := k.View(); cur != 0 || p != 0 {
		t.Fatalf("one view never slides: %d %v", cur, p)
	}
}
