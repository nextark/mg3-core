package render

import "testing"

// TestScrambleDeterministicAndDTIndependent: the decode effect is seeded
// by the value (identical changes identical output) and dt-stepped (same
// simulated time, same frame — 30 vs 60 fps).
func TestScrambleDeterministicAndDTIndependent(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{24})
	if err != nil {
		t.Fatal(err)
	}
	a := f.Atlas(24)
	val := []byte("123.45 TOK/S")

	step := func(fps int) []byte {
		var d DecodeScramble
		c := newSoftCanvas(300, 40)
		dt := 1.0 / float64(fps)
		for i := 0; i < fps/5; i++ { // exactly 200 ms simulated: mid-scramble
			c.Clear(Color{0, 0, 0, 255})
			d.Draw(c, a, val, 2, 2, Color{255, 255, 255, 255}, dt)
		}
		return c.pix
	}
	s30, s60 := step(25), step(50)
	same := true
	for i := range s30 {
		if s30[i] != s60[i] {
			same = false
			break
		}
	}
	if !same {
		t.Fatal("scramble frame differs between 25 and 50 fps at equal time")
	}

	// Deterministic seed: same change, same output; and it resolves.
	var d1, d2 DecodeScramble
	c1, c2 := newSoftCanvas(300, 40), newSoftCanvas(300, 40)
	for i := 0; i < 10; i++ {
		d1.Draw(c1, a, val, 2, 2, Color{255, 255, 255, 255}, 0.025)
		d2.Draw(c2, a, val, 2, 2, Color{255, 255, 255, 255}, 0.025)
	}
	for i := range c1.pix {
		if c1.pix[i] != c2.pix[i] {
			t.Fatal("scramble not deterministic for the same value")
		}
	}
	var d3 DecodeScramble
	c3 := newSoftCanvas(300, 40)
	for i := 0; i < 20; i++ {
		d3.Draw(c3, a, val, 2, 2, Color{255, 255, 255, 255}, 0.05) // 1 s
	}
	if !d3.Resolved() {
		t.Fatal("scramble never resolved")
	}
}

// TestAtmosphereBudget: the room draws without allocating.
func TestAtmosphereBudget(t *testing.T) {
	a := NewAtmosphere(320, 200, Color{20, 26, 34, 255}, Color{12, 16, 22, 255})
	c := newSoftCanvas(320, 200)
	allocs := testing.AllocsPerRun(100, func() {
		a.Update(0.016)
		c.Clear(Color{10, 13, 18, 255})
		a.Draw(c)
	})
	if allocs != 0 {
		t.Fatalf("atmosphere allocates: %v per frame", allocs)
	}
}
