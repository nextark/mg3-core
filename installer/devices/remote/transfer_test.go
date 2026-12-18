package remote

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeArtifact(t *testing.T, dir, name string, n int, fill byte) (path, sha string) {
	t.Helper()
	path = filepath.Join(dir, name)
	write(t, path, bytesOf(n, fill))
	sha = digestOf(bytesOf(n, fill))
	return path, sha
}

func TestPublishRoundTrip(t *testing.T) {
	local := t.TempDir()
	remote := t.TempDir()
	src, sha := makeArtifact(t, local, "model.gguf", 8<<20, 'm')
	r := LocalRemote{Root: remote}
	receipt, err := Publish(context.Background(), r, src, "model.gguf.partial", "model.gguf", sha)
	if err != nil {
		t.Fatalf("publish refused a matching artifact: %v", err)
	}
	if receipt.Size != 8<<20 || receipt.WholeSHA256 != sha || receipt.PostPublishSHA != sha {
		t.Fatalf("receipt does not carry the proven facts: %+v", receipt)
	}
	if len(receipt.RangeChecks) != 5 {
		t.Fatalf("want 5 distributed range checks, got %d", len(receipt.RangeChecks))
	}
	seen := map[int64]bool{}
	for _, c := range receipt.RangeChecks {
		if c.Length != RangeLength {
			t.Fatalf("range check length %d", c.Length)
		}
		seen[c.Offset] = true
	}
	if len(seen) != 5 {
		t.Fatalf("range offsets are not distributed: %v", seen)
	}
	if _, err := os.Stat(filepath.Join(remote, "model.gguf")); err != nil {
		t.Fatalf("published name missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remote, "model.gguf.partial")); !os.IsNotExist(err) {
		t.Fatalf("staging name survived publish")
	}
}

// TestPublishRejectsWrongHashAtCorrectSize: the staged artifact's bytes
// differ from the pin although the size matches — refused BEFORE the rename
// publish, staging cleaned, nothing published (the model-c-vl-Q8_0 case).
func TestPublishRejectsWrongHashAtCorrectSize(t *testing.T) {
	local := t.TempDir()
	remote := t.TempDir()
	src, sha := makeArtifact(t, local, "model.gguf", 8<<20, 'm')
	r := LocalRemote{Root: remote}
	// Stage correct bytes, then corrupt one distributed block on the remote.
	corrupting := corruptRange{LocalRemote: r, off: (8<<20 - RangeLength) / 2}
	_, err := Publish(context.Background(), corrupting, src, "model.gguf.partial", "model.gguf", sha)
	if err == nil {
		t.Fatalf("corrupt remote artifact published")
	}
	if !strings.Contains(err.Error(), "range hash mismatch at offset") {
		t.Fatalf("refusal does not name the failed phase: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remote, "model.gguf")); !os.IsNotExist(err) {
		t.Fatalf("corrupt artifact was published")
	}
	if _, err := os.Stat(filepath.Join(remote, "model.gguf.partial")); !os.IsNotExist(err) {
		t.Fatalf("staging survived the refusal")
	}
}

func TestPublishRejectsLocalDigestMismatchByName(t *testing.T) {
	local := t.TempDir()
	remote := t.TempDir()
	src, _ := makeArtifact(t, local, "model.gguf", 8<<20, 'm')
	wrong := digestOf(bytesOf(8<<20, 'x'))
	_, err := Publish(context.Background(), LocalRemote{Root: remote}, src, "model.gguf.partial", "model.gguf", wrong)
	if err == nil || !strings.Contains(err.Error(), "local whole-file sha256 mismatch") || !strings.Contains(err.Error(), src) {
		t.Fatalf("local pin mismatch not refused by name: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remote, "model.gguf.partial")); !os.IsNotExist(err) {
		t.Fatalf("mismatching artifact was staged")
	}
}

func TestPublishRejectsSizeMismatch(t *testing.T) {
	local := t.TempDir()
	remote := t.TempDir()
	src, sha := makeArtifact(t, local, "model.gguf", 8<<20, 'm')
	short := shortRemote{LocalRemote: LocalRemote{Root: remote}}
	_, err := Publish(context.Background(), short, src, "model.gguf.partial", "model.gguf", sha)
	if err == nil || !strings.Contains(err.Error(), "remote size") {
		t.Fatalf("size mismatch not refused: %v", err)
	}
}

func TestPublishRefusesSmallArtifacts(t *testing.T) {
	local := t.TempDir()
	src, sha := makeArtifact(t, local, "tiny.gguf", 1024, 't')
	_, err := Publish(context.Background(), LocalRemote{Root: t.TempDir()}, src, "tiny.partial", "tiny.gguf", sha)
	if err == nil || !strings.Contains(err.Error(), "below the publish minimum") {
		t.Fatalf("small artifact accepted: %v", err)
	}
}

func TestPublishNeverOverwritesAConcurrentDestination(t *testing.T) {
	local := t.TempDir()
	remote := t.TempDir()
	r := LocalRemote{Root: remote}
	write(t, filepath.Join(remote, "model.gguf"), []byte("someone else's publish"))
	src, sha := makeArtifact(t, local, "model.gguf", 8<<20, 'm')
	_, err := Publish(context.Background(), r, src, "model.gguf.partial", "model.gguf", sha)
	if err == nil || !strings.Contains(err.Error(), "publish") {
		t.Fatalf("concurrent destination overwritten: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(remote, "model.gguf")); string(got) != "someone else's publish" {
		t.Fatalf("existing destination was clobbered")
	}
}

// corruptRange corrupts one ReadRange window after staging.
type corruptRange struct {
	LocalRemote
	off int64
}

func (c corruptRange) ReadRange(path string, off, n int64) ([]byte, error) {
	raw, err := c.LocalRemote.ReadRange(path, off, n)
	if err != nil {
		return nil, err
	}
	if off == c.off && len(raw) > 0 {
		raw[0] ^= 0xff
	}
	return raw, nil
}

// shortRemote lies about the staged size.
type shortRemote struct {
	LocalRemote
}

func (s shortRemote) Size(path string) (int64, error) {
	n, err := s.LocalRemote.Size(path)
	if err != nil {
		return 0, err
	}
	return n - 1, nil
}
