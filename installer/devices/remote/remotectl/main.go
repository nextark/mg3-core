// Command remotectl is the host-side device-control helper for the remote model pack,
// in mgctl's discipline: a fixed permissioned verb set (status|lifecycle|
// start|stop|select|render-provisioning|apply-prep), strict typed responses,
// no password
// prompt ever, and refusals exit 2 before any command runs. The device verbs
// speak the typed HTTP-over-ssh protocol through the device's forced command —
// it is not a shell and cannot run anything else on the device.
// render-provisioning and apply-prep are print-only local verbs: they render
// the provisioning payload/device unit and the operator-run root script to
// stdout from a JSON spec file and never open the control channel.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam (typed client)
	"github.com/nextark/mg3-core/installer/devices/remote"
)

const (
	exitOK      = 0
	exitFailed  = 1
	exitRefused = 2
)

func main() {
	var cfg remote.SSHConfig
	flag.StringVar(&cfg.SSHPath, "ssh", "/usr/bin/ssh", "ssh binary")
	flag.IntVar(&cfg.Port, "port", remote.DeployedControlPort, "device control port")
	flag.StringVar(&cfg.User, "user", "mg3-remote-control", "device control account")
	flag.StringVar(&cfg.Host, "host", "", "device address (required)")
	flag.StringVar(&cfg.KeyPath, "identity", "", "dedicated identity file (required)")
	flag.StringVar(&cfg.KnownHosts, "known-hosts", "", "pinned known_hosts file (required)")
	flag.Parse()
	args := flag.Args()
	// render-provisioning and apply-prep are print-only and local; every
	// other verb speaks to the device and needs its control endpoint.
	if deviceVerb(args) && (cfg.Host == "" || cfg.KeyPath == "" || cfg.KnownHosts == "") {
		refuse("host, identity and known-hosts are required")
	}
	os.Exit(run(seam.Client{Ch: cfg}, args, os.Stdout, os.Stderr))
}

// deviceVerb reports whether the verb set speaks to the device (and therefore
// needs the control-endpoint flags).
func deviceVerb(args []string) bool {
	if len(args) == 0 {
		return true
	}
	return args[0] != "render-provisioning" && args[0] != "apply-prep"
}

func run(client seam.Client, args []string, out, errw io.Writer) int {
	if len(args) == 0 {
		return refuseUsage(errw, "want a verb: status|lifecycle|start|stop|select|render-provisioning|apply-prep")
	}
	ctx := context.Background()
	var (
		body any
		err  error
	)
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return refuseUsage(errw, "status takes no argument")
		}
		body, err = client.Status(ctx)
	case "lifecycle":
		if len(args) != 1 {
			return refuseUsage(errw, "lifecycle takes no argument")
		}
		body, err = client.Lifecycle(ctx)
	case "start":
		if len(args) != 1 {
			return refuseUsage(errw, "start takes no argument")
		}
		body, err = client.Start(ctx)
	case "stop":
		if len(args) != 1 {
			return refuseUsage(errw, "stop takes no argument")
		}
		body, err = client.Stop(ctx)
	case "select":
		if len(args) != 2 {
			return refuseUsage(errw, "select takes exactly one profile name")
		}
		if !remote.ProfileNameRE.MatchString(args[1]) {
			return refuseUsage(errw, "profile name %q is outside the registered identity shape", args[1])
		}
		body, err = client.Select(ctx, args[1])
	case "render-provisioning":
		if len(args) != 2 {
			return refuseUsage(errw, "render-provisioning takes exactly one spec path")
		}
		return runRenderProvisioning(args[1], out, errw)
	case "apply-prep":
		if len(args) != 2 {
			return refuseUsage(errw, "apply-prep takes exactly one spec path")
		}
		return runApplyPrep(args[1], out, errw)
	default:
		return refuseUsage(errw, "unknown verb %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(errw, err)
		return exitFailed
	}
	raw, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		fmt.Fprintln(errw, err)
		return exitFailed
	}
	fmt.Fprintln(out, string(raw))
	return exitOK
}

func refuse(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(exitRefused)
	return exitRefused
}

func refuseUsage(errw io.Writer, format string, args ...any) int {
	fmt.Fprintf(errw, format+"\n", args...)
	return exitRefused
}
