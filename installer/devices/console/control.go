package console

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam (typed bodies)
)

// The pack's reviewed-transport constants: the cooloff between close and the
// startup swap, the bounded readiness wait, and the quit-consumption poll.
const (
	cooloffSeconds    = 5
	readyTimeout      = 300 * time.Second
	quitWaitTries     = 30
	quitWaitInterval  = 2 * time.Second
	probeHTTPTimeout  = 8 * time.Second
	loaderDialTimeout = 15 * time.Second
)

// The box's app-data directory is CONFIG-DRIVEN (the pack's config/registry
// input): the startup file, the quit handshake and the staging backups all
// live under it. New() requires a non-empty absolute path; nothing here
// hardcodes a device-specific directory.
func startupFilePath(appDir string) string { return appDir + "/app-args.txt" }
func quitFilePath(appDir string) string    { return appDir + "/quit" }
func stagingDirPath(appDir string) string  { return appDir + "/staging/" }

// The title launcher is a DEPLOYMENT-SUPPLIED input, never shipped in this
// repository: a deployment points launcherPath at its own console launcher
// binary and pins its whole-file sha256 with launcherSHA256. The pack refuses
// a launcher whose hash differs from the pin, so the deployment's artifact is
// verified byte-for-byte before it is ever streamed to the box — the same
// integrity contract the reviewed transport held, with the artifact supplied by
// the deployment instead of embedded here. This repo ships NO console launcher
// binary.

// The typed launch-guard denial codes (Start's authority gate): the exact
// reason a launch was refused. "A timeout, loading response or unrecognized
// startup is not permission to launch" (the ported launch-authority rules).
const (
	// StartStatusUnproven: Status() could not positively establish the device
	// state (transport error, unproven identity, unrecognized state).
	StartStatusUnproven = "status_unproven"
	// StartBusy: the server is ready and serving — a live box is never
	// relaunched ("already-idle metadata needs no restart"; a busy box even
	// less).
	StartBusy = "busy"
	// StartPendingQuit: a quit handshake is still pending (a pending quit is
	// not permission to launch).
	StartPendingQuit = "pending_quit"
	// StartQuitUnproven: the quit marker could not be positively listed.
	StartQuitUnproven = "quit_unproven"
	// StartStartupUnread: app-args.txt could not be read (or a registered
	// profile's startup bytes could not be rendered — the recognition set is
	// then not positively established).
	StartStartupUnread = "startup_unread"
	// StartStartupForeign: app-args.txt matches no registered profile's
	// startup (an unrecognized startup is not permission to launch).
	StartStartupForeign = "startup_foreign"
	// StartStartupAmbiguous: app-args.txt matches more than one registered
	// profile's startup — the loaded identity is not positively named.
	StartStartupAmbiguous = "startup_ambiguous"
)

// StartDenied is the typed launch-guard denial (Start's authority gate): it
// names the exact reason a launch was refused and is NEVER a launch. The
// LaunchDenialCode method is the structural shape the lifecycle wake-recover
// executor asserts (lifecycle.LaunchDenial) to echo the code in its typed
// `wake_recover …` evidence.
type StartDenied struct {
	Code string
	Msg  string
}

// Error implements error.
func (e *StartDenied) Error() string {
	return "console: launch denied [" + e.Code + "]: " + e.Msg
}

// LaunchDenialCode names the typed denial reason (lifecycle.LaunchDenial).
func (e *StartDenied) LaunchDenialCode() string { return e.Code }

// deny builds a typed launch-guard denial.
func deny(code, format string, args ...any) *StartDenied {
	return &StartDenied{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Control is the console device control seam (lifecycle.SwitchControl): the box's
// documented startup-file swap, ported from the reviewed transport's
// select-profile transaction.
type Control struct {
	host       string
	appDir     string // the box's app-data directory (config-driven; required)
	httpBase   string
	ftpPort    int
	loaderPort int
	launcher   []byte // the deployment-supplied title launcher payload (loaded at New)

	// startupFor renders one profile's app-args.txt bytes (one argv token per
	// line — the AppArgs line form). Composition binds it to the
	// launcher registry; never compiled argv here.
	startupFor func(profile string) ([]byte, error)
	// profileFor maps the served /props model_path back to a registered
	// profile name (the registry's model paths are the identity).
	profileFor func(model string) (string, bool)
	// profiles lists the registered profile names (the composition's slot
	// Profiles() map keys): the launch guard recognizes a startup as named
	// only when its bytes match exactly one of these (see recognizedStartup).
	profiles func() []string

	client *http.Client
	now    func() time.Time
	sleep  func(time.Duration)
}

// New builds the control channel. appDir is the box's app-data directory (the
// deployment's config input): a non-empty absolute path holding app-args.txt,
// quit and staging/ — validated here, never defaulted. launcherPath is the
// deployment's console title launcher binary and launcherSHA256 its pinned
// whole-file hash: New reads the launcher, verifies its hash against the pin,
// and refuses a differing or unreadable artifact (the reviewed transport's
// integrity contract, with the artifact supplied by the deployment — this repo
// ships no launcher binary). profiles lists the registered profile names (the
// slot's Profiles() map keys) — the launch guard's named-startup recognition
// set.
func New(host, appDir, launcherPath, launcherSHA256 string, startupFor func(string) ([]byte, error), profileFor func(string) (string, bool), profiles func() []string) (*Control, error) {
	if appDir == "" || !strings.HasPrefix(appDir, "/") || strings.ContainsAny(appDir, "\r\n") {
		return nil, errors.New("console: app directory must be a non-empty absolute path")
	}
	if launcherPath == "" || !strings.HasPrefix(launcherPath, "/") || strings.ContainsAny(launcherPath, "\r\n") {
		return nil, errors.New("console: launcher path must be a non-empty absolute path")
	}
	if launcherSHA256 == "" {
		return nil, errors.New("console: launcher sha256 pin must be set")
	}
	payload, err := os.ReadFile(launcherPath)
	if err != nil {
		return nil, fmt.Errorf("console: read launcher: %w", err)
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != launcherSHA256 {
		return nil, errors.New("console: console title launcher hash differs")
	}
	return &Control{
		host:       host,
		appDir:     appDir,
		httpBase:   "http://" + host + ":8081",
		ftpPort:    2121,
		loaderPort: 9021,
		launcher:   payload,
		startupFor: startupFor,
		profileFor: profileFor,
		profiles:   profiles,
		client:     &http.Client{Timeout: probeHTTPTimeout},
		now:        time.Now,
		sleep:      time.Sleep,
	}, nil
}

// Status is the fresh device status (the reviewed transport's strict
// validation): the identity comes from /props (model_path, n_ctx), the
// validity from /health + total_slots==1 + the slot's own n_ctx agreement,
// and Busy from the one slot's is_processing. A refused connection is a
// stopped endpoint (the switch's cold-start case); anything else unproven is
// an error — absence of evidence never reads ready.
func (c *Control) Status(ctx context.Context) (seam.Status, error) {
	health, err := c.get(ctx, "/health")
	if err != nil {
		if isConnRefused(err) {
			return seam.Status{State: "stopped"}, nil
		}
		return seam.Status{}, err
	}
	var h struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(health, &h); err != nil || h.Status != "ok" {
		return seam.Status{}, fmt.Errorf("console: health unreadable or not ok")
	}
	props, err := c.get(ctx, "/props")
	if err != nil {
		return seam.Status{}, err
	}
	var p struct {
		TotalSlots int `json:"total_slots"`
		Defaults   struct {
			Nctx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		ModelPath string `json:"model_path"`
	}
	if err := json.Unmarshal(props, &p); err != nil {
		return seam.Status{}, fmt.Errorf("console: props unreadable: %w", err)
	}
	slotsRaw, err := c.get(ctx, "/slots")
	if err != nil {
		return seam.Status{}, err
	}
	var slots []struct {
		Nctx         int  `json:"n_ctx"`
		IsProcessing bool `json:"is_processing"`
	}
	if err := json.Unmarshal(slotsRaw, &slots); err != nil {
		return seam.Status{}, fmt.Errorf("console: slots unreadable: %w", err)
	}
	if p.TotalSlots != 1 || len(slots) != 1 || p.Defaults.Nctx <= 0 || slots[0].Nctx != p.Defaults.Nctx {
		return seam.Status{}, fmt.Errorf("console: slot identity not positively established (total_slots=%d slots=%d n_ctx=%d/%d)",
			p.TotalSlots, len(slots), p.Defaults.Nctx, slots[0].Nctx)
	}
	profile, _ := c.profileFor(p.ModelPath)
	return seam.Status{
		State:         "ready",
		Profile:       profile,
		Model:         p.ModelPath,
		ContextTokens: p.Defaults.Nctx,
		Busy:          slots[0].IsProcessing,
	}, nil
}

// Start is the device pack's launch verb (the recovery machinery's relaunch)
// — guarded by the ported launch-authority rules:
//
//   - Status() positively READY and idle -> success, NO-OP: a live box is
//     never relaunched ("already-idle metadata needs no restart"); ready and
//     BUSY is denied by name (a serving box even less deserves a relaunch);
//   - Status() positively STOPPED (the refused inference port), NO pending
//     quit, and app-args.txt byte-identical to exactly ONE registered
//     profile's startup -> the deployment-supplied title loader is streamed to the box's
//     app loader and the server is waited positively ready on that startup's
//     named identity;
//   - anything else (status unproven, unrecognized state, pending quit,
//     unreadable or unrecognized or ambiguous startup) -> a typed *StartDenied
//     naming the reason; NEVER launch. "A timeout, loading response or
//     unrecognized startup is not permission to launch."
func (c *Control) Start(ctx context.Context) (seam.TransitionResult, error) {
	st, err := c.Status(ctx)
	if err != nil {
		return seam.TransitionResult{}, deny(StartStatusUnproven, "device state not positively established: %v", err)
	}
	if st.State == "ready" {
		if st.Busy {
			return seam.TransitionResult{}, deny(StartBusy, "endpoint is ready and serving: a live box is never relaunched")
		}
		return seam.TransitionResult{Status: st}, nil // already-idle metadata needs no restart
	}
	if st.State != "stopped" {
		return seam.TransitionResult{}, deny(StartStatusUnproven, "unrecognized device state %q", st.State)
	}
	pending, err := c.quitPresent()
	if err != nil {
		return seam.TransitionResult{}, deny(StartQuitUnproven, "quit marker not positively listed: %v", err)
	}
	if pending {
		return seam.TransitionResult{}, deny(StartPendingQuit, "a quit handshake is pending: a pending quit is not permission to launch")
	}
	startup, err := c.readStartup()
	if err != nil {
		return seam.TransitionResult{}, deny(StartStartupUnread, "startup file unreadable: %v", err)
	}
	profile, err := c.recognizedStartup(startup)
	if err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.lifecycleLaunch(); err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.waitReady(ctx, profile); err != nil {
		return seam.TransitionResult{}, err
	}
	after, err := c.Status(ctx)
	if err != nil {
		return seam.TransitionResult{}, err
	}
	return seam.TransitionResult{Status: after}, nil
}

// recognizedStartup names the ONE registered profile whose rendered startup
// bytes are byte-identical to the box's app-args.txt (the ported "byte-
// identical NAMED startup"). Zero matches is an unrecognized startup and more
// than one is an unnamed identity — both are typed denials, never a guessed
// profile. A registered profile whose startup cannot be rendered leaves the
// recognition set unproven and denies by name as well.
func (c *Control) recognizedStartup(startup []byte) (string, error) {
	names := []string(nil)
	if c.profiles != nil {
		names = c.profiles()
	}
	match, matched := "", false
	for _, name := range names {
		want, err := c.startupFor(name)
		if err != nil {
			return "", deny(StartStartupUnread, "registered profile %q startup unresolvable: %v", name, err)
		}
		if string(want) == string(startup) {
			if matched {
				return "", deny(StartStartupAmbiguous,
					"startup bytes match more than one registered profile (%q and %q): the loaded identity is not positively named", match, name)
			}
			matched, match = true, name
		}
	}
	if !matched {
		return "", deny(StartStartupForeign,
			"app-args.txt matches no registered profile's startup: an unrecognized startup is not permission to launch")
	}
	return match, nil
}

// Stop is the device pack's graceful-close verb: the quit handshake
// (consumed or refused) and the positively-closed inference port.
func (c *Control) Stop(ctx context.Context) (seam.TransitionResult, error) {
	if err := c.lifecycleClose(); err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.waitPortClosed(ctx); err != nil {
		return seam.TransitionResult{}, err
	}
	return seam.TransitionResult{Status: seam.Status{State: "stopped"}}, nil
}

// Select runs the documented startup swap (the reviewed transport's
// select-profile transaction): a positively idle server is required; the
// target startup replaces app-args.txt under backup + digest verification;
// the app is gracefully closed through the quit handshake (consumed or
// refused), cooled off, and relaunched through the deployment-supplied title loader —
// then the server is waited ready on the target identity.
func (c *Control) Select(ctx context.Context, profile string) (seam.TransitionResult, error) {
	target, err := c.startupFor(profile)
	if err != nil {
		return seam.TransitionResult{}, err
	}
	before, err := c.Status(ctx)
	if err != nil {
		return seam.TransitionResult{}, err
	}
	if before.State != "ready" {
		return seam.TransitionResult{}, fmt.Errorf("console: select %s: endpoint not running (state=%s)", profile, before.State)
	}
	if before.Busy {
		return seam.TransitionResult{}, fmt.Errorf("console: select %s: endpoint busy (select_profile requires a positively idle server)", profile)
	}
	original, err := c.readStartup()
	if err != nil {
		return seam.TransitionResult{}, err
	}
	if string(original) == string(target) {
		return seam.TransitionResult{Status: before}, nil
	}
	sum := sha256.Sum256(original)
	backup := stagingDirPath(c.appDir) + "remote-profile-before-" + hex.EncodeToString(sum[:]) + ".txt"
	if err := c.writeRemote(backup, original); err != nil {
		return seam.TransitionResult{}, err
	}
	if got, err := c.readRemote(backup); err != nil || string(got) != string(original) {
		return seam.TransitionResult{}, fmt.Errorf("console: startup backup readback differs")
	}
	if got, err := c.readStartup(); err != nil || string(got) != string(original) {
		return seam.TransitionResult{}, fmt.Errorf("console: startup changed concurrently before close")
	}
	if err := c.lifecycleClose(); err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.waitPortClosed(ctx); err != nil {
		return seam.TransitionResult{}, err
	}
	c.sleep(cooloffSeconds * time.Second)
	if got, err := c.readStartup(); err != nil || string(got) != string(original) {
		return seam.TransitionResult{}, fmt.Errorf("console: startup changed concurrently after close")
	}
	if err := c.writeRemote(startupFilePath(c.appDir), target); err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.lifecycleLaunch(); err != nil {
		return seam.TransitionResult{}, err
	}
	if err := c.waitReady(ctx, profile); err != nil {
		return seam.TransitionResult{}, err
	}
	after, err := c.Status(ctx)
	if err != nil {
		return seam.TransitionResult{}, err
	}
	return seam.TransitionResult{Status: after}, nil
}

func (c *Control) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.httpBase+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("console: GET %s: HTTP %d", path, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func isConnRefused(err error) bool {
	var ne *net.OpError
	return errors.As(err, &ne) && ne.Err != nil && strings.Contains(ne.Err.Error(), "refused")
}

// readStartup reads the box's app-args.txt.
func (c *Control) readStartup() ([]byte, error) { return c.readRemote(startupFilePath(c.appDir)) }

func (c *Control) readRemote(path string) ([]byte, error) {
	f, err := dialFTP(c.host, c.ftpPort, 15*time.Second)
	if err != nil {
		return nil, err
	}
	defer f.close()
	return f.retr(path)
}

func (c *Control) writeRemote(path string, body []byte) error {
	f, err := dialFTP(c.host, c.ftpPort, 15*time.Second)
	if err != nil {
		return err
	}
	defer f.close()
	return f.stor(path, body)
}

// deleteRemote removes one remote file (the timeout path's quit cleanup).
func (c *Control) deleteRemote(path string) error {
	f, err := dialFTP(c.host, c.ftpPort, 15*time.Second)
	if err != nil {
		return err
	}
	defer f.close()
	return f.delete(path)
}

// parseQuitListing is the reviewed transport's strict LIST parse
// (the quit-presence check): every line must have exactly
// nine whitespace-separated fields, the first an exactly ten-character
// permission field starting with 'd' or '-'. Anything else is an
// unrecognized listing — a loose or half-parsed listing is never proof of
// anything (the reviewed transport's parse).
func parseQuitListing(lines []string) (map[string]bool, error) {
	names := map[string]bool{}
	for _, line := range lines {
		fields := strings.Fields(line)
		perm := ""
		if len(fields) > 0 {
			perm = fields[0]
		}
		if len(fields) != 9 || len(perm) != 10 || (perm[0] != 'd' && perm[0] != '-') {
			return nil, fmt.Errorf("console: unrecognized directory listing %q", line)
		}
		names[fields[8]] = true
	}
	return names, nil
}

// quitPresent is the reviewed transport's quit-presence check: a strict LIST
// parse of the app directory itself (a failed listing is never proof of
// absence).
func (c *Control) quitPresent() (bool, error) {
	f, err := dialFTP(c.host, c.ftpPort, 15*time.Second)
	if err != nil {
		return false, err
	}
	defer f.close()
	lines, err := f.listLines(c.appDir)
	if err != nil {
		return false, err
	}
	names, err := parseQuitListing(lines)
	if err != nil {
		return false, err
	}
	if !names["app-args.txt"] {
		return false, fmt.Errorf("console: startup directory not positively identified")
	}
	return names["quit"], nil
}

// lifecycleClose is the ported lifecycle("close"): write the quit handshake
// and wait for the app helper to consume it (never a second pending quit).
func (c *Control) lifecycleClose() error {
	present, err := c.quitPresent()
	if err != nil {
		return err
	}
	if present {
		return errors.New("console: already has a pending quit request")
	}
	if err := c.writeRemote(quitFilePath(c.appDir), []byte("quit\n")); err != nil {
		return err
	}
	for i := 0; i < quitWaitTries; i++ {
		c.sleep(quitWaitInterval)
		present, err := c.quitPresent()
		if err != nil {
			return err
		}
		if !present {
			// The app's post-consumption exit interval, before any physical
			// cooloff (the reviewed transport's order — the test pins it).
			c.sleep(5 * time.Second)
			return nil
		}
	}
	// The helper never consumed the quit request: delete the pending marker so
	// a stale quit file can never block the next close (the reviewed
	// transport's cleanup order).
	if err := c.deleteRemote(quitFilePath(c.appDir)); err != nil {
		return fmt.Errorf("console: existing app helper did not acknowledge consumed quit request (quit cleanup failed: %v)", err)
	}
	return errors.New("console: existing app helper did not acknowledge consumed quit request")
}

// lifecycleLaunch is the ported lifecycle("launch"): stream the deployment-supplied title
// launcher to the box's loader (TCP 9021) and shut the write side down (the
// loader reads to EOF).
func (c *Control) lifecycleLaunch() error {
	d := net.Dialer{Timeout: loaderDialTimeout}
	conn, err := d.Dial("tcp", net.JoinHostPort(c.host, fmt.Sprintf("%d", c.loaderPort)))
	if err != nil {
		return fmt.Errorf("console: loader dial: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(loaderDialTimeout))
	if _, err := conn.Write(c.launcher); err != nil {
		return fmt.Errorf("console: loader send: %w", err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	return nil
}

// waitPortClosed polls the inference port until it positively refuses (the
// reviewed transport's post-quit check: "inference port not positively closed after
// quit"). Only a refused connection is proof of closure; any other transport
// failure keeps polling — a timeout is never proof of closure
// (the ported rules require the positively closed state).
func (c *Control) waitPortClosed(ctx context.Context) error {
	deadline := c.now().Add(30 * time.Second)
	for c.now().Before(deadline) {
		if _, err := c.get(ctx, "/health"); err != nil {
			if isConnRefused(err) {
				return nil // positively refused: the endpoint is closed
			}
			// Any other failure (timeout, reset, HTTP error) is not proof of
			// closure: keep polling until refused or the deadline.
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		c.sleep(time.Second)
	}
	return errors.New("console: inference port not positively closed after quit")
}

// waitReady polls until the server is positively ready on the target profile's
// identity (the reviewed transport's ready poll: 2s polls under the
// ready timeout).
func (c *Control) waitReady(ctx context.Context, profile string) error {
	deadline := c.now().Add(readyTimeout)
	for c.now().Before(deadline) {
		st, err := c.Status(ctx)
		if err == nil && st.State == "ready" {
			if st.Profile == profile {
				return nil
			}
			return fmt.Errorf("console: ready identity mismatch: loaded %q, want %q", st.Profile, profile)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("console: endpoint not ready on %q within %s", profile, readyTimeout)
}
