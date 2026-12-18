package rostermon

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// serveOnce accepts one connection, runs handle on it and closes it.
func serveOnce(t *testing.T, handle func(conn net.Conn)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roster.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn)
	}()
	t.Cleanup(func() { <-done })
	return path
}

// readRequest reads the one request line the client must send.
func readRequest(t *testing.T, conn net.Conn) string {
	t.Helper()
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Errorf("read request: %v", err)
		return ""
	}
	return strings.TrimSpace(string(buf[:n]))
}

const normalResponse = `{"result":{"type":"session_snapshot","snapshot":{"agents":[` +
	`{"display_agent":"OPENCODE","agent_status":"WORKING","name":"Wall Recode","focused":true,"state_change_seq":42,"workspace_id":"ws-1","tab_id":"tab-1","pane_id":"pane-1"},` +
	`{"agent":"opencode","agent_status":"idle","name":"","terminal_title_stripped":"OC shadow wall > pane","workspace_id":"ws-2"},` +
	`{"agent":"OPENCODE","agent_status":"blocked","name":"/home/operator/project-x","terminal_title_stripped":"other"},` +
	`{"agent":"CODEX","agent_status":"weird-status","state_change_seq":"oops"},` +
	`{"display_agent":"","agent_status":"done"},` +
	`{"agent":"M1","focused":"yes","state_change_seq":"7"},` +
	`{"agent":"M2"},` +
	`{"agent":"M3"}` +
	`]}}}` + "\n"

func TestFetchNormal(t *testing.T) {
	path := serveOnce(t, func(conn net.Conn) {
		got := readRequest(t, conn)
		want := `{"id":"mg3-shadow-snapshot","method":"session.snapshot","params":{}}`
		if got != want {
			t.Errorf("request = %q, want %q", got, want)
		}
		_, _ = conn.Write([]byte(normalResponse))
	})

	c := New()
	c.SocketPath = path
	c.Timeout = 2 * time.Second
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Agents) != 7 {
		t.Fatalf("agents = %d, want every named row", len(snap.Agents))
	}

	a0 := snap.Agents[0]
	if a0.Agent != "OPENCODE" || a0.Status != StatusWorking || a0.Session != "WALL RECODE" {
		t.Errorf("agent0 = %+v", a0)
	}
	if !a0.Focused || a0.Sequence != 42 {
		t.Errorf("agent0 focus/seq = %v/%d", a0.Focused, a0.Sequence)
	}
	if len(a0.Key) != 16 {
		t.Errorf("key = %q, want 16 hex chars", a0.Key)
	}

	a1 := snap.Agents[1]
	if a1.Session != "SHADOW WALL > PANE" {
		t.Errorf("agent1 session = %q, want SHADOW WALL > PANE", a1.Session)
	}
	if a1.Status != StatusIdle {
		t.Errorf("agent1 status = %q", a1.Status)
	}

	a2 := snap.Agents[2]
	if a2.Session != "OTHER" {
		t.Errorf("path-like name must be dropped, got %q", a2.Session)
	}
	if a2.Status != StatusBlocked {
		t.Errorf("agent2 status = %q", a2.Status)
	}

	a3 := snap.Agents[3]
	if a3.Status != StatusUnknown || a3.Sequence != 0 {
		t.Errorf("agent3 = %+v", a3)
	}
	if a3.Session != "CODEX SESSION" {
		t.Errorf("agent3 session = %q", a3.Session)
	}

	if snap.Agents[4].Session != "M1 SESSION" || snap.Agents[4].Sequence != 7 {
		t.Errorf("agent4 = %+v", snap.Agents[4])
	}
}

func TestFetchKeysUnique(t *testing.T) {
	path := serveOnce(t, func(conn net.Conn) {
		readRequest(t, conn)
		_, _ = conn.Write([]byte(normalResponse))
	})
	c := New()
	c.SocketPath = path
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	seen := map[string]bool{}
	for _, a := range snap.Agents {
		if seen[a.Key] {
			t.Errorf("duplicate opaque key %q", a.Key)
		}
		seen[a.Key] = true
		if len(a.Key) != 16 {
			t.Errorf("key %q not 16 hex chars", a.Key)
		}
	}
}

func TestFetchEmptyValid(t *testing.T) {
	// EOF-delimited response without a trailing newline is still valid.
	path := serveOnce(t, func(conn net.Conn) {
		readRequest(t, conn)
		_, _ = conn.Write([]byte(`{"result":{"type":"session_snapshot","snapshot":{"agents":[]}}}`))
	})
	c := New()
	c.SocketPath = path
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Agents) != 0 {
		t.Errorf("agents = %d, want 0", len(snap.Agents))
	}
}

func TestFetchProtocolErrors(t *testing.T) {
	for name, body := range map[string]string{
		"invalid_json":   `{"result":`,
		"not_object":     `[]`,
		"wrong_type":     `{"result":{"type":"nope","snapshot":{"agents":[]}}}`,
		"missing_result": `{"error":"gone"}`,
		"missing_snap":   `{"result":{"type":"session_snapshot"}}`,
		"missing_agents": `{"result":{"type":"session_snapshot","snapshot":{}}}`,
		"agents_wrong":   `{"result":{"type":"session_snapshot","snapshot":{"agents":5}}}`,
		"empty":          "",
	} {
		t.Run(name, func(t *testing.T) {
			path := serveOnce(t, func(conn net.Conn) {
				readRequest(t, conn)
				_, _ = conn.Write([]byte(body))
			})
			c := New()
			c.SocketPath = path
			snap, err := c.Fetch(context.Background())
			if err == nil || !IsKind(err, KindProtocol) {
				t.Fatalf("Fetch err = %v, want protocol", err)
			}
			if snap != nil {
				t.Errorf("snapshot = %v, want nil", snap)
			}
		})
	}
}

func TestFetchGarbageRowsSkipped(t *testing.T) {
	body := `{"result":{"type":"session_snapshot","snapshot":{"agents":[` +
		`42, "nope", {"agent_status":"idle"}, {"display_agent":"OK1"}, null, {"display_agent":"OK2"}]}}}` + "\n"
	path := serveOnce(t, func(conn net.Conn) {
		readRequest(t, conn)
		_, _ = conn.Write([]byte(body))
	})
	c := New()
	c.SocketPath = path
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Agents) != 2 || snap.Agents[0].Agent != "OK1" || snap.Agents[1].Agent != "OK2" {
		t.Fatalf("agents = %+v, want [OK1 OK2]", snap.Agents)
	}
}

func TestFetchConnectRefused(t *testing.T) {
	c := New()
	c.SocketPath = filepath.Join(t.TempDir(), "missing.sock")
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindUnavailable) {
		t.Fatalf("Fetch err = %v, want unavailable", err)
	}
}

func TestFetchTimeout(t *testing.T) {
	path := serveOnce(t, func(conn net.Conn) {
		readRequest(t, conn)
		time.Sleep(300 * time.Millisecond) // never answer within budget
	})
	c := New()
	c.SocketPath = path
	c.Timeout = 50 * time.Millisecond
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

func TestFetchTooLarge(t *testing.T) {
	path := serveOnce(t, func(conn net.Conn) {
		readRequest(t, conn)
		_, _ = conn.Write([]byte(strings.Repeat("x", 4096)))
	})
	c := New()
	c.SocketPath = path
	c.MaxResponseBytes = 64
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindTooLarge) {
		t.Fatalf("Fetch err = %v, want too_large", err)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := New()
	c.SocketPath = filepath.Join(t.TempDir(), "roster.sock")
	_, err := c.Fetch(ctx)
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}
