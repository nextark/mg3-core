package console

// The synthetic device harness for the Start launch-authority guard: the
// strict status surface (Status()'s /health + /props + /slots), the fake TCP
// app loader (the pinned-ELF sink) and a transport-level stopped/ready flip
// (a positively refused dial vs the live endpoint — the exact error class
// isConnRefused recognizes, with no ephemeral port ever freed and therefore
// no cross-test bind race). Everything is local and synthetic — the real box
// is never contacted.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// fakeLoader is the synthetic console app loader (TCP 9021): it records the
// launched payload and accept count, reading each stream to EOF like the
// real loader. onAccept runs at accept (the test's stopped->ready flip — the
// box comes up when launched); its error is recorded, never fatal from a
// non-test goroutine.
type fakeLoader struct {
	ln       net.Listener
	onAccept func() error

	mu       sync.Mutex
	payload  []byte
	accepts  int
	acceptEr error
}

func newFakeLoader(t *testing.T) *fakeLoader {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &fakeLoader{ln: ln}
	go l.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return l
}

func (l *fakeLoader) port() int {
	return l.ln.Addr().(*net.TCPAddr).Port
}

func (l *fakeLoader) snapshot() (payload []byte, accepts int, acceptErr error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.payload...), l.accepts, l.acceptEr
}

func (l *fakeLoader) serve() {
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			return
		}
		l.mu.Lock()
		l.accepts++
		hook := l.onAccept
		l.mu.Unlock()
		if hook != nil {
			if err := hook(); err != nil {
				l.mu.Lock()
				l.acceptEr = err
				l.mu.Unlock()
			}
		}
		go func(conn net.Conn) {
			defer conn.Close()
			body, _ := io.ReadAll(conn)
			l.mu.Lock()
			l.payload = append(l.payload, body...)
			l.mu.Unlock()
		}(conn)
	}
}

// fakeEndpoint is the device's inference endpoint with a controlled reach:
// while REFUSED, every dial fails with the real refused error class
// (isConnRefused maps it to the device's stopped state); unrefused, the
// client reaches the live status handler. The handler's listener is owned
// from creation to cleanup — no port is ever freed for another test to grab.
type fakeEndpoint struct {
	srv *httptest.Server

	mu      sync.Mutex
	refused bool
}

func newFakeEndpoint(t *testing.T, h http.Handler) *fakeEndpoint {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &fakeEndpoint{srv: srv, refused: true}
}

// client returns the Control's HTTP client bound to this endpoint's reach
// (the transport boundary under test).
func (e *fakeEndpoint) client() *http.Client {
	return &http.Client{
		Timeout: probeHTTPTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				e.mu.Lock()
				refused := e.refused
				e.mu.Unlock()
				if refused {
					// The positively refused dial (Status's stopped state):
					// the exact *net.OpError class isConnRefused recognizes.
					return nil, &net.OpError{Op: "dial", Net: network,
						Err: errors.New("connect: connection refused")}
				}
				return (&net.Dialer{}).DialContext(ctx, network, e.srv.Listener.Addr().String())
			},
		},
	}
}

// setRefused flips the endpoint's reach (the stopped -> ready transition).
func (e *fakeEndpoint) setRefused(v bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refused = v
}

// readyHandler serves the console inference API's strict status surface with one
// loaded identity (model path) and busy flag: Status() positively establishes
// ready from it.
func readyHandler(model string, busy bool) http.Handler {
	busyJSON := "false"
	if busy {
		busyJSON = "true"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(fmt.Sprintf(`{"total_slots":1,"default_generation_settings":{"n_ctx":4096},"model_path":%q}`, model)))
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"n_ctx":4096,"is_processing":` + busyJSON + `}]`))
	})
	return mux
}
