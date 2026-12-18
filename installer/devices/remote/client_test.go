package remote

import (
	"context"
	"strings"
	"testing"

	seam "github.com/nextark/mg3-core/core/execution/device"
)

type fakeChannel struct {
	lines []string
	out   string
	err   error
}

func (f *fakeChannel) Do(ctx context.Context, requestLine string) ([]byte, error) {
	f.lines = append(f.lines, requestLine)
	if f.err != nil {
		return nil, f.err
	}
	return []byte(f.out), nil
}

func okResponse(body string) string {
	return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " +
		itoa(len(body)) + "\r\n\r\n" + body
}

func errResponse(body string) string {
	return "HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nContent-Length: " +
		itoa(len(body)) + "\r\n\r\n" + body
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// TestClientTypedPaths: the kernel's typed client over this pack's transport
// shape runs one typed request per session and strictly validates each body.
func TestClientTypedPaths(t *testing.T) {
	f := &fakeChannel{out: okResponse(`{"state":"ready","profile":"alpha","model":"/m","context_tokens":1,"busy":false,"pid":7}`)}
	client := seam.Client{Ch: f}
	status, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("status refused: %v", err)
	}
	if status.Profile != "alpha" || f.lines[0] != "GET /status" {
		t.Fatalf("wrong request line or decode: %q %+v", f.lines, status)
	}
	if _, err := client.Lifecycle(context.Background()); err == nil {
		t.Fatalf("status body accepted as lifecycle")
	}
}

func TestClientSelectCarriesProfile(t *testing.T) {
	f := &fakeChannel{out: okResponse(`{"state":"ready","profile":"beta","model":"/m","context_tokens":1,"busy":false,"pid":7}`)}
	client := seam.Client{Ch: f}
	if _, err := client.Select(context.Background(), "beta"); err != nil {
		t.Fatalf("select refused: %v", err)
	}
	if len(f.lines) != 1 || f.lines[0] != "POST /control/select/beta" {
		t.Fatalf("select request line wrong: %q", f.lines)
	}
	if _, err := client.Select(context.Background(), "bad name"); err == nil {
		t.Fatalf("unregistered-shape profile name sent to the device")
	}
}

// TestClientSurfacesTypedErrors: a non-2xx response is the device's exact
// reason, never a transport guess.
func TestClientSurfacesTypedErrors(t *testing.T) {
	f := &fakeChannel{out: errResponse(`{"error":"device is busy; refusing model transition"}`)}
	client := seam.Client{Ch: f}
	_, err := client.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refusing model transition") {
		t.Fatalf("device reason lost: %v", err)
	}
	f = &fakeChannel{out: errResponse(`not json`)}
	client = seam.Client{Ch: f}
	if _, err := client.Stop(context.Background()); err == nil || !strings.Contains(err.Error(), "unreadable body") {
		t.Fatalf("unreadable error body not named: %v", err)
	}
}

func TestClientRejectsMalformedResponse(t *testing.T) {
	f := &fakeChannel{out: "HTTP/1.1 200 OK\r\n\r\n{}"}
	client := seam.Client{Ch: f}
	if _, err := client.Status(context.Background()); err == nil {
		t.Fatalf("unshaped status body accepted")
	}
	f = &fakeChannel{out: "plain json, no framing"}
	client = seam.Client{Ch: f}
	if _, err := client.Status(context.Background()); err == nil {
		t.Fatalf("unframed response accepted")
	}
}

func TestSSHConfigRefusesBeforeDial(t *testing.T) {
	cfg := SSHConfig{}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("empty ssh config accepted")
	}
	cfg = SSHConfig{SSHPath: "/usr/bin/ssh", Port: 19322, User: "mg3-remote-control", Host: "192.0.2.102", KeyPath: "/k", KnownHosts: "/kh"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("deployed shape refused: %v", err)
	}
	if _, err := cfg.Do(context.Background(), "GET /nope"); err == nil {
		t.Fatalf("unknown request line sent to ssh")
	}
}
