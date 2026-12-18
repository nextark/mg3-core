package motdmon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFetchAbsentFileIsEmptyNotError(t *testing.T) {
	dir := t.TempDir()
	r := &Reader{Path: filepath.Join(dir, "nope.json"), Now: func() time.Time { return time.Unix(100, 0) }}
	s, err := r.Fetch()
	if err != nil {
		t.Fatalf("absent MOTD file must not error: %v", err)
	}
	if s.Text != "" || s.By != "" {
		t.Fatalf("absent file must read empty: %+v", s)
	}
	if s.At.Unix() != 100 {
		t.Fatalf("sample time not stamped: %v", s.At)
	}
}

func TestFetchReadsWhatRootWrote(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "motd.json")
	if err := WriteMOTD(p, &Snapshot{Text: " THE TORCH STAYS ", By: "root"}); err != nil {
		t.Fatal(err)
	}
	r := &Reader{Path: p}
	s, err := r.Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if s.Text != "THE TORCH STAYS" {
		t.Fatalf("text not read/trimmed: %q", s.Text)
	}
	if s.By != "root" {
		t.Fatalf("writer not read: %q", s.By)
	}
}

func TestFetchDefaultsBy(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "motd.json")
	if err := os.WriteFile(p, []byte(`{"version":1,"text":"night watch"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := (&Reader{Path: p}).Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if s.By != "root" {
		t.Fatalf("empty by must default to root: %q", s.By)
	}
}

func TestFetchProtocolErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ name, body string }{
		{"not json", "{ broken"},
		{"wrong version", `{"version":2,"text":"x"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(dir, c.name+".json")
			if err := os.WriteFile(p, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := (&Reader{Path: p}).Fetch()
			var e *Error
			if !asError(err, &e) || e.Kind != KindProtocol {
				t.Fatalf("want protocol error, got %v", err)
			}
		})
	}
}

func TestFetchTruncatesLongLine(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "motd.json")
	long := strings.Repeat("x", maxTextRunes+50)
	if err := WriteMOTD(p, &Snapshot{Text: long, By: "root"}); err != nil {
		t.Fatal(err)
	}
	s, err := (&Reader{Path: p}).Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(s.Text)) != maxTextRunes {
		t.Fatalf("long line not truncated: %d runes", len([]rune(s.Text)))
	}
}

func TestFetchTooLarge(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "motd.json")
	big := make([]byte, MaxMOTDBytes+1)
	for i := range big {
		big[i] = ' '
	}
	if err := os.WriteFile(p, big, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (&Reader{Path: p}).Fetch()
	var e *Error
	if !asError(err, &e) || e.Kind != KindTooLarge {
		t.Fatalf("want too_large error, got %v", err)
	}
}

func TestWriteMOTDAtomAndReadable(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "motd.json")
	if err := WriteMOTD(p, &Snapshot{Text: "hello", By: "root"}); err != nil {
		t.Fatal(err)
	}
	// The temp file must be gone and the final file in place.
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("handoff dir must hold only the file: %d entries", len(entries))
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("file mode %o, want 640", fi.Mode().Perm())
	}
}

func asError(err error, target **Error) bool {
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}
