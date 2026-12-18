package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

// P6 apply-render tests: the ROOT SCRIPT's own contract — embedded pins match
// embedded bytes, the script parses (bash -n), the required sections exist
// (idempotent re-run paths, verification section, ROLLBACK line), and every
// NEG input is refused by name BEFORE a byte is rendered. Plus the cards.json
// drift test binding the deployed registration to the render's profile shape.

const testPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIF6tWq1gLmS1z7S2r5lYqW3Z8k1WJ9z9T0xU3nR4pQ2v test-key"

func testProfiles() Profiles {
	p, err := ParseProfiles([]byte(`{
  "alpha": {
    "model": "/var/lib/mg3-remote/models/remote-model-a/model-Q4_K_M.gguf",
    "context_tokens": 43008,
    "gpu_kv": true,
    "sha256": "7b95847ce1684f98d96f13bad2daaeffcfd2f95ea2ff3821ee68943590a10159",
    "binary": {"path": "/usr/local/libexec/mg3-remote/bin/llama-server", "sha256": "d0d8a9d511d11365b1fdb67c3a4f136409994b87afd7bce7e73349a222d3ba0d"}
  },
  "beta-q8_0": {
    "model": "/var/lib/mg3-remote/models/beta-q8_0/model-b-Q8_0.gguf",
    "context_tokens": 32768,
    "gpu_kv": true,
    "sha256": "8f6b24182258205e9e01e21f1f24a1f208c1e8115578825d202ce39976af20b6",
    "binary": {"path": "/usr/local/libexec/mg3-remote/bin/llama-server", "sha256": "d0d8a9d511d11365b1fdb67c3a4f136409994b87afd7bce7e73349a222d3ba0d"}
  },
  "gamma-vl": {
    "model": "/var/lib/mg3-remote/models/gamma-vl/model-c-vl-Q8_0.gguf",
    "context_tokens": 32768,
    "gpu_kv": true,
    "sha256": "e138e54189a751d90ea8c0b236360490613ecd465d28d68fa6094d3db7fa6727",
    "binary": {"path": "/usr/local/libexec/mg3-remote/bin/llama-server", "sha256": "d0d8a9d511d11365b1fdb67c3a4f136409994b87afd7bce7e73349a222d3ba0d"},
    "mmproj": {"path": "/var/lib/mg3-remote/models/gamma-vl/mmproj-model-c-vl-Q8_0.gguf", "sha256": "c5c5b58d544a18da919172d2d0368090ea1a4a351b6feb7f8a326a264a5918ab"}
  }
}`))
	if err != nil {
		panic(err)
	}
	return p
}

func testInput() ApplyInput {
	return ApplyInput{
		Anchor:   "alpha",
		Profiles: testProfiles(),
		Install: []InstallRow{
			{Source: "/srv/staging/models/model-b/model-b-Q8_0.gguf",
				Dest: "/var/lib/mg3-remote/models/beta-q8_0/model-b-Q8_0.gguf"},
			{Source: "/srv/staging/models/model-c-vl/model-c-vl-Q8_0.gguf",
				Dest: "/var/lib/mg3-remote/models/gamma-vl/model-c-vl-Q8_0.gguf"},
			{Source: "/srv/staging/models/model-c-vl/mmproj-model-c-vl-Q8_0.gguf",
				Dest: "/var/lib/mg3-remote/models/gamma-vl/mmproj-model-c-vl-Q8_0.gguf"},
		},
		StagingRoot:      "/srv/staging/models",
		StaticSource:     "/home/builder/src/llama.cpp/build/bin/llama-server",
		StaticDest:       "/usr/local/libexec/mg3-remote/bin/llama-server",
		StaticSHA:        "d0d8a9d511d11365b1fdb67c3a4f136409994b87afd7bce7e73349a222d3ba0d",
		StockBinary:      Artifact{Path: "/usr/bin/llama-server", Sha256: "68c4ea0294e0e4a3334d2cab115e86472a06abeeaa8de07635f97713bba8fcea"},
		AuthorizedKeyPub: testPubKey,
		PayloadDir:       "/tmp/opencode/remote-apply/payload",
		RemoteRuntimeSHA: "1111111111111111111111111111111111111111111111111111111111111111",
		Originals:        DeployedOriginals(),
	}
}

func renderOK(t *testing.T, in ApplyInput) string {
	t.Helper()
	raw, err := RenderRootScript(in)
	if err != nil {
		t.Fatalf("RenderRootScript: %v", err)
	}
	return string(raw)
}

// POS: the rendered script parses and carries the sections the brief
// requires: strict mode, the baseline gate, idempotent re-run paths, the
// verification section and the ROLLBACK line.
func TestRenderRootScriptSections(t *testing.T) {
	s := renderOK(t, testInput())
	for _, want := range []string{
		"set -euo pipefail",
		"=== preflight: reviewed baseline ===",
		"check_baseline",
		"install_artifact",
		"install_binary",
		"book_original",
		"visudo -cf \"$STAGED_sudoers\"",
		"visudo -c",
		"sshd -t",
		"install-unit --file",
		"--expect-sha",
		"=== verification ===",
		"verify_pin unit ",
		"verify_pin anchor-model ",
		"verify_pin static-binary ",
		"verify_pin stock-binary ",
		"verify_pin remote-runtime ",
		"readable_by_llama ",
		"SSH_ORIGINAL_COMMAND=\"GET /lifecycle\"",
		"OK unchanged:",
		"ROLLBACK: bash $BACKUP_DIR/rollback.sh",
		"restore unit.service.original",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rendered script missing %q", want)
		}
	}
	// bash -n is enforced inside RenderRootScript; assert the strictness of
	// the assert-only sshd policy (never rewritten).
	if strings.Contains(s, "install_staged \"sshd-policy\"") {
		t.Error("sshd policy must be asserted, never installed")
	}
}

// POS: every embedded payload's self-check pin equals the sha256 of the
// bytes the script will write (the "single validated artifact" contract).
func TestRenderRootScriptEmbeddedPins(t *testing.T) {
	s := renderOK(t, testInput())
	re := regexp.MustCompile(`stage_text "([^"]+)" "([0-9]{4})" "([^"]+)" "([0-9a-f]{64})" <<'([^']+)'\n`)
	matches := re.FindAllStringSubmatchIndex(s, -1)
	if len(matches) != 6 {
		t.Fatalf("want 6 embedded payloads, got %d", len(matches))
	}
	for _, m := range matches {
		name := s[m[2]:m[3]]
		want := s[m[8]:m[9]]
		tag := s[m[10]:m[11]]
		body := s[m[1]:]
		end := strings.Index(body, "\n"+tag+"\n")
		if end < 0 {
			t.Fatalf("payload %s: heredoc tag %s never terminates", name, tag)
		}
		content := body[:end+1] // heredoc body incl. trailing newline
		sum := sha256.Sum256([]byte(content))
		got := hex.EncodeToString(sum[:])
		if got != want {
			t.Errorf("payload %s: pin %s does not match embedded bytes (%s)", name, want, got)
		}
	}
}

// POS: the selection seed publishes the anchor selection in the mode the
// pack's own WriteAtomic publishes (0644). A mktemp default (0600) leaves
// the seeded selection unreadable to the serving account and the swapped-in
// unit dies on every start — the crash-loop class this render fixes: the
// seed must RUN on re-apply, so the mode transfer is load-bearing.
func TestRenderRootScriptSelectionSeedMode(t *testing.T) {
	s := renderOK(t, testInput())
	markers := []string{
		`SEL_TMP="$(mktemp "$SELECTION_PATH.remoteapply.XXXXXX")"`,
		`printf '{"profile": "%s"}\n' "$ANCHOR" > "$SEL_TMP"`,
		`chown root:root "$SEL_TMP"`,
		`chmod 0644 "$SEL_TMP"`,
		`mv -f "$SEL_TMP" "$SELECTION_PATH"`,
	}
	pos := -1
	for _, m := range markers {
		i := strings.Index(s, m)
		if i < 0 {
			t.Fatalf("selection seed block missing %q", m)
		}
		if i < pos {
			t.Fatalf("selection seed step out of order at %q", m)
		}
		pos = i
	}
}

// NEG set: every unrenderable input is refused by name before rendering.
func TestRenderRootScriptRefusals(t *testing.T) {
	mut := map[string]func(*ApplyInput){
		"anchor not registered": func(in *ApplyInput) { in.Anchor = "nope" },
		"anchor name unsafe":    func(in *ApplyInput) { in.Anchor = "a b" },
		"model without install row": func(in *ApplyInput) {
			in.Install = in.Install[:1]
		},
		"install dest names nothing": func(in *ApplyInput) {
			in.Install = append(in.Install, InstallRow{
				Source: "/srv/staging/models/model-b/model-b-Q8_0.gguf",
				Dest:   "/var/lib/mg3-remote/models/beta-q8_0/stray.gguf"})
		},
		"duplicate install dest": func(in *ApplyInput) {
			in.Install = append(in.Install, in.Install[0])
		},
		"source outside staging root": func(in *ApplyInput) {
			in.Install[0].Source = "/etc/passwd"
		},
		"binary pin mismatch": func(in *ApplyInput) {
			in.Profiles["alpha"] = Profile{Model: in.Profiles["alpha"].Model, ContextTokens: 1,
				GpuKV: true, Sha256: in.Profiles["alpha"].Sha256,
				Binary: &Artifact{Path: "/usr/local/libexec/mg3-remote/bin/llama-server",
					Sha256: "2222222222222222222222222222222222222222222222222222222222222222"}}
		},
		"static pin malformed":  func(in *ApplyInput) { in.StaticSHA = "abc" },
		"key not ed25519":       func(in *ApplyInput) { in.AuthorizedKeyPub = "ssh-rsa AAAA key" },
		"payload pin malformed": func(in *ApplyInput) { in.RemoteRuntimeSHA = "zz" },
		"original name unsafe": func(in *ApplyInput) {
			in.Originals = append(in.Originals, OriginalPin{Name: "a b", Path: "/x", SHA: ""})
		},
		"original path unsafe": func(in *ApplyInput) {
			in.Originals = append(in.Originals, OriginalPin{Name: "ok-name", Path: "/a b", SHA: ""})
		},
	}
	for name, m := range mut {
		in := testInput()
		m(&in)
		if _, err := RenderRootScript(in); err == nil {
			t.Errorf("%s: render succeeded, want named refusal", name)
		}
	}
}

// POS: deterministic render — the same input is byte-identical.
func TestRenderRootScriptDeterministic(t *testing.T) {
	a := renderOK(t, testInput())
	b := renderOK(t, testInput())
	if a != b {
		t.Error("render is not deterministic")
	}
}

// NEG: heredoc content that carries the tag or a CR is refused (a payload
// could otherwise escape its heredoc into executable script text).
func TestHeredocSafe(t *testing.T) {
	if err := heredocSafe("REMOTEEOF_x", "fine\ntext\n"); err != nil {
		t.Errorf("plain content refused: %v", err)
	}
	if err := heredocSafe("REMOTEEOF_x", "a\nREMOTEEOF_x\nb\n"); err == nil {
		t.Error("tag-bearing content accepted")
	}
	if err := heredocSafe("REMOTEEOF_x", "a\r\nb\n"); err == nil {
		t.Error("CR content accepted")
	}
}
