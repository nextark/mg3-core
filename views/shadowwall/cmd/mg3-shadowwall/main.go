// mg3-shadowwall is the glance wall (views/shadowwall/PLAN.md): probes
// publish into the state store, a frame-paced render loop composites
// auto-cycled pages plus persistent chrome on the console through one of
// the render backends. Display-only: it never listens on anything.
//
// Wiring only — everything real lives in internal/{config,probe,state,render}.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"sync"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// defaultConfigDir is the package's own config dir (never the repo-root
// config/ — that is mg3 core's).
const defaultConfigDir = "views/shadowwall/config"

func main() {
	var (
		configDir   = flag.String("config", defaultConfigDir, "config directory (theme.json + layout.json)")
		backend     = flag.String("backend", "gpu", "render backend: gpu | software | memory")
		frames      = flag.Int("frames", 0, "stop after N frames (0 = run until SIGTERM)")
		pngPath     = flag.String("png", "", "dump the final frame to this PNG (memory/software backends)")
		drmCard     = flag.String("drm-card", "", "GPU backend: DRM card path (default: the card-a card)")
		fbDev       = flag.String("fb-dev", "", "software backend: framebuffer device (default /dev/fb0)")
		mock        = flag.Bool("mock", false, "demo feeder: synthetic data for every schema domain (clearly demo)")
		mockVariant = flag.String("mock-variant", "healthy", "mock demo variant: healthy | stale | alert | offline")
		shotSecs    = flag.String("shot-seconds", "", "comma-separated elapsed seconds to dump PNGs at (any backend)")
		shotPrefix  = flag.String("shot-prefix", "", "path prefix for shot PNGs (prefix_<secs>.png)")
		analyze     = flag.Bool("analyze", false, "render every page from mock data and print the composition census, then exit")
		nightAt     = flag.Float64("night", -1, "review override: the night light's strength 0..1 regardless of the schedule (-1: the schedule)")
		homeVT      = flag.String("vt", "tty1", "the virtual terminal the wall owns: switching away (Ctrl+Alt+Fn) releases the display, switching back takes it again; empty = never release")
		probeOnce   = flag.Bool("probe-once", false, "run every live collector once, print what each domain read, exit non-zero if any failed")
	)
	flag.Parse()
	log.SetPrefix("shadowwall: ")
	log.SetFlags(log.Ltime)

	if *analyze {
		if err := runAnalysis(*configDir); err != nil {
			log.Printf("fatal: %v", err)
			os.Exit(1)
		}
		return
	}

	if *probeOnce {
		if err := runProbeOnce(os.Stdout); err != nil {
			log.Printf("fatal: %v", err)
			os.Exit(1)
		}
		return
	}

	if err := run(*configDir, *backend, *frames, *pngPath, *drmCard, *fbDev, *mock, *mockVariant,
		*shotSecs, *shotPrefix, *nightAt, *homeVT); err != nil {
		log.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run(configDir, backendName string, maxFrames int, pngPath, drmCard, fbDev string,
	mock bool, mockVariant, shotSecs, shotPrefix string, nightAt float64, homeVT string) error {
	// EGL/GL contexts are current per OS thread and Go goroutines migrate
	// between threads: pin this goroutine for the whole run or eglMakeCurrent
	// fails with EGL_BAD_ACCESS on the next frame.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mgr, err := config.NewManager(configDir)
	if err != nil {
		return fmt.Errorf("config %s: %w", configDir, err)
	}
	cfg, gen := mgr.Current()

	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		return err
	}

	backend, err := makeBackend(backendName)
	if err != nil {
		return err
	}
	bcfg := render.BackendConfig{
		Width:     cfg.Layout.CanvasW,
		Height:    cfg.Layout.CanvasH,
		TargetFPS: render.TargetFPSHigh,
		DRMCard:   drmCard,
		FBDev:     fbDev,
		Logf:      log.Printf,
	}
	if err := backend.Init(bcfg); err != nil {
		return fmt.Errorf("backend %s: %w", backendName, err)
	}
	defer func() {
		if err := backend.Shutdown(); err != nil {
			log.Printf("shutdown: %v", err)
		}
		log.Printf("console released")
	}()

	// The store's clock is injectable: the mock stale variant skews it so
	// demo data reads aged without waiting real minutes.
	var skew atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(skew.Load()) * time.Second) }
	store := state.NewStore(now)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var collectWG *sync.WaitGroup
	if mock {
		startMock(ctx, store, mockConfig{variant: mockVariant, skew: &skew})
		log.Printf("mock feeder: variant=%s (DEMO DATA)", mockVariant)
	} else {
		tasks := liveTasks(store, OpenSeen(seenPath))
		collectWG = startCollectors(ctx, store, tasks)
		log.Printf("live collectors running (%d)", len(tasks))
	}

	backendLabel := map[string]string{"gpu": "GPU", "software": "SOFTWARE", "memory": "MEMORY"}[backendName]
	scene, err := buildScene(cfg, sans, mono, display, value, backendLabel, mock)
	if err != nil {
		return err
	}
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(sigCh)

	start := time.Now()
	prev := start
	done := 0
	shots := parseShots(shotSecs)
	if shotPrefix == "" {
		shots = nil
	}
	// VT follow (vt.go): only a backend that owns the console follows it.
	var vtCh <-chan string
	if backendName != "memory" && homeVT != "" {
		vtCh = watchVT()
	}
	shown := true
	for running := true; running; {
		var sig os.Signal
		vt, vtOK, gotVT := "", false, false
		if shown {
			select {
			case sig = <-sigCh:
			case vt, vtOK = <-vtCh:
				gotVT = true
			default:
			}
		} else { // released: nothing to draw, wait for the VT or a signal
			select {
			case sig = <-sigCh:
			case vt, vtOK = <-vtCh:
				gotVT = true
			}
		}
		if gotVT {
			if !vtOK {
				vtCh = nil // watcher gone (logged): keep or take back the display
				vt = homeVT
			}
			switch {
			case vt != homeVT && shown:
				if err := backend.Shutdown(); err != nil {
					log.Printf("vt %s active: release: %v", vt, err)
				}
				shown = false
				log.Printf("vt %s active: display released (wall owns %s)", vt, homeVT)
			case vt == homeVT && !shown:
				if err := backend.Init(bcfg); err != nil {
					return fmt.Errorf("vt %s back: backend %s: %w", vt, backendName, err)
				}
				// The scene's GL-side caches died with the old context.
				if sc, err := buildScene(cfg, sans, mono, display, value, backendLabel, mock); err == nil {
					scene = sc
				} else {
					return fmt.Errorf("vt %s back: layout: %w", vt, err)
				}
				shown = true
				prev = time.Now()
				log.Printf("vt %s active: display taken back", vt)
			}
			continue
		}
		if sig != nil {
			if sig == syscall.SIGHUP {
				if err := mgr.Reload(); err != nil {
					log.Printf("SIGHUP: config reload failed: %v (keeping running config)", err)
				} else {
					log.Printf("SIGHUP: config reloaded")
				}
				continue
			}
			if sig == syscall.SIGUSR1 {
				// A live shot: the frame as presented, from whatever backend runs, into
				// the config directory's shots folder — the wall as the room sees it.
				p := filepath.Join(configDir, "shots", time.Now().Format("150405.000")+".png")
				if err := dumpPNG(backend, p); err != nil {
					log.Printf("SIGUSR1: shot: %v", err)
				} else {
					log.Printf("SIGUSR1: shot dumped: %s", p)
				}
				continue
			}
			log.Printf("signal %v: clean shutdown", sig)
			running = false
			continue
		}

		nowT := time.Now()
		dt := nowT.Sub(prev).Seconds()
		prev = nowT
		if dt > 0.25 {
			dt = 0.25 // stalled frames never jump the tweens
		}

		newCfg, newGen := mgr.Current()
		if newGen != gen {
			gen = newGen
			cfg = newCfg
			if f, m, d, v, err := loadFonts(cfg); err == nil {
				sans, mono, display, value = f, m, d, v
			} else {
				log.Printf("reload: fonts: %v (keeping old type scale)", err)
			}
			if sc, err := buildScene(cfg, sans, mono, display, value, backendLabel, mock); err == nil {
				scene = sc
			} else {
				log.Printf("reload: layout: %v (keeping running scene)", err)
			}
		}

		view := store.View()

		scene.Advance(dt)
		if scene.atmo != nil {
			scene.atmo.Update(dt)
		}
		render.Flame().Update(dt) // shared flame-moment clock
		for _, p := range scene.all {
			p.Update(dt, view)
		}
		if err := backend.BeginFrame(); err != nil {
			return fmt.Errorf("begin frame %d: %w", done, err)
		}
		c := backend.Canvas()
		c.Clear(cfg.Theme.Background)
		// The night light follows the wall clock on the live wall; a review run holds
		// what the flag says, and a mock run shows the palette by day.
		switch {
		case nightAt >= 0:
			scene.night = min(1, nightAt)
		case mock:
			scene.night = 0
		default:
			scene.night = cfg.Theme.Night.Strength(nowT)
		}
		scene.draw(c, cfg.Layout)
		if err := backend.Present(); err != nil {
			return fmt.Errorf("present frame %d: %w", done, err)
		}
		done++
		// Timed PNG shots (evidence frames at controlled timestamps).
		for len(shots) > 0 && time.Since(start).Seconds() >= shots[0] {
			p := fmt.Sprintf("%s_%04.1fs.png", shotPrefix, shots[0])
			if err := dumpPNG(backend, p); err != nil {
				log.Printf("shot: %v", err)
			} else {
				log.Printf("shot dumped: %s", p)
			}
			shots = shots[1:]
		}
		if maxFrames > 0 && done >= maxFrames {
			break
		}
	}
	// Clean goroutine shutdown with the render teardown: stop publishing,
	// drain the collector loops (bounded wait), then release the console.
	cancel()
	if collectWG != nil {
		waitCollectors(collectWG)
	}

	elapsed := time.Since(start)
	fps := 0.0
	if elapsed > 0 {
		fps = float64(done) / elapsed.Seconds()
	}
	log.Printf("frames=%d elapsed=%.2fs fps=%.2f", done, elapsed.Seconds(), fps)

	if pngPath != "" {
		if err := dumpPNG(backend, pngPath); err != nil {
			return err
		}
		log.Printf("png dumped: %s", pngPath)
	}
	return nil
}

// waitCollectors drains the collector goroutines with a bounded wait so a
// hung source can never wedge shutdown.
func waitCollectors(wg *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		log.Printf("collectors: shutdown wait timed out (5s) — exiting anyway")
	}
}
