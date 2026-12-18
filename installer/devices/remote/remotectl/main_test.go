package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam (typed client)
)

type fakeChannel struct {
	lines []string
	out   string
}

func (f *fakeChannel) Do(ctx context.Context, requestLine string) ([]byte, error) {
	f.lines = append(f.lines, requestLine)
	return []byte(f.out), nil
}

func okResponse(body string) string {
	return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " +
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

// TestRefusalsExitBeforeAnythingRuns: mgctl's discipline — an unknown verb,
// a wrong arity or an unregistered-shape profile name exits 2 and never
// opens the control channel.
func TestRefusalsExitBeforeAnythingRuns(t *testing.T) {
	cases := [][]string{
		{},
		{"unknown"},
		{"status", "extra"},
		{"select"},
		{"select", "a b"},
		{"select", "alpha;reboot"},
		{"render-provisioning"},
		{"render-provisioning", "a", "b"},
		{"render-provisioning", "/no/such/spec.json"},
	}
	for _, args := range cases {
		f := &fakeChannel{}
		var out, errw bytes.Buffer
		code := run(seam.Client{Ch: f}, args, &out, &errw)
		if code != exitRefused {
			t.Errorf("args %v exited %d, want %d", args, code, exitRefused)
		}
		if len(f.lines) != 0 {
			t.Errorf("args %v reached the device: %v", args, f.lines)
		}
	}
}

func TestVerbsMapToTypedRequestLines(t *testing.T) {
	cases := []struct {
		args []string
		want string
		body string
	}{
		{[]string{"status"}, "GET /status",
			`{"state":"ready","profile":"alpha","model":"/m","context_tokens":1,"busy":false,"pid":7}`},
		{[]string{"lifecycle"}, "GET /lifecycle",
			`{"ready":true,"state":"ready","profile":"alpha","unit":"u","pid":7,"registered_profiles":["alpha"],"actions":["GET /status"]}`},
		{[]string{"start"}, "POST /control/start",
			`{"state":"ready","profile":"alpha","model":"/m","context_tokens":1,"busy":false,"pid":7}`},
		{[]string{"stop"}, "POST /control/stop",
			`{"state":"stopped","profile":"alpha","busy":false,"pid":0}`},
		{[]string{"select", "beta"}, "POST /control/select/beta",
			`{"state":"ready","profile":"beta","model":"/m","context_tokens":1,"busy":false,"pid":7}`},
	}
	for _, tc := range cases {
		f := &fakeChannel{out: okResponse(tc.body)}
		var out, errw bytes.Buffer
		if code := run(seam.Client{Ch: f}, tc.args, &out, &errw); code != exitOK {
			t.Errorf("args %v exited %d: %s", tc.args, code, errw.String())
		}
		if len(f.lines) != 1 || f.lines[0] != tc.want {
			t.Errorf("args %v sent %v, want %q", tc.args, f.lines, tc.want)
		}
		if !strings.Contains(out.String(), `"profile"`) {
			t.Errorf("args %v printed no typed body: %q", tc.args, out.String())
		}
	}
}
