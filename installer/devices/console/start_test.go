package console

// The Start launch-authority guard (the ported launch-authority rules):
// a positively ready+idle box is a NO-OP ("already-idle
// metadata needs no restart"); a launch requires positively refused + no
// pending quit + a byte-identical NAMED startup ("a timeout, loading response
// or unrecognized startup is not permission to launch"). Everything here is
// local and synthetic (fake FTP helper, fake app loader, a transport-level
// stopped/ready endpoint flip).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func newStartControl(t *testing.T, client *http.Client, ftp *fakeFTP, loader *fakeLoader,
	startupFor func(string) ([]byte, error), profileFor func(string) (string, bool), profiles []string) *Control {
	t.Helper()
	return &Control{
		host:       "127.0.0.1",
		appDir:     testAppDir,
		httpBase:   "http://console.test:8081", // the endpoint fake's dial ignores the address
		ftpPort:    ftp.port(),
		loaderPort: loader.port(),
		launcher:   []byte("test-launcher-elf"),
		startupFor: startupFor,
		profileFor: profileFor,
		profiles:   func() []string { return profiles },
		client:     client,
		now:        time.Now,
		sleep:      time.Sleep,
	}
}

func startupMap(m map[string][]byte) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		b, ok := m[name]
		if !ok {
			return nil, fmt.Errorf("unknown profile %q", name)
		}
		return b, nil
	}
}

func assertDenied(t *testing.T, err error, code string) {
	t.Helper()
	var sd *StartDenied
	if !errors.As(err, &sd) {
		t.Fatalf("err = %v, want typed *StartDenied", err)
	}
	if sd.Code != code {
		t.Fatalf("denial code = %q, want %q (err %v)", sd.Code, code, err)
	}
}

// TestStartNoOpsOnReadyIdle: a ready + idle box needs no restart — Start
// returns the observed status and never touches the app loader or the FTP
// helper ("already-idle metadata needs no restart"; never relaunch a live
// box).
func TestStartNoOpsOnReadyIdle(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false))
	ep.setRefused(false) // the box is up
	log := &eventLog{}
	ftp := newFakeFTP(t, log, []string{"app-args.txt"})
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha"})

	got, err := c.Start(context.Background())
	if err != nil {
		t.Fatalf("Start on a ready+idle box: %v", err)
	}
	if got.Status.State != "ready" || got.Status.Profile != "alpha" {
		t.Fatalf("result = %+v, want ready/alpha", got.Status)
	}
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("a live box is never relaunched: loader accepts = %d, want 0", accepts)
	}
	if ops := log.snapshot(); len(ops) != 0 {
		t.Fatalf("a ready no-op touches no device file: ftp ops = %v, want none", ops)
	}
}

// TestStartDeniesOnUnprovenStatus: anything but a positively established
// device state denies BY NAME and never launches (a timeout or a loading
// response is not permission to launch).
func TestStartDeniesOnUnprovenStatus(t *testing.T) {
	t.Parallel()
	identityBroken := func() http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		})
		mux.HandleFunc("/props", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"total_slots":2,"default_generation_settings":{"n_ctx":4096},"model_path":"m-alpha"}`))
		})
		mux.HandleFunc("/slots", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"n_ctx":4096,"is_processing":false}]`))
		})
		return mux
	}
	cases := map[string]http.Handler{
		"health not ok": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"degraded"}`))
		}),
		"slot identity unproven": identityBroken(),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ep := newFakeEndpoint(t, h)
			ep.setRefused(false) // reachable, but the state is not positively established
			ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
			loader := newFakeLoader(t)
			c := newStartControl(t, ep.client(), ftp, loader,
				startupMap(map[string][]byte{"alpha": []byte("alpha\n")}),
				func(model string) (string, bool) { return "alpha", model == "m-alpha" },
				[]string{"alpha"})
			_, err := c.Start(context.Background())
			assertDenied(t, err, StartStatusUnproven)
			if _, accepts, _ := loader.snapshot(); accepts != 0 {
				t.Fatalf("unproven status must never launch: loader accepts = %d", accepts)
			}
		})
	}
}

// TestStartDeniesOnBusy: a ready box that is SERVING is denied by name — a
// live box (busy even more than idle) is never relaunched.
func TestStartDeniesOnBusy(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", true))
	ep.setRefused(false)
	ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha"})
	_, err := c.Start(context.Background())
	assertDenied(t, err, StartBusy)
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("a busy box must never be relaunched: loader accepts = %d", accepts)
	}
}

// TestStartDeniesOnPendingQuit: a pending quit handshake is not permission
// to launch (the ported "no pending quit" precondition).
func TestStartDeniesOnPendingQuit(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false)) // stays refused: the box is stopped
	ftp := newFakeFTP(t, nil,
		[]string{"app-args.txt", "quit"}, // the pending quit marker
	)
	ftp.seedFile(startupFilePath(testAppDir), "alpha\n")
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha"})
	_, err := c.Start(context.Background())
	assertDenied(t, err, StartPendingQuit)
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("a pending quit must never launch: loader accepts = %d", accepts)
	}
}

// TestStartDeniesOnUnrecognizedStartup: app-args.txt matching NO registered
// profile's startup is not permission to launch.
func TestStartDeniesOnUnrecognizedStartup(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false)) // refused: stopped
	ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
	ftp.seedFile(startupFilePath(testAppDir), "something-else\n")
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\n"), "beta": []byte("beta\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha", "beta"})
	_, err := c.Start(context.Background())
	assertDenied(t, err, StartStartupForeign)
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("an unrecognized startup must never launch: loader accepts = %d", accepts)
	}
}

// TestStartDeniesOnAmbiguousStartup: startup bytes matching MORE than one
// registered profile name no identity — deny, never guess.
func TestStartDeniesOnAmbiguousStartup(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false)) // refused: stopped
	ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
	ftp.seedFile(startupFilePath(testAppDir), "same\n")
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("same\n"), "beta": []byte("same\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha", "beta"})
	_, err := c.Start(context.Background())
	assertDenied(t, err, StartStartupAmbiguous)
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("an ambiguous startup must never launch: loader accepts = %d", accepts)
	}
}

// TestStartDeniesOnUnreadableStartup: a failed startup read is not proof of
// anything and never permission to launch.
func TestStartDeniesOnUnreadableStartup(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false)) // refused: stopped
	ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
	ftp.seedFile(startupFilePath(testAppDir), "alpha\n")
	ftp.setRetrCode(550) // the read fails: unproven, never a launch
	loader := newFakeLoader(t)
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\n")}),
		func(model string) (string, bool) { return "alpha", model == "m-alpha" },
		[]string{"alpha"})
	_, err := c.Start(context.Background())
	assertDenied(t, err, StartStartupUnread)
	if _, accepts, _ := loader.snapshot(); accepts != 0 {
		t.Fatalf("an unreadable startup must never launch: loader accepts = %d", accepts)
	}
}

// TestStartLaunchesOnRefusedCleanRecognized: the ported launch authority,
// positive — positively refused inference port + no pending quit + a
// byte-identical NAMED startup streams the pinned launcher to the app loader
// and waits positively ready on the startup's named identity.
func TestStartLaunchesOnRefusedCleanRecognized(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-alpha", false)) // refused until launch brings it up
	log := &eventLog{}
	ftp := newFakeFTP(t, log, []string{"app-args.txt"})
	ftp.seedFile(startupFilePath(testAppDir), "alpha\nm-alpha\n")
	loader := newFakeLoader(t)
	loader.onAccept = func() error { ep.setRefused(false); return nil } // the box comes up
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\nm-alpha\n"), "beta": []byte("beta\nm-beta\n")}),
		func(model string) (string, bool) {
			if model == "m-alpha" {
				return "alpha", true
			}
			return "beta", model == "m-beta"
		},
		[]string{"alpha", "beta"})

	got, err := c.Start(context.Background())
	if err != nil {
		t.Fatalf("Start on refused+clean+recognized: %v", err)
	}
	if got.Status.State != "ready" || got.Status.Profile != "alpha" {
		t.Fatalf("result = %+v, want ready/alpha", got.Status)
	}
	payload, accepts, acceptErr := loader.snapshot()
	if accepts != 1 {
		t.Fatalf("loader accepts = %d, want exactly 1", accepts)
	}
	if acceptErr != nil {
		t.Fatalf("loader hook: %v", acceptErr)
	}
	if string(payload) != "test-launcher-elf" {
		t.Fatalf("launched payload = %q, want the pinned launcher", payload)
	}
	if log.indexOf("retr:"+startupFilePath(testAppDir)) < 0 {
		t.Fatalf("the guard must positively read the startup before launching; ftp ops = %v", log.snapshot())
	}
}

// TestStartErrorsWhenReadyIdentityDiffersFromStartup: the launch authority
// held (the guard passed) but the served identity is NOT the startup's named
// profile — a typed mismatch error, never a fake success.
func TestStartErrorsWhenReadyIdentityDiffersFromStartup(t *testing.T) {
	t.Parallel()
	ep := newFakeEndpoint(t, readyHandler("m-beta", false))
	ftp := newFakeFTP(t, nil, []string{"app-args.txt"})
	ftp.seedFile(startupFilePath(testAppDir), "alpha\nm-alpha\n")
	loader := newFakeLoader(t)
	loader.onAccept = func() error { ep.setRefused(false); return nil }
	c := newStartControl(t, ep.client(), ftp, loader,
		startupMap(map[string][]byte{"alpha": []byte("alpha\nm-alpha\n"), "beta": []byte("beta\nm-beta\n")}),
		func(model string) (string, bool) {
			if model == "m-alpha" {
				return "alpha", true
			}
			return "beta", model == "m-beta"
		},
		[]string{"alpha", "beta"})

	_, err := c.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ready identity mismatch") {
		t.Fatalf("err = %v, want the ready identity mismatch", err)
	}
	if _, accepts, _ := loader.snapshot(); accepts != 1 {
		t.Fatalf("the authorized launch must have run exactly once, loader accepts = %d", accepts)
	}
}
