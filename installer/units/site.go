package units

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// Site is this host's declaration file (installer/site.toml): where runtime
// state lives and which external deps run beside the kernel. It declares; it
// never installs or extracts anything.
type Site struct {
	Root         string
	RunRoot      string
	RuntimeState map[string]RuntimeState // keyed by kind (data, state, work, ...)
	External     []External
}

// RuntimeState is one runtime-state kind. Intended is the carried target
// (/var/lib/mg3/<kind>, possibly overridden per kind); To is the operator's
// approved home, EMPTY (= unset, TOML-absent) until he approves it. Source is
// optional: a legacy tree the kind's state is still read from, absent once the
// state lives only at its target.
type RuntimeState struct {
	Source       string
	Intended     string
	DeclaredSize string
	Owner        string
	To           string
}

// External is one declared-but-not-owned dependency: recorded, health-probed,
// never written. Paths (when present) name directories that belong to the
// dependency — they are never runtime state we own.
type External struct {
	Name        string
	Owned       bool
	Units       string
	HealthProbe string
	Paths       []string
	Retention   string
	Note        string
}

// LoadSite reads and decodes site.toml through the strict TOML subset.
// Parse problems, unknown tables, unknown keys and wrong-typed keys are gaps
// naming the file and the exact problem — never a silent default.
func LoadSite(path string) (*Site, []Gap) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, []Gap{{File: path, Gap: err.Error()}}
	}
	return ParseSite(data, path)
}

// ParseSite decodes site.toml bytes (the compiled-in copy goes through here
// too, so there is exactly one site decoder however the bytes arrived).
func ParseSite(data []byte, path string) (*Site, []Gap) {
	doc, err := parseTOML(data)
	if err != nil {
		return nil, []Gap{{File: path, Gap: err.Error()}}
	}

	s := &Site{RuntimeState: map[string]RuntimeState{}}
	var gaps []Gap
	fail := func(format string, args ...any) {
		gaps = append(gaps, Gap{File: path, Gap: fmt.Sprintf(format, args...)})
	}

	for key, tables := range doc.arrays {
		if key != "external" {
			for _, at := range tables {
				fail("table [[%s]] is not a supported site declaration", at.name)
			}
		}
	}

	names := make([]string, 0, len(doc.tables))
	for name := range doc.tables {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		t := doc.tables[name]
		d := &tableDecoder{table: t, path: path, gaps: &gaps}
		switch {
		case name == "site":
			s.Root = d.takeString("root")
			s.RunRoot = d.takeString("run_root")
			d.finish()
		case strings.HasPrefix(name, "runtime_state."):
			kind := strings.TrimPrefix(name, "runtime_state.")
			if kind == "" || strings.Contains(kind, ".") {
				fail("table [%s] is not a runtime_state.<kind> declaration", name)
				continue
			}
			var rs RuntimeState
			rs.Source = d.takeOptionalString("source")
			rs.Intended = d.takeString("intended")
			rs.DeclaredSize = d.takeString("declared_size")
			rs.Owner = d.takeString("owner")
			rs.To = d.takeOptionalString("to")
			d.finish()
			s.RuntimeState[kind] = rs
		default:
			fail("unknown table [%s]", name)
		}
	}

	for _, at := range doc.arrays["external"] {
		d := &tableDecoder{table: at, path: path, gaps: &gaps}
		var e External
		e.Name = d.takeString("name")
		e.Units = d.takeString("units")
		e.HealthProbe = d.takeString("health_probe")
		e.Retention = d.takeOptionalString("retention")
		e.Note = d.takeOptionalString("note")
		e.Owned = d.takeBool("owned")
		e.Paths = d.takeStringArray("paths")
		d.finish()
		s.External = append(s.External, e)
	}
	return s, gaps
}

// tableDecoder decodes one TOML table against the site schema. Every key is
// either consumed or reported; a key the schema does not know is a gap, and a
// key carrying the wrong type is a gap (/opt/webservices/evidence/notes/failures.md #3: existence is not
// correctness).
type tableDecoder struct {
	table *tomlTable
	path  string
	gaps  *[]Gap
	used  map[string]bool
}

func (d *tableDecoder) takeString(key string) string {
	v, ok := d.lookup(key)
	if !ok {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] is missing key %q", d.table.name, key)})
		return ""
	}
	if v.kind != tomlString {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] key %q must be a string", d.table.name, key)})
		return ""
	}
	return v.str
}

func (d *tableDecoder) takeOptionalString(key string) string {
	v, ok := d.lookup(key)
	if !ok {
		return ""
	}
	if v.kind != tomlString {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] key %q must be a string", d.table.name, key)})
		return ""
	}
	return v.str
}

func (d *tableDecoder) takeBool(key string) bool {
	v, ok := d.lookup(key)
	if !ok {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] is missing key %q", d.table.name, key)})
		return false
	}
	if v.kind != tomlBool {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] key %q must be a boolean", d.table.name, key)})
		return false
	}
	return v.boolean
}

// takeInt decodes an integer key with the same gap discipline as takeString:
// a missing key or a wrong-typed key is a gap naming the exact problem.
func (d *tableDecoder) takeInt(key string) int {
	v, ok := d.lookup(key)
	if !ok {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] is missing key %q", d.table.name, key)})
		return 0
	}
	if v.kind != tomlInt {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] key %q must be an integer", d.table.name, key)})
		return 0
	}
	return int(v.num)
}

func (d *tableDecoder) takeStringArray(key string) []string {
	v, ok := d.lookup(key)
	if !ok {
		return nil
	}
	if v.kind != tomlStringArray {
		*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] key %q must be a string array", d.table.name, key)})
		return nil
	}
	return append([]string(nil), v.arr...)
}

func (d *tableDecoder) lookup(key string) (tomlValue, bool) {
	if d.used == nil {
		d.used = map[string]bool{}
	}
	d.used[key] = true
	v, ok := d.table.entries[key]
	return v, ok
}

// finish reports every key the schema does not know. An unrecognised key is a
// typo or drift and must fail loudly rather than be ignored.
func (d *tableDecoder) finish() {
	for _, k := range sortedEntryKeys(d.table) {
		if !d.used[k] {
			*d.gaps = append(*d.gaps, Gap{File: d.path, Gap: fmt.Sprintf("[%s] has unknown key %q", d.table.name, k)})
		}
	}
}

func sortedEntryKeys(t *tomlTable) []string {
	out := make([]string, 0, len(t.entries))
	for k := range t.entries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
