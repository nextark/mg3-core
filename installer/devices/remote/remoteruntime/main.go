// Command remote-runtime is the device-side controller binary of remote model
// pack (installed root-owned at <ROOT>/remote-runtime; the managed unit runs
// `remote-runtime serve` as the llama user). Two faces:
//
//	remote-runtime serve            — verify the profile's pinned binary and exec it
//	remote-runtime http METHOD PATH — one typed control request over the ssh
//	                              forced-command channel (the "HTTP-over-ssh"
//	                              half): the response is one HTTP/1.1 message
//	                              on stdout
//
// Exit codes mirror the forced command: 0 an answered 2xx request, 1 an
// answered non-2xx request, 64 a request outside the closed action set, 2 a
// usage error. Control actions require root (the forced command runs them
// through the device's exact sudoers allowlist).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam (wire grammar)
	"github.com/nextark/mg3-core/installer/devices/remote"
	"github.com/nextark/mg3-core/installer/devices/remote/device"
)

const (
	exitOK      = 0
	exitFailed  = 1
	exitRefused = 2
	exitAction  = 64
)

// defaultConfig encodes the deployed device's verified shape (2026-10-28);
// flags exist for the apply-time stock-binary pin and for tests, not for
// drift.
func defaultConfig() (device.Config, string) {
	const unit = "mg3-remote-model.service"
	cfg := device.Config{
		Unit:          unit,
		UnitPath:      "/etc/systemd/system/" + unit,
		Root:          "/usr/local/libexec/mg3-remote",
		SelectionPath: "/var/lib/mg3-remote/selected.json",
		KVDir:         "/run/mg3-remote-kv",
		Port:          9096,
		ReadyTimeout:  90 * time.Second,
		PollInterval:  time.Second,
	}
	return cfg, "/run/lock/mg3-remote-control.lock"
}

func build(cfg device.Config) *device.Controller {
	return &device.Controller{
		Cfg:   cfg,
		Sys:   device.RealSystem{},
		Meta:  device.RealMeta{Base: cfg.MetadataBase()},
		Proc:  device.RealProc{},
		Exec:  device.RealExec,
		Sleep: time.Sleep,
	}
}

func main() {
	cfg, lock := defaultConfig()
	var stockPath, stockSHA string
	flag.StringVar(&stockPath, "stock-binary", "", "apply-time pin: the stock model binary's path (with -stock-sha256)")
	flag.StringVar(&stockSHA, "stock-sha256", "", "apply-time pin: the stock model binary's whole-file sha256")
	flag.Parse()
	cfg.StockBinary = remote.Artifact{Path: stockPath, Sha256: stockSHA}
	args := flag.Args()
	if len(args) >= 1 && args[0] == "serve" {
		// The rendered unit's ExecStart is `serve` first with value-form
		// stock pins after (the render is authoritative); remote.ParseServeArgs
		// owns the dispatch gate and the trailing parse together. The
		// flags-before-subcommand form above is still accepted (its values
		// stand unless the rendered form overrides them). A refused argv is
		// a usage error: exit 2 with the usage line — the pre-fix
		// fall-through's exit semantics.
		stock, err := remote.ParseServeArgs(args)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(exitRefused)
		}
		if stock.Path != "" {
			cfg.StockBinary = stock
		}
		if err := cfg.Validate(); err != nil {
			fail(err)
		}
		if err := build(cfg).Serve(); err != nil {
			fail(err)
		}
		return
	}
	if len(args) >= 1 && args[0] == "install-unit" {
		if os.Geteuid() != 0 {
			fail(fmt.Errorf("install-unit requires root (the operator-run apply step)"))
		}
		if err := cfg.Validate(); err != nil {
			fail(err)
		}
		iu, err := remote.ParseInstallUnitArgs(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(exitAction)
		}
		raw, err := os.ReadFile(iu.File)
		if err != nil {
			fail(err)
		}
		ctrl := build(cfg)
		res, err := device.InstallUnit(context.Background(), device.UnitHost{Ctrl: ctrl}, cfg.Unit, device.InstallUnitOptions{
			TargetUnit: raw,
			ExpectSHA:  iu.ExpectSHA,
			WasActive:  iu.WasActive,
			BackupDir:  iu.BackupDir,
		})
		if err != nil {
			fail(err)
		}
		out, _ := json.Marshal(res)
		fmt.Println(string(out))
		return
	}
	if len(args) == 3 && args[0] == "http" {
		if os.Geteuid() != 0 {
			fail(fmt.Errorf("fixed lifecycle command requires root; serving requires the managed unit"))
		}
		if err := cfg.Validate(); err != nil {
			fail(err)
		}
		req, err := seam.ParseRequest(args[1], args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(exitAction)
		}
		code := exitFailed
		err = device.WithLock(lock, func() error {
			resp := build(cfg).Handle(context.Background(), req)
			if werr := resp.Encode(os.Stdout); werr != nil {
				return werr
			}
			if resp.Status >= 200 && resp.Status <= 299 {
				code = exitOK
			}
			return nil
		})
		if err != nil {
			fail(err)
		}
		os.Exit(code)
	}
	fmt.Fprintln(os.Stderr, "usage: remote-runtime serve | remote-runtime http METHOD PATH")
	os.Exit(exitRefused)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(exitFailed)
}
