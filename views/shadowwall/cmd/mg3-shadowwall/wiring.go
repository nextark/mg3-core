package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

func makeBackend(name string) (render.Backend, error) {
	switch name {
	case "gpu":
		return render.NewGPUBackend(), nil
	case "software":
		return render.NewSoftwareBackend(), nil
	case "memory":
		return render.NewMemoryBackend(), nil
	}
	return nil, fmt.Errorf("unknown backend %q (want gpu, software or memory)", name)
}

// parseShots parses "3,5,8" into ascending elapsed seconds.
func parseShots(spec string) []float64 {
	var out []float64
	start := 0
	for i := 0; i <= len(spec); i++ {
		if i == len(spec) || spec[i] == ',' {
			part := spec[start:i]
			start = i + 1
			if part == "" {
				continue
			}
			v, err := strconv.ParseFloat(part, 64)
			if err != nil || v < 0 {
				continue
			}
			out = append(out, v)
		}
	}
	sort.Float64s(out)
	return out
}

func dumpPNG(backend render.Backend, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	switch b := backend.(type) {
	case *render.MemoryBackend:
		return b.WritePNG(f)
	case *render.SoftwareBackend:
		return b.WritePNG(f)
	case *render.GPUBackend:
		return b.WritePNG(f)
	default:
		return fmt.Errorf("backend %T does not support PNG dumps", backend)
	}
}

// ---- font discovery: system TTFs, never vendored (M2.1) ----

// Role fallbacks. Config theme.fonts may swap the family per role, as a file name
// with an optional variable-font instance ("AdwaitaSans-Regular.ttf#Black").
var (
	fontDisplay = []string{"NotoSans-Black.ttf", "NotoSans-Bold.ttf", "LiberationSans-Bold.ttf", "LiberationSans-Regular.ttf"}
	fontSans    = []string{"LiberationSans-Regular.ttf", "FiraSans-Book.ttf", "DejaVuSans.ttf"}
	fontMono    = []string{"FiraCode-Regular.ttf", "LiberationMono-Regular.ttf", "DejaVuSansMono.ttf"}
	fontValue   = []string{"FiraCode-Bold.ttf", "LiberationMono-Bold.ttf", "FiraCode-Regular.ttf"}
)

// loadFonts resolves the theme's font roles: display (heroes + display
// messages), label (letterspaced sans) and data (mono).
func loadFonts(cfg config.Config) (sans, mono, display, value *render.Font, err error) {
	ts := cfg.Theme.TypeScale
	// Hero-fit ladder: stepped faces between hero and strip so a state word can
	// shrink to fit its slot without collapsing to a fraction of its impact.
	sizes := []int{ts.Hero, ts.Hero * 5 / 6, ts.Hero * 3 / 4, ts.Hero * 2 / 3, ts.Hero * 7 / 12,
		ts.Hero / 2, ts.Hero * 5 / 12, ts.Hero / 3, ts.Strip, ts.Value, ts.Title, ts.Detail, ts.Micro}
	role := func(name string, fallback []string) (*render.Font, error) {
		spec, err := resolveFont(cfg.Theme.Fonts[name], fallback)
		if err != nil {
			return nil, err
		}
		return render.LoadFont(spec, sizes)
	}
	if sans, err = role("label", fontSans); err != nil {
		return nil, nil, nil, nil, err
	}
	if mono, err = role("data", fontMono); err != nil {
		return nil, nil, nil, nil, err
	}
	if display, err = role("display", fontDisplay); err != nil {
		return nil, nil, nil, nil, err
	}
	// Value face: bold mono, loaded at stepped sizes so long values step
	// down while short ones grow to fill their section.
	vsizes := []int{ts.Value}
	for _, step := range []int{ts.Value - 12, ts.Value - 24, ts.Value - 36} {
		if step > ts.Detail {
			vsizes = append(vsizes, step)
		}
	}
	vspec, err := resolveFont(cfg.Theme.Fonts["value"], fontValue)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if value, err = render.LoadFont(vspec, vsizes); err != nil {
		return nil, nil, nil, nil, err
	}
	return sans, mono, display, value, nil
}

// resolveFont finds a role's configured font, else its first fallback. Any
// "#Instance" suffix rides through to the loader.
func resolveFont(configured string, fallback []string) (string, error) {
	if configured == "" {
		return findFont(fallback)
	}
	file, instance, named := strings.Cut(configured, "#")
	path, err := findFont([]string{file})
	if err != nil {
		return "", err
	}
	if named {
		return path + "#" + instance, nil
	}
	return path, nil
}

// findFont walks the system font tree for the first preferred file name.
// Fonts are runtime-loaded system assets; no font files live in the repo.
func findFont(prefs []string) (string, error) {
	root := "/usr/share/fonts"
	found := map[string]string{}
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		for _, want := range prefs {
			if info.Name() == want {
				found[want] = p
			}
		}
		return nil
	})
	for _, want := range prefs {
		if p, ok := found[want]; ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("no font found under %s among %v", root, prefs)
}
