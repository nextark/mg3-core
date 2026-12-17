// Command mg3-execution is the execution-plane entry point (D5/D6): it loads
// and validates the config registry (docs/contracts/config-registry.md),
// composes the real execution plane — one serial slot actor per configured
// chain entry, the model-backend lifecycle (children launched from the
// models.json launch specs), the persona->model selector and the exact-card
// VRAM probe — connects it to the control plane over the D15 stream, and
// serves until interrupted.
//
// Startup fails LOUDLY on bad config or an unwirable seam (named errors,
// fail-closed — never a silent default). At boot the plane runs with ZERO
// backend children and reports that as ready: backends load on demand and
// drain at the job boundary (INV-execution-5).
//
// Graceful shutdown on SIGINT/SIGTERM: stop offers -> drain the running
// generations to their job boundaries (bounded) -> release execution
// ownership at the control plane -> stop the actors, leaving every model unit
// loaded for the next plane to adopt (only a host-RAM-excluded runtime is
// drained, plane.Stop) -> close cleanly.
//
// `--dry-run` is the stems' verify mode: credential resolution and the whole
// composition run, the readiness summary is printed and the process exits 0
// without connecting, spawning a child or serving anything.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/execution/plane"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/oomguard"
	"github.com/nextark/mg3-core/core/wire"
)

const defaultConfigDir = "/opt/mg3/config"
const defaultStateDir = "/var/lib/mg3"

// defaultControlStream is the control-side D15 stream endpoint (control
// listens; execution connects).
const defaultControlStream = "127.0.0.1:9101"

// defaultGateway is the gateway HTTP door: the single LLM ingress and the
// lease API's home (POST /api/gpu/lease — the router's declared lease route).
// Never a backend port.
const defaultGateway = "http://127.0.0.1:9090"

// gatewayCredentialEnv names the environment source of the gateway bearer
// credential; the state-dir file below is the alternative source. The
// credential is RUNTIME STATE (deployment-owned): never a compiled constant,
// never printed, never committed.
const gatewayCredentialEnv = "MG3_GATEWAY_CREDENTIAL"

// gatewayCredentialFile is the state-dir file source of the same credential
// (relative to -state-dir).
const gatewayCredentialFile = "gateway-credential"

// The device control-channel material (the switch path of a PROFILED remote
// entry, INV-execution-19): the dedicated ssh identity and the pinned
// known_hosts. Both are RUNTIME STATE: the deployment generates the control
// keypair into the site secrets home and pins the known_hosts beside it; the
// environment names (below) may point at other deployed locations. Only paths
// travel here — never key content, never printed.
const (
	controlKeyEnv        = "MG3_CONTROL_KEY"
	controlKnownHostsEnv = "MG3_CONTROL_KNOWN_HOSTS"
	secretsDir           = "secrets"
	controlKeyDefault    = "control.ed25519"
	controlKnownHostsDefault = "control-known-hosts"
)

func main() {
	// Memory ceiling + OOM ranking (operator rule 2026-10-30: the process
	// dies, not the machine). Lower ranking bump than control: this plane
	// runs the live jobs and dies after the stateless gateway, before the
	// model servers and sshd.
	oomguard.Apply(1536<<20, 300)

	configDir := flag.String("config-dir", defaultConfigDir,
		"directory holding models.json, cards.json and personas.json")
	stateDir := flag.String("state-dir", defaultStateDir,
		"directory for durable state (the gateway bearer credential may be provisioned here as "+gatewayCredentialFile+"; the wake token as "+wakeTokenFile+")")
	controlStream := flag.String("control-stream", defaultControlStream,
		"control-side D15 stream endpoint (control listens; execution connects)")
	gatewayURL := flag.String("gateway", defaultGateway,
		"gateway HTTP door for the lease API (the single ingress; never a backend port)")
	lastGoodDir := flag.String("last-good-dir", "",
		"last-good config snapshots mg3-control publishes (INV-config-16): booted from when the live config fails to load; empty = <state-dir>/config-lastgood")
	dryRun := flag.Bool("dry-run", false,
		"verify readiness to boot: resolve runtime credentials and construct the whole composition from config/env, print the readiness summary and exit 0 — without connecting, spawning or serving")
	flag.Parse()

	// The gateway bearer credential is RUNTIME STATE (INV-config-7): the
	// deployment provisions it in the environment or a state-dir file and it
	// authenticates this plane's registered subject at the gateway's choke
	// point. Missing credential fails LOUDLY — never a silent unauthenticated
	// call and never a default credential.
	credential, err := resolveGatewayCredential(*stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: %v\n", err)
		os.Exit(1)
	}

	// The wake token is RUNTIME STATE too (INV-execution-10): the same
	// provisioned secret the control side's wake route presents
	// (MG3_WAKE_TOKEN env first, then the state-dir `wake-token` file — the
	// resolveGatewayCredential precedent). An ABSENT source reads as "" and
	// every wake is then refused at the actor's seam (fail closed — safe but
	// dormant); a present-but-empty or unreadable source is a
	// mis-provisioned credential and fails the composition loudly.
	wakeToken, err := resolveWakeToken(*stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: %v\n", err)
		os.Exit(1)
	}

	// The device-b control-channel material resolves like the other runtime
	// secrets: the environment first, then the site secrets home under the
	// state dir (where the deployment generates the control keypair and pins
	// the known_hosts). Unlike the bearer credentials these are PATHS to
	// material the ssh client reads at switch time — an absent file is a
	// deployment gap surfaced at the first switch, never a composition
	// failure (nothing opens them at boot).
	controlKey := envOr(controlKeyEnv,
		filepath.Join(*stateDir, secretsDir, controlKeyDefault))
	controlKnownHosts := envOr(controlKnownHostsEnv,
		filepath.Join(*stateDir, secretsDir, controlKnownHostsDefault))

	// A broken live config must not take the execution plane down
	// (INV-config-16): boot on the last-good snapshot mg3-control published.
	// --dry-run checks the live files only.
	if *lastGoodDir == "" && !*dryRun {
		*lastGoodDir = filepath.Join(*stateDir, "config-lastgood")
	}
	registry, source, err := config.LoadOrLastGood(*configDir, *lastGoodDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: config load failed: %v\n", err)
		os.Exit(1)
	}
	if source.LastGood() {
		fmt.Fprintf(os.Stderr, "mg3-execution: CONFIG ERROR — running on last-good %s; live %s is NOT in effect until fixed and restarted: %v\n",
			source.Dir, *configDir, source.LiveErr)
	}
	// The same directory the registry came from: never a live models.json
	// beside a last-good registry.
	modelsJSON, err := os.ReadFile(filepath.Join(source.Dir, "models.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: read models.json: %v\n", err)
		os.Exit(1)
	}

	// This execution process's identity (pid + kernel start ticks), computed
	// ONCE and passed to both the stream client's hello (the control's
	// incarnation guard reads it — review 2026-12-12 rework, blocker 2
	// follow-up) and the plane's slot.state reports (the old-incarnation guard,
	// review 2026-12-11 blocker 2): both surfaces name the SAME process.
	epoch := processEpoch(os.Getpid())

	client, err := wire.NewStreamClient(wire.StreamClientOptions{Addr: *controlStream, Epoch: epoch})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: stream client: %v\n", err)
		os.Exit(1)
	}

	p, err := plane.Build(plane.Options{
		Registry:   registry,
		ModelsJSON: modelsJSON,
		ProbeFor:   lifecycle.HTTPProbes,
		VRAM:       newVRAMProbe(registry),
		// The sanctioned appctl helper, passed explicitly: the manager has
		// no default unit control (a test that forgot its fake once drove
		// the real one).
		UnitControl: lifecycle.NewAppctlControl(),
		// The wake token authorizes the actors' on-demand wake seam
		// (INV-execution-10); "" (nothing provisioned) refuses every wake.
		WakeAuth: wakeToken,
		// This execution process's identity (pid + kernel start ticks) rides
		// every slot.state report as the old-incarnation guard (review
		// 2026-12-11 blocker 2): the control ignores a report of another process.
		// The SAME epoch the stream client's hello announces (computed once above).
		Epoch: epoch,
		LeaseFor: func(entry string) slot.LeaseAPI {
			// The demanded runtime (the disclosed `unit`): the entry's own
			// declared runtime key from config truth — the MODEL/DEVICE axis
			// declared at the source. An entry whose card names no resident
			// model key sends none (the plane's Build refuses that entry
			// earlier; this stays fail-safe regardless).
			unit := ""
			if c, ok := registry.Card(entry); ok {
				unit = c.ResidentModelKey()
			}
			return &lifecycle.LeaseClient{
				Gateway: *gatewayURL,
				Card:    entry,
				// The lease identity is minted per card entry at runtime (the
				// spec's LeaseId grammar; contract-silent minting) — never a
				// committed constant. Each entry owns its own lease row.
				Owner: wire.MintLeaseID(),
				// The bearer credential is the runtime state resolved above.
				Credential: credential,
				Unit:       unit,
				Discloses: func(runtimeKey string) bool {
					m, ok := registry.Model(runtimeKey)
					return ok && m.HostRAMExclusion()
				},
			}
		},
		// The device control channel of a PROFILED remote entry (its INV-
		// execution-19 switch path). Only entries with registered profiles
		// switch anything and get a channel; every other entry is left nil
		// (plane.Build only asks for profiled entries, and a profiled entry
		// whose endpoint cannot anchor the channel fails the composition by
		// name — never a silent no-switcher).
		//
		// The kernel never names a device pack: the deployment injects its
		// device-runtime adapters through this factory (the S2 seam). The
		// kernel's reference factory returns nil for every entry; a deployment
		// whose devices speak a particular protocol supplies its own factory
		// here (see deviceControlChannelFor).
		SwitchControlFor: deviceControlChannelFor(registry, source.Dir, controlKey, controlKnownHosts),
		Sender: client,
		// The boot-residency gate's queue read (operator's 2026-12-10 policy):
		// the queue's display read at the single ingress — the row count. A
		// non-200 or a body without `rows` is an error, never an empty queue
		// (the readQueueRows rule, installer/mgctl/deploy.go). The gateway has
		// no auth on this route (authz.go's queue_rows entry).
		QueueRows: func(ctx context.Context) (int, error) {
			return queueRowCount(ctx, *gatewayURL)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: composition failed: %v\n", err)
		os.Exit(1)
	}
	if *dryRun {
		// --dry-run (the nine stems' verify mode — flame-knowledge/flame-memory):
		// every boot step through composition has run (credential resolution,
		// registry validation, the launch inputs and the plane build — the
		// stream client dials lazily and the spawner is inert until Start), so
		// the summary below is a real readiness verdict. Nothing connects,
		// spawns or serves: p.Start and the stream run are the only boot
		// actions left and both are skipped.
		//
		// units=/ports= report the CONFIGURED local runners (models.json's
		// `unit` specs, CO-14: every local model names its unit) with their
		// endpoint ports: the dry-run's own subject. The live child count
		// stays on the `ready` line below.
		units := registry.ManagedUnits()
		fmt.Printf("dry-run ok personas=%d cards=%d models=%d entries=%d units=%d ports=%s band_wait=%s config_dir=%s state_dir=%s stream=%s\n",
			registry.PersonaCount(), registry.CardCount(), registry.ModelCount(),
			len(p.Entries()), len(units), renderUnitPorts(units),
			bandWaitText(registry.BandWaits()), *configDir, *stateDir, *controlStream)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The stream handler routes into the plane; the plane re-sends its
	// profile-state truth after every (re)connect.
	client.SetHandlers(p.OnEvent, p.OnConnect)

	p.Start(ctx)
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		_ = client.Run(ctx)
	}()

	// One-line readiness signal, the only stdout output this binary makes.
	// children= is the materialized backend count (each a model's unit; zero
	// is healthy: backends materialize on demand — INV-execution-5).
	fmt.Printf("ready personas=%d cards=%d models=%d entries=%d children=%d band_wait=%s config_dir=%s state_dir=%s stream=%s\n",
		registry.PersonaCount(), registry.CardCount(), registry.ModelCount(),
		len(p.Entries()), p.ChildCount(),
		bandWaitText(registry.BandWaits()), source.Dir, *stateDir, *controlStream)

	<-done()

	// 1-2. Stop offers and drain the running generations to their job
	// boundaries while the stream is still up (the receipts are the durable
	// job truth). Bounded: the documented stop proceeds on timeout.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), plane.DrainTimeout)
	if err := p.Drain(drainCtx); err != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: %v (proceeding to bounded stop)\n", err)
	}
	drainCancel()

	// 3. Stop the actors; model units stay loaded, a host-RAM-excluded runtime is
	// drained (plane.Stop). An unproven drain is reported, never swallowed.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), plane.StopTimeout)
	stopErr := p.Stop(stopCtx)
	stopCancel()
	if stopErr != nil {
		fmt.Fprintf(os.Stderr, "mg3-execution: shutdown: %v\n", stopErr)
	}

	// 4. Close the stream cleanly.
	cancel()
	<-streamDone
	if stopErr != nil {
		os.Exit(1)
	}
}

// queueRowCount is the boot-residency gate's queue read (plane.Options.
// QueueRows): GET <gateway>/v1/queue/rows — the queue's display read — and
// the count of its rows (running + queued). The readQueueRows rule verbatim
// (installer/mgctl/deploy.go): a non-200 answer or a body without `rows` is
// an ERROR, never an empty queue — the gate must never warm on a read it
// cannot prove empty. No credential: the route is the gateway's unauthenticated
// display read (authz.go's queue_rows entry).
func queueRowCount(ctx context.Context, gateway string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway+"/v1/queue/rows", nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET %s/v1/queue/rows: HTTP %d", gateway, resp.StatusCode)
	}
	var body struct {
		Rows *[]json.RawMessage `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	if body.Rows == nil {
		return 0, fmt.Errorf("GET %s/v1/queue/rows: no rows array", gateway)
	}
	return len(*body.Rows), nil
}

// done returns a channel that closes on any interrupt signal.
func done() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	return ch
}

// resolveGatewayCredential reads this plane's gateway bearer credential from
// runtime state: the environment first, then the state-dir file. It returns a
// named error when neither source carries one — a missing credential is a
// deployment gap, never something to default or guess. The value is a secret
// surface: it is returned, never formatted into an error or a log line.
func resolveGatewayCredential(stateDir string) (string, error) {
	if c := strings.TrimSpace(os.Getenv(gatewayCredentialEnv)); c != "" {
		return c, nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, gatewayCredentialFile))
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("no gateway credential: set %s or provision %s",
				gatewayCredentialEnv, filepath.Join(stateDir, gatewayCredentialFile))
		}
		return "", fmt.Errorf("read the gateway credential file: %w", err)
	}
	c := strings.TrimSpace(string(raw))
	if c == "" {
		return "", fmt.Errorf("the gateway credential file %s is empty",
			filepath.Join(stateDir, gatewayCredentialFile))
	}
	return c, nil
}

// envOr returns the named environment value when it is non-empty after
// trimming, else fallback (deployment-located runtime state paths).
func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

// processEpoch is this execution process's identity across restarts: its pid
// and kernel start ticks, the PID-reuse-safe pair the control side's N-4c epoch
// and the arbiter's owner proof use (the same `pid:<pid>:start:<ticks>` shape).
// It rides every slot.state report as the old-incarnation guard (review
// 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11 L322): the control compares a
// report's epoch to the live peer's and ignores one of another process. An
// unreadable identity is an EMPTY epoch (the guard is then inert — the legacy
// behavior), never a boot failure: the slot-idle reconcile's departed-attempt
// identity is the primary guard and this is the secondary incarnation guard.
func processEpoch(pid int) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < 0 || close < open {
		return ""
	}
	fields := strings.Fields(s[close+1:])
	// After comm: index 0 is field 3 (state); field 22 overall is index 19.
	if len(fields) < 20 {
		return ""
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("pid:%d:start:%d", pid, ticks)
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

// renderUnitPorts renders the configured unit endpoints as `key:port,…` in
// sorted model-key order (deterministic — never a map iteration order in a
// message).
func renderUnitPorts(units map[string]*config.ManagedUnit) string {
	keys := make([]string, 0, len(units))
	for key := range units {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", key, units[key].Port))
	}
	return strings.Join(parts, ",")
}

// deviceControlChannelFor builds the kernel's reference device control-channel
// factory (the S2 seam). The kernel ships NO device pack: the reference factory
// returns nil for every entry. A deployment whose devices speak a particular
// protocol (a remote device's control channel) supplies its own factory to
// plane.Options.SwitchControlFor instead; the kernel never names a device pack.
//
// The key/known-hosts paths are the deployment's control-channel material,
// resolved above; a reference factory that anchors an SSH-anchored channel
// would read them, but the kernel's reference factory wires nothing.
func deviceControlChannelFor(reg *config.Registry, sourceDir, keyPath, knownHostsPath string) func(entry string) lifecycle.DeviceControl {
	return func(entry string) lifecycle.DeviceControl {
		// The kernel's reference factory returns nil for every entry.
		// A deployment replaces this with its own factory that builds
		// device control channels for its registered devices.
		return nil
	}
}
