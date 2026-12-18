package rostermon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStatusRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "status.json")
	now := time.Now()
	in := &Snapshot{At: now, Agents: []Agent{{Key: "k", Agent: "CLAUDE", Workspace: "MG3", Status: StatusWorking, Session: "S", Sequence: 7}}}
	if err := WriteStatus(path, in); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("status mode = %v, %v; want 0640", fi.Mode().Perm(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".status-*")); len(left) != 0 {
		t.Fatalf("publisher left staging files: %v", left)
	}
	r := Reader{Path: path, Now: func() time.Time { return now.Add(MaxStatusAge) }}
	got, err := r.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(got.Agents) != 1 || got.Agents[0] != in.Agents[0] {
		t.Fatalf("agents = %+v, want %+v", got.Agents, in.Agents)
	}
}

// A dead publisher, a bad file and a missing file never read as a live roster.
func TestStatusRefusals(t *testing.T) {
	t.Parallel()
	now := time.Now()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		return p
	}
	aged := filepath.Join(dir, "aged.json")
	if err := WriteStatus(aged, &Snapshot{At: now.Add(-MaxStatusAge - time.Second)}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		path string
		kind ErrorKind
	}{
		"aged":      {aged, KindStale},
		"missing":   {filepath.Join(dir, "absent.json"), KindUnavailable},
		"malformed": {write("bad.json", "{"), KindProtocol},
		"version":   {write("v9.json", `{"version":9,"at":"2026-11-03T00:00:00Z","agents":[]}`), KindProtocol},
	} {
		r := Reader{Path: tc.path, Now: func() time.Time { return now }}
		if _, err := r.Fetch(context.Background()); !IsKind(err, tc.kind) {
			t.Errorf("%s: err = %v, want %s", name, err, tc.kind)
		}
	}
}

// The live snapshot's shape: the workspace label joins on, any agent's own
// title names the session, a path-like label never crosses.
func TestProjectJoinsWorkspaces(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"result":{"type":"session_snapshot","snapshot":{
		"workspaces":[{"workspace_id":"w1","label":"mg3"},{"workspace_id":"w2","label":"/home/operator/secret"}],
		"agents":[
			{"agent":"claude","agent_status":"working","workspace_id":"w1","terminal_title_stripped":"Desk port status"},
			{"agent":"claude","agent_status":"idle","workspace_id":"w2","terminal_title_stripped":"claude"},
			{"agent":"codex","agent_status":"done","workspace_id":"gone"}
		]}}}`)
	agents, err := projectAgents(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 3 {
		t.Fatalf("agents = %d, want every row", len(agents))
	}
	if a := agents[0]; a.Workspace != "MG3" || a.Session != "DESK PORT STATUS" {
		t.Errorf("row 0 = %+v", a)
	}
	if a := agents[1]; a.Workspace != "" || a.Session != "CLAUDE SESSION" {
		t.Errorf("path-like workspace or tool-name title crossed: %+v", a)
	}
	if a := agents[2]; a.Workspace != "" || a.Session != "CODEX SESSION" {
		t.Errorf("row 2 = %+v", a)
	}
}
