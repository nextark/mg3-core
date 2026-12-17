// Command mg3-control is the control-plane entry point: it loads and validates
// the config registry (docs/contracts/config-registry.md) and reports a single
// readiness line, then binds the gateway HTTP door (INV-gateway-1: the single
// ingress for all LLM traffic) and the control-side D15 stream listener, and
// blocks on interrupt. A later packet owned the registry-only binary; this
// entry point stays thin — the queue, arbiter, gateway and stream listener are
// composed in wiring.go so main can never drift from the config contract.
// `--dry-run` is the stems' verify mode: the same composition is constructed
// and torn down with no OS socket (dryRunVerify), then the readiness summary
// is printed and the process exits 0.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/oomguard"
)

const (
	defaultConfigDir = "/opt/mg3/config"
	defaultStateDir  = "/var/lib/mg3"
	// bindAddr is the gateway HTTP door (INV-gateway-1). LLM traffic enters
	// only here; no backend or lease port is ever called directly.
	defaultBindAddr = "0.0.0.0:9090"
	// streamAddr is the control-side D15 stream listener (control listens;
	// execution connects).
	defaultStreamAddr = "127.0.0.1:9101"
)

func main() {
	// Memory ceiling + OOM ranking (operator rule 2026-10-30: the process
	// dies, not the machine). 3 GiB is >10x this service's working RSS; a
	// leak becomes its own named death under Restart=always.
	oomguard.Apply(3<<30, 600)

	configDir := flag.String("config-dir", defaultConfigDir,
		"directory holding models.json, cards.json and personas.json")
	stateDir := flag.String("state-dir", defaultStateDir,
		"directory for durable state (queue + generation stores)")
	bindAddr := flag.String("bind", defaultBindAddr,
		"gateway HTTP door address (all LLM traffic enters only this port)")
	streamAddr := flag.String("stream-addr", defaultStreamAddr,
		"control-side D15 stream listener address (control listens; execution connects)")
	dryRun := flag.Bool("dry-run", false,
		"verify readiness to boot: construct the whole composition from config/env, print the readiness summary and exit 0 — without binding any port or serving")
	lastGoodDir := flag.String("last-good-dir", "",
		"last-good config snapshots (INV-config-16): booted from when the live config fails to load; empty = <state-dir>/config-lastgood")
	pprofAddr := flag.String("pprof-addr", os.Getenv("MG3_PPROF_ADDR"),
		"loopback address for Go's net/http/pprof (CPU/goroutine profiles of the live process); empty = off. Env MG3_PPROF_ADDR is the unit's way to set it")
	stallExit := flag.Duration("stall-exit", 2*time.Minute,
		"exit (for systemd's restart) when the arbiter's lock cannot be taken for this long; every goroutine's stack goes to the journal first (2026-11-25: a 49-minute starvation behind a green /healthz). 0 = off")
	flag.Parse()

	if *lastGoodDir == "" {
		*lastGoodDir = filepath.Join(*stateDir, "config-lastgood")
	}

	// --dry-run is the pre-flight check of the LIVE files: it never falls back.
	if *dryRun {
		registry, err := config.Load(*configDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mg3-control: config load failed: %v\n", err)
			os.Exit(1)
		}
		dryRunVerify(registry, *configDir, *stateDir, *bindAddr, *streamAddr)
		return
	}

	// A broken live config must not take the control plane down (INV-config-16):
	// boot on the last set that worked and say loudly what is wrong.
	registry, source, err := config.LoadOrLastGood(*configDir, *lastGoodDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-control: config load failed: %v\n", err)
		os.Exit(1)
	}
	if source.LastGood() {
		bootConfigError = source.LiveErr.Error()
		fmt.Fprintf(os.Stderr, "mg3-control: CONFIG ERROR — running on last-good %s; live %s is NOT in effect until fixed and restarted: %v\n",
			source.Dir, *configDir, source.LiveErr)
	}

	// One-line readiness signal, the only stdout output this binary makes.
	fmt.Printf("ready personas=%d cards=%d models=%d band_wait=%s config_dir=%s state_dir=%s bind=%s stream=%s\n",
		registry.PersonaCount(), registry.CardCount(), registry.ModelCount(),
		bandWaitText(registry.BandWaits()), source.Dir, *stateDir, *bindAddr, *streamAddr)

	handler, stream, err := wireGateway(registry, *stateDir, *streamAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-control: gateway wire failed: %v\n", err)
		os.Exit(1)
	}
	// The live set composed: it is the new last-good (control is the one
	// writer; mg3-execution only reads it).
	if !source.LastGood() {
		if err := config.SaveLastGood(*configDir, *lastGoodDir); err != nil {
			fmt.Fprintf(os.Stderr, "mg3-control: last-good snapshot not saved (boot continues): %v\n", err)
		}
	}

	srv := &http.Server{Addr: *bindAddr, Handler: handler}

	// Live profiling door (2026-11-02: a 1.4-core burn in this process could
	// not be located from logs or socket state — the hot stack is the only
	// evidence that names a hot path). Loopback only, off unless asked for,
	// never on the gateway's own mux.
	if *pprofAddr != "" {
		if host, _, perr := net.SplitHostPort(*pprofAddr); perr != nil || !net.ParseIP(host).IsLoopback() {
			fmt.Fprintf(os.Stderr, "mg3-control: --pprof-addr %q must be a loopback host:port\n", *pprofAddr)
			os.Exit(1)
		}
		go func() {
			if err := http.ListenAndServe(*pprofAddr, nil); err != nil {
				fmt.Fprintf(os.Stderr, "mg3-control: pprof door failed: %v\n", err)
			}
		}()
	}

	// The stream listener owns its own listener; drive it on a background
	// goroutine. On shutdown both stop.
	go stream.Serve()

	if p, ok := handler.(interface{ Responsive() }); ok && *stallExit > 0 {
		go stallWatch(p.Responsive, *stallExit, exitWedged, nil)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
	}()

	select {
	case <-done():
		// Interrupt: end the in-flight chat waits in-band first (the runs
		// keep executing; their callers re-attach on retry — INV-gateway-8's
		// restart case), then shut down the HTTP door and the stream listener.
		if d, ok := handler.(interface{ Drain() }); ok {
			d.Drain()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		stream.Stop()
	case err := <-errCh:
		fmt.Fprintf(os.Stderr, "mg3-control: gateway serve failed: %v\n", err)
		stream.Stop()
		os.Exit(1)
	}
}

// dryRunVerify is `--dry-run` (the nine stems' verify mode — the CHANGELOG's
// boot-layer contract, matching flame-knowledge/flame-memory): construct the
// WHOLE production composition (registry, durable stores, arbiter, gateway,
// stream wiring) through the same code path as boot, print the readiness
// summary and exit 0 — without binding any port or serving anything. Config
// gaps fail named and non-zero exactly like boot. A dry-run against a host
// whose services already hold the ports succeeds: the stream listener's
// socket seam is the unbound stub and the gateway HTTP door is never bound.
func dryRunVerify(registry *config.Registry, configDir, stateDir, bindAddr, streamAddr string) {
	_, stream, err := wireGatewayListen(registry, stateDir, streamAddr, unboundListen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-control: gateway wire failed: %v\n", err)
		os.Exit(1)
	}
	stream.Stop()
	fmt.Printf("dry-run ok personas=%d cards=%d models=%d band_wait=%s config_dir=%s state_dir=%s bind=%s stream=%s\n",
		registry.PersonaCount(), registry.CardCount(), registry.ModelCount(),
		bandWaitText(registry.BandWaits()), configDir, stateDir, bindAddr, streamAddr)
}

// done returns a channel that closes on any interrupt signal.
func done() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	return ch
}

// bandWaitText renders the per-band wait windows for the readiness line
// (docs/QUEUE_PLAN.md A.5): `1:300,2:900,3:1800,4:3600,5:7200`. Band 0 (the
// P0 root lane, INV-queue-3 as amended 2026-12-14) is never rendered: P0 never
// ages and is never due, so its window is not a wait bound the readiness line
// names (w[0] is skipped; the table's display is bands 1..5).
func bandWaitText(w [6]int) string {
	parts := make([]string, 0, len(w)-1)
	for i := 1; i < len(w); i++ {
		parts = append(parts, fmt.Sprintf("%d:%d", i, w[i]))
	}
	return strings.Join(parts, ",")
}
