package remote

import (
	"strings"
	"testing"
)

func fixtureUnitInput() UnitInput {
	return UnitInput{
		UnitName:   "mg3-remote-model.service",
		Root:       "/usr/local/libexec/mg3-remote",
		User:       "llama",
		Group:      "llama",
		WorkingDir: "/var/lib/llama",
		KVDirName:  "mg3-remote-kv",
	}
}

func TestRenderUnitIsThePinnedShape(t *testing.T) {
	raw, err := RenderUnit(fixtureUnitInput())
	if err != nil {
		t.Fatalf("unit render refused: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"ExecStart=/usr/local/libexec/mg3-remote/remote-runtime serve\n",
		"RuntimeDirectory=mg3-remote-kv",
		"RuntimeDirectoryMode=0700",
		"RuntimeDirectoryPreserve=yes",
		"Restart=on-failure",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("unit lost %q:\n%s", want, text)
		}
	}
	// The retired python runtime never comes back; the stock binary may only
	// appear as a recorded pin (its own test), never as an ExecStart of its own.
	for _, banned := range []string{"python", "runtime.py", "ExecStart=/usr/bin/llama-server"} {
		if strings.Contains(text, banned) {
			t.Errorf("unit carries the retired %q", banned)
		}
	}
	again, err := RenderUnit(fixtureUnitInput())
	if err != nil || string(again) != text {
		t.Fatalf("unit render is not deterministic")
	}
}

// TestRenderUnitRecordsStockPin: at APPLY time the stock-binary pin is
// recorded in the unit's ExecStart ("the stock binary is pinned at
// install") — serve verifies it before every exec and refuses an
// unpinned or mismatched stock binary by name.
func TestRenderUnitRecordsStockPin(t *testing.T) {
	in := fixtureUnitInput()
	in.StockBinary = &Artifact{Path: "/usr/bin/llama-server", Sha256: digestA}
	raw, err := RenderUnit(in)
	if err != nil {
		t.Fatalf("pinned unit refused: %v", err)
	}
	want := "ExecStart=/usr/local/libexec/mg3-remote/remote-runtime serve -stock-binary /usr/bin/llama-server -stock-sha256 " + digestA
	if !strings.Contains(string(raw), want) {
		t.Fatalf("unit lost the stock pin:\n%s", raw)
	}

	bad := fixtureUnitInput()
	bad.StockBinary = &Artifact{Path: "/usr/bin/llama-server", Sha256: "not-a-digest"}
	if _, err := RenderUnit(bad); err == nil {
		t.Fatalf("malformed stock pin rendered")
	}
	bad = fixtureUnitInput()
	bad.StockBinary = &Artifact{Path: "/bin/x serve\nExecStart=/bin/sh", Sha256: digestA}
	if _, err := RenderUnit(bad); err == nil {
		t.Fatalf("injection stock path rendered")
	}
}

func TestRenderUnitRefusesInjection(t *testing.T) {
	base := fixtureUnitInput()
	bad := base
	bad.Root = "/root/remote-runtime serve\nExecStart=/bin/sh"
	if _, err := RenderUnit(bad); err == nil {
		t.Errorf("injection root rendered")
	}
	bad = base
	bad.UnitName = "evil.service\n[Service]"
	if _, err := RenderUnit(bad); err == nil {
		t.Errorf("injection unit name rendered")
	}
	bad = base
	bad.User = "root\nUser="
	if _, err := RenderUnit(bad); err == nil {
		t.Errorf("injection user rendered")
	}
}
