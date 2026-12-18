package console

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testAppDir is the synthetic app-data directory the fake FTP helper serves
// (the config-driven app dir: New's validation is the production gate; these
// tests construct Control directly).
const testAppDir = "/data/console-app"

// assertSleeps pins the exact recorded sleep sequence.
func assertSleeps(t *testing.T, clk *fakeClock, want []time.Duration) {
	t.Helper()
	got := clk.recorded()
	if len(got) != len(want) {
		t.Fatalf("recorded sleeps = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("recorded sleeps = %v, want %v", got, want)
		}
	}
}

// closedLoopbackAddr returns a loopback address with nothing listening.
func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// TestParseQuitListingStrict pins the reviewed transport's strict LIST
// parse: exactly nine whitespace-separated fields, the
// first an exactly ten-character permission field starting with 'd' or '-'.
func TestParseQuitListingStrict(t *testing.T) {
	names, err := parseQuitListing([]string{
		"drwxr-xr-x 2 owner group 4096 Jan  1 00:00 app-args.txt",
		"-rw-r--r-- 1 owner group 5 Jan  1 00:00 quit",
	})
	if err != nil {
		t.Fatalf("valid d/- listing rejected: %v", err)
	}
	if !names["app-args.txt"] || !names["quit"] {
		t.Fatalf("names = %v, want app-args.txt and quit", names)
	}

	invalid := map[string]string{
		"8 fields":      "drwxr-xr-x 2 owner group 4096 Jan  1 00:00",
		"10 fields":     "drwxr-xr-x 2 owner group 4096 Jan  1 00:00 app-args.txt extra",
		"short perm":    "drwxr-xr 2 owner group 4096 Jan  1 00:00 app-args.txt",
		"long perm":     "drwxr-xr-xr 2 owner group 4096 Jan  1 00:00 app-args.txt",
		"first not d/-": "xrwxr-xr-x 2 owner group 4096 Jan  1 00:00 app-args.txt",
		"symlink 'l'":   "lrwxrwxrwx 1 owner group 9 Jan  1 00:00 app-args.txt",
		"empty line":    "",
	}
	// The symlink case pins the decided 'd'/'-' rule; a looser membership
	// test would also accept 'l'.
	for name, line := range invalid {
		if _, err := parseQuitListing([]string{line}); err == nil {
			t.Errorf("%s: invalid listing line accepted", name)
		} else if !strings.Contains(err.Error(), "console: unrecognized directory listing") {
			t.Errorf("%s: error = %v, want unrecognized listing message", name, err)
		}
	}

	// One bad line rejects the whole listing (a half-parse is never proof).
	if _, err := parseQuitListing([]string{
		"drwxr-xr-x 2 owner group 4096 Jan  1 00:00 app-args.txt",
		"garbage",
	}); err == nil {
		t.Error("a listing with a malformed line must be rejected")
	}
}

// TestWaitPortClosedRefusedIsClosure pins the only closure proof: a refused
// connection returns success without further polling.
func TestWaitPortClosedRefusedIsClosure(t *testing.T) {
	clk := newFakeClock(nil)
	c := &Control{
		httpBase: "http://" + closedLoopbackAddr(t),
		client:   &http.Client{Timeout: probeHTTPTimeout},
		now:      clk.now,
		sleep:    clk.sleep,
	}
	if err := c.waitPortClosed(context.Background()); err != nil {
		t.Fatalf("a refused connection must be accepted as closure, got %v", err)
	}
	if got := clk.recorded(); len(got) != 0 {
		t.Fatalf("closure proof must return without further polling, sleeps = %v", got)
	}
}

// TestWaitPortClosedNonRefusedIsNotClosure pins that a non-refused transport
// failure (a blip) is never proof of closure: polling continues to the
// deadline and the deadline error is returned.
func TestWaitPortClosedNonRefusedIsNotClosure(t *testing.T) {
	wantErr := "console: inference port not positively closed after quit"
	wantSleeps := make([]time.Duration, 30)
	for i := range wantSleeps {
		wantSleeps[i] = time.Second
	}

	t.Run("transport error keeps polling", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var accepts atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				accepts.Add(1)
				_ = conn.Close() // instant EOF/reset: a non-refused blip
			}
		}()
		clk := newFakeClock(nil)
		c := &Control{
			httpBase: "http://" + ln.Addr().String(),
			client:   &http.Client{Timeout: probeHTTPTimeout},
			now:      clk.now,
			sleep:    clk.sleep,
		}
		err = c.waitPortClosed(context.Background())
		if err == nil || err.Error() != wantErr {
			t.Fatalf("err = %v, want %q", err, wantErr)
		}
		assertSleeps(t, clk, wantSleeps)
		if got := accepts.Load(); got < 30 {
			t.Fatalf("kept polling? accepts = %d, want >= 30", got)
		}
	})

	t.Run("answering endpoint keeps polling", func(t *testing.T) {
		var hits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		clk := newFakeClock(nil)
		c := &Control{
			httpBase: ts.URL,
			client:   &http.Client{Timeout: probeHTTPTimeout},
			now:      clk.now,
			sleep:    clk.sleep,
		}
		err := c.waitPortClosed(context.Background())
		if err == nil || err.Error() != wantErr {
			t.Fatalf("err = %v, want %q", err, wantErr)
		}
		assertSleeps(t, clk, wantSleeps)
		if got := hits.Load(); got != 30 {
			t.Fatalf("hits = %d, want 30 (one probe per poll)", got)
		}
	})
}

// TestLifecycleCloseSleepsAppExitIntervalAfterConsumption pins the
// post-consumption order (the reviewed transport's): after the listing observes
// the quit file consumed, the 5s app exit interval runs before returning —
// and a consumed quit triggers no cleanup DELE.
func TestLifecycleCloseSleepsAppExitIntervalAfterConsumption(t *testing.T) {
	log := &eventLog{}
	clk := newFakeClock(log)
	srv := newFakeFTP(t, log,
		[]string{"app-args.txt"},         // initial listing: no pending quit
		[]string{"app-args.txt", "quit"}, // poll 1: still pending
		[]string{"app-args.txt"},         // poll 2: consumed
	)
	c := &Control{host: "127.0.0.1", appDir: testAppDir, ftpPort: srv.port(), now: clk.now, sleep: clk.sleep}
	if err := c.lifecycleClose(); err != nil {
		t.Fatalf("lifecycleClose: %v", err)
	}
	assertSleeps(t, clk, []time.Duration{
		quitWaitInterval, // poll 1
		quitWaitInterval, // poll 2
		5 * time.Second,  // post-consumption app exit interval
	})
	consumed := log.indexOf("list:2:quit=false")
	exit := log.indexOf("sleep:5s")
	if consumed < 0 || exit < 0 || consumed > exit {
		t.Fatalf("the 5s exit sleep must come after the consumption listing; events = %v", log.snapshot())
	}
	if got := srv.deledPaths(); len(got) != 0 {
		t.Fatalf("a consumed quit must not trigger cleanup, DELE = %v", got)
	}
	if got := srv.storedBody(quitFilePath(testAppDir)); got != "quit\n" {
		t.Fatalf("quit handshake body = %q, want %q", got, "quit\n")
	}
}

// TestLifecycleCloseTimeoutDeletesPendingQuit pins the timeout path
// (the reviewed transport's): the pending quit file is DELE'd before the error
// returns, and a failing DELETE is reported distinctly, never swallowed.
func TestLifecycleCloseTimeoutDeletesPendingQuit(t *testing.T) {
	lists := func() [][]string {
		out := [][]string{{"app-args.txt"}} // initial listing: no pending quit
		for i := 0; i < quitWaitTries; i++ {
			out = append(out, []string{"app-args.txt", "quit"}) // never consumed
		}
		return out
	}
	wantSleeps := make([]time.Duration, quitWaitTries)
	for i := range wantSleeps {
		wantSleeps[i] = quitWaitInterval
	}
	const baseErr = "console: existing app helper did not acknowledge consumed quit request"

	t.Run("cleanup succeeds", func(t *testing.T) {
		log := &eventLog{}
		clk := newFakeClock(log)
		srv := newFakeFTP(t, log, lists()...)
		c := &Control{host: "127.0.0.1", appDir: testAppDir, ftpPort: srv.port(), now: clk.now, sleep: clk.sleep}
		err := c.lifecycleClose()
		if err == nil || err.Error() != baseErr {
			t.Fatalf("err = %v, want %q", err, baseErr)
		}
		assertSleeps(t, clk, wantSleeps) // 30 polls, no 5s exit sleep
		if got := srv.deledPaths(); len(got) != 1 || got[0] != quitFilePath(testAppDir) {
			t.Fatalf("DELE = %v, want [%s]", got, quitFilePath(testAppDir))
		}
	})

	t.Run("cleanup fails", func(t *testing.T) {
		log := &eventLog{}
		clk := newFakeClock(log)
		srv := newFakeFTP(t, log, lists()...)
		srv.setDeleCode(550)
		c := &Control{host: "127.0.0.1", appDir: testAppDir, ftpPort: srv.port(), now: clk.now, sleep: clk.sleep}
		err := c.lifecycleClose()
		if err == nil {
			t.Fatal("want error")
		}
		if !strings.Contains(err.Error(), baseErr) || !strings.Contains(err.Error(), "quit cleanup failed") {
			t.Fatalf("err = %v, want both the unacknowledged-quit fact and the cleanup failure", err)
		}
		assertSleeps(t, clk, wantSleeps)
		if got := srv.deledPaths(); len(got) != 1 || got[0] != quitFilePath(testAppDir) {
			t.Fatalf("DELE = %v, want [%s]", got, quitFilePath(testAppDir))
		}
	})
}
