package units

import (
	"fmt"
	"strconv"
	"strings"
)

// This is a deliberately strict TOML subset, written because the Go module's
// dependencies are frozen (ci/frozen_deps.txt) and site.toml is our own small
// manifest. Supported: comments, [table] and [[array-of-tables]] headers with
// dotted bare keys, and key = value with basic strings, literal strings,
// integers, booleans and single-line string arrays. Everything else — floats,
// datetimes, inline tables, multi-line strings, dotted assignment keys, mixed
// arrays — is rejected with the line named. Rejecting is the point: silently
// mis-reading a manifest is worse than refusing it (/opt/webservices/evidence/notes/failures.md #4).

type tomlKind int

const (
	tomlString tomlKind = iota
	tomlInt
	tomlBool
	tomlStringArray
)

type tomlValue struct {
	kind    tomlKind
	str     string
	num     int64
	boolean bool
	arr     []string
}

type tomlTable struct {
	name    string
	entries map[string]tomlValue
}

type tomlDoc struct {
	tables map[string]*tomlTable
	arrays map[string][]*tomlTable
}

func newTomlTable(name string) *tomlTable {
	return &tomlTable{name: name, entries: map[string]tomlValue{}}
}

func parseTOML(src []byte) (*tomlDoc, error) {
	doc := &tomlDoc{tables: map[string]*tomlTable{}, arrays: map[string][]*tomlTable{}}
	var current *tomlTable
	seenHeader := map[string]bool{}

	for i, raw := range strings.Split(string(src), "\n") {
		lineNo := i + 1
		line := strings.TrimSpace(stripTOMLComment(raw))
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "[["):
			if !strings.HasSuffix(line, "]]") {
				return nil, fmt.Errorf("line %d: unterminated array-of-tables header %q", lineNo, line)
			}
			name, err := parseTOMLHeaderName(strings.TrimSuffix(strings.TrimPrefix(line, "[["), "]]"), lineNo, line)
			if err != nil {
				return nil, err
			}
			t := newTomlTable(name)
			doc.arrays[name] = append(doc.arrays[name], t)
			current = t
		case strings.HasPrefix(line, "["):
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: unterminated table header %q", lineNo, line)
			}
			name, err := parseTOMLHeaderName(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"), lineNo, line)
			if err != nil {
				return nil, err
			}
			if seenHeader[name] {
				return nil, fmt.Errorf("line %d: duplicate table header [%s]", lineNo, name)
			}
			seenHeader[name] = true
			t := newTomlTable(name)
			doc.tables[name] = t
			current = t
		default:
			if current == nil {
				return nil, fmt.Errorf("line %d: key %q appears before any table header", lineNo, line)
			}
			key, val, err := parseTOMLKeyValue(line, lineNo)
			if err != nil {
				return nil, err
			}
			if _, dup := current.entries[key]; dup {
				return nil, fmt.Errorf("line %d: duplicate key %q in [%s]", lineNo, key, current.name)
			}
			current.entries[key] = val
		}
	}
	return doc, nil
}

// stripTOMLComment removes a trailing # comment that is outside any string.
func stripTOMLComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && !escaped {
				escaped = true
				continue
			}
			if c == quote && !escaped {
				quote = 0
			}
			escaped = false
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '#':
			return line[:i]
		}
	}
	return line
}

func parseTOMLHeaderName(raw string, lineNo int, line string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("line %d: empty table header %q", lineNo, line)
	}
	for _, part := range strings.Split(name, ".") {
		if !isBareTOMLKey(part) {
			return "", fmt.Errorf("line %d: header %q is not a dotted bare key", lineNo, name)
		}
	}
	return name, nil
}

func parseTOMLKeyValue(line string, lineNo int) (string, tomlValue, error) {
	eq := strings.IndexByte(line, '=')
	if eq < 0 {
		return "", tomlValue{}, fmt.Errorf("line %d: %q is not a key = value assignment", lineNo, line)
	}
	key := strings.TrimSpace(line[:eq])
	if key == "" || !isBareTOMLKey(key) {
		return "", tomlValue{}, fmt.Errorf("line %d: key %q is not a bare key (dotted assignment keys are not supported)", lineNo, key)
	}
	val, err := parseTOMLValue(strings.TrimSpace(line[eq+1:]), lineNo)
	if err != nil {
		return "", tomlValue{}, err
	}
	return key, val, nil
}

func isBareTOMLKey(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func parseTOMLValue(raw string, lineNo int) (tomlValue, error) {
	switch {
	case raw == "":
		return tomlValue{}, fmt.Errorf("line %d: empty value", lineNo)
	case raw == "true":
		return tomlValue{kind: tomlBool, boolean: true}, nil
	case raw == "false":
		return tomlValue{kind: tomlBool, boolean: false}, nil
	case raw[0] == '"':
		s, err := parseTOMLBasicString(raw, lineNo)
		if err != nil {
			return tomlValue{}, err
		}
		return tomlValue{kind: tomlString, str: s}, nil
	case raw[0] == '\'':
		s, err := parseTOMLLiteralString(raw, lineNo)
		if err != nil {
			return tomlValue{}, err
		}
		return tomlValue{kind: tomlString, str: s}, nil
	case raw[0] == '[':
		return parseTOMLStringArray(raw, lineNo)
	case raw[0] == '{':
		return tomlValue{}, fmt.Errorf("line %d: inline tables are not supported: %q", lineNo, raw)
	case strings.ContainsAny(raw, ".eE") && !strings.HasPrefix(raw, "0x"):
		return tomlValue{}, fmt.Errorf("line %d: floats and datetimes are not supported: %q", lineNo, raw)
	default:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return tomlValue{}, fmt.Errorf("line %d: unsupported value %q", lineNo, raw)
		}
		return tomlValue{kind: tomlInt, num: n}, nil
	}
}

func parseTOMLBasicString(raw string, lineNo int) (string, error) {
	if strings.HasPrefix(raw, `"""`) {
		return "", fmt.Errorf("line %d: multi-line strings are not supported", lineNo)
	}
	var b strings.Builder
	escaped := false
	closed := false
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if closed {
			return "", fmt.Errorf("line %d: trailing content after string: %q", lineNo, raw)
		}
		if escaped {
			switch c {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				return "", fmt.Errorf("line %d: unsupported escape \\%c in %q", lineNo, c, raw)
			}
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '"':
			closed = true
		default:
			b.WriteByte(c)
		}
	}
	if !closed {
		return "", fmt.Errorf("line %d: unterminated string %q", lineNo, raw)
	}
	return b.String(), nil
}

func parseTOMLLiteralString(raw string, lineNo int) (string, error) {
	if strings.HasPrefix(raw, `'''`) {
		return "", fmt.Errorf("line %d: multi-line strings are not supported", lineNo)
	}
	if len(raw) < 2 || raw[len(raw)-1] != '\'' {
		return "", fmt.Errorf("line %d: unterminated literal string %q", lineNo, raw)
	}
	inner := raw[1 : len(raw)-1]
	if strings.ContainsRune(inner, '\'') {
		return "", fmt.Errorf("line %d: unterminated literal string %q", lineNo, raw)
	}
	return inner, nil
}

func parseTOMLStringArray(raw string, lineNo int) (tomlValue, error) {
	if !strings.HasSuffix(raw, "]") {
		return tomlValue{}, fmt.Errorf("line %d: unterminated array %q", lineNo, raw)
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	out := tomlValue{kind: tomlStringArray}
	if inner == "" {
		return out, nil
	}
	for _, item := range strings.Split(inner, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return tomlValue{}, fmt.Errorf("line %d: empty array element in %q", lineNo, raw)
		}
		v, err := parseTOMLValue(item, lineNo)
		if err != nil {
			return tomlValue{}, err
		}
		if v.kind != tomlString {
			return tomlValue{}, fmt.Errorf("line %d: only string arrays are supported: %q", lineNo, raw)
		}
		out.arr = append(out.arr, v.str)
	}
	return out, nil
}
