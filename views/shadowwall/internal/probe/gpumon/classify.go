package gpumon

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Classifier maps a PID to a human occupant label through /proc/<pid>/cmdline
// (model name for LLM runtimes, service/script name otherwise). The label is
// never a raw PID; unreadable PIDs fall back to "UNKNOWN".
type Classifier struct {
	// ProcRoot is injectable so tests never read live /proc. Default "/proc".
	ProcRoot string
}

// NewClassifier returns a live /proc-backed classifier.
func NewClassifier() *Classifier { return &Classifier{ProcRoot: "/proc"} }

// Label resolves one PID to its display label. It never returns the PID
// itself; empty/unreadable cmdlines yield "UNKNOWN".
func (c *Classifier) Label(pid int) string {
	if pid <= 0 {
		return "UNKNOWN"
	}
	root := c.ProcRoot
	if root == "" {
		root = "/proc"
	}
	raw, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "UNKNOWN"
	}
	argv := splitNUL(raw)
	if len(argv) == 0 {
		return "UNKNOWN"
	}
	if label := modelLabelFromArgv(argv); label != "" {
		return label
	}
	return serviceLabelFromArgv(argv)
}

func splitNUL(raw []byte) []string {
	parts := strings.Split(string(raw), "\x00")
	out := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var modelFlags = []string{"--model", "-m", "--model-path"}

// modelLabelFromArgv finds --model/-m/--model-path (space or "=" form) and
// turns the model path into a short family label, e.g.
// /models/demo-model-9b-q6.gguf -> DEMO9B.
func modelLabelFromArgv(argv []string) string {
	for i, arg := range argv {
		for _, flag := range modelFlags {
			if arg == flag && i+1 < len(argv) {
				if label := ggufModelLabel(argv[i+1]); label != "" {
					return label
				}
			}
			if rest, ok := strings.CutPrefix(arg, flag+"="); ok {
				if label := ggufModelLabel(rest); label != "" {
					return label
				}
			}
		}
	}
	return ""
}

var genericExes = map[string]bool{
	"python": true, "python3": true, "bash": true, "sh": true, "zsh": true,
	"node": true, "env": true,
}

// genericScripts are entrypoint names that carry no identity of their own.
var genericScripts = map[string]bool{
	"main": true, "app": true, "run": true, "server": true, "cli": true,
	"start": true, "init": true, "__main__": true, "__init__": true,
}

// pathNoise are directory components that never identify a service.
var pathNoise = map[string]bool{
	"bin": true, "sbin": true, "lib": true, "lib64": true, "libexec": true,
	"local": true, "share": true, "src": true, "site-packages": true,
	"dist-packages": true, ".venv": true, "venv": true, "env": true,
	"opt": true, "usr": true, "home": true, "root": true, "srv": true,
	"tmp": true, "var": true, "etc": true, "run": true, "mnt": true,
	"workspace": true,
}

var scriptExtRe = regexp.MustCompile(`\.(py|sh|bin|js)$`)

var labelSafe = regexp.MustCompile(`[^A-Za-z0-9._+-]+`)

// serviceLabelFromArgv names the process after its script/service when the
// executable is a generic interpreter, else after the executable itself.
// When the script is itself a generic entrypoint (main.py, app.py, ...) the
// label comes from the nearest meaningful directory of the interpreter path
// (…/render-svc/.venv/bin/python -> RENDER-SVC), i.e. the service identity that is
// actually present in argv. Labels are uppercased; unusable input falls back to
// "UNKNOWN" — never a raw PID. Width is the pane's: it fits a label to its row.
func serviceLabelFromArgv(argv []string) string {
	exe := filepath.Base(argv[0])
	if genericExes[exe] && len(argv) > 1 {
		script := filepath.Base(argv[1])
		stem := scriptExtRe.ReplaceAllString(script, "")
		if genericScripts[stem] || genericScripts[script] {
			if label := dirLabel(argv[0]); label != "" {
				return label
			}
		}
		exe = script
	}
	exe = scriptExtRe.ReplaceAllString(exe, "")
	return finalizeLabel(exe)
}

// dirLabel walks the interpreter path upward for the nearest meaningful
// component, e.g. /opt/render/runtime/.venv/bin/python -> RENDER-SVC.
func dirLabel(exePath string) string {
	parts := strings.FieldsFunc(filepath.Clean(exePath), func(r rune) bool { return r == '/' })
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if part == "" || pathNoise[part] {
			continue
		}
		if lower := strings.ToLower(part); lower == "python" || strings.HasPrefix(lower, "python") ||
			lower == "node" || strings.HasPrefix(lower, "node") {
			continue
		}
		if label := finalizeLabel(part); label != "UNKNOWN" {
			return label
		}
	}
	return ""
}

// finalizeLabel sanitizes and uppercases a raw label candidate.
func finalizeLabel(raw string) string {
	exe := labelSafe.ReplaceAllString(raw, "")
	exe = strings.ToUpper(exe)
	if exe == "" {
		return "UNKNOWN"
	}
	return exe
}

var (
	stemExtRe   = regexp.MustCompile(`(?i)\.gguf$`)
	tokenSplit  = regexp.MustCompile(`[^A-Za-z0-9.]+`)
	versionRe   = regexp.MustCompile(`^[vV][0-9]+(\.[0-9]+)*$`)
	sizeRe      = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[bB]$`)
	familyRe    = regexp.MustCompile(`^[A-Za-z]+[0-9]`)
	notFamilyRe = regexp.MustCompile(`^[Qq][0-9]`)
)

// ggufModelLabel mirrors the old wall's model shortener: a standalone release
// token belongs to the preceding family (demo-model-9b ->
// DEMO9B); otherwise the first family-shaped token wins, else the first token.
func ggufModelLabel(path string) string {
	stem := stemExtRe.ReplaceAllString(filepath.Base(strings.TrimSpace(path)), "")
	tokens := tokenSplit.Split(stem, -1)
	nonEmpty := tokens[:0:0]
	for _, t := range tokens {
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	tokens = nonEmpty
	if len(tokens) == 0 {
		return ""
	}
	for i := 1; i < len(tokens); i++ {
		if versionRe.MatchString(tokens[i]) && isAlpha(tokens[i-1]) {
			size := ""
			for _, later := range tokens[i+1:] {
				if sizeRe.MatchString(later) {
					size = later
					break
				}
			}
			return strings.ToUpper(tokens[i-1] + size)
		}
	}
	family := tokens[0]
	for _, t := range tokens {
		if familyRe.MatchString(t) && !notFamilyRe.MatchString(t) {
			family = t
			break
		}
	}
	return strings.ToUpper(strings.ReplaceAll(family, ".", ""))
}

func isAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < 'a' || s[i] > 'z') && (s[i] < 'A' || s[i] > 'Z') {
			return false
		}
	}
	return true
}
