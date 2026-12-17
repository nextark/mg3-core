package arbiter

// Responsive returns once the arbiter's lock has been taken and released: the
// liveness proof of the control's stall watch (core/cmd/mg3-control
// stallwatch.go). It blocks for as long as every other caller would.
func (a *Arbiter) Responsive() {
	a.mu.Lock()
	a.beginHold()
	a.mu.Unlock() //nolint:staticcheck // the empty critical section is the probe
}
