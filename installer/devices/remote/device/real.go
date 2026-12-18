package device

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The live seam implementations: systemctl, the device-local loopback model
// endpoint, /proc argv and syscall.Exec. Wired only by the remote-runtime binary
// (the apply/serve boundary); tests never touch these.

// RealSystem runs /usr/bin/systemctl (the device's own service manager).
type RealSystem struct{}

// Show parses `systemctl show <unit> -p …` into its Key=Value map.
func (RealSystem) Show(unit string, props ...string) (map[string]string, error) {
	args := []string{"show", unit}
	for _, p := range props {
		args = append(args, "-p", p)
	}
	out, err := exec.Command("/usr/bin/systemctl", args...).Output()
	if err != nil {
		return nil, err
	}
	state := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("systemctl show: unparsable line %q", line)
		}
		state[key] = value
	}
	return state, nil
}

// ShowValue returns one property with --value.
func (RealSystem) ShowValue(unit, prop string) (string, error) {
	out, err := exec.Command("/usr/bin/systemctl", "show", unit, "-p", prop, "--value").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Start starts the unit.
func (RealSystem) Start(unit string) error {
	return exec.Command("/usr/bin/systemctl", "start", unit).Run()
}

// Stop stops the unit.
func (RealSystem) Stop(unit string) error {
	return exec.Command("/usr/bin/systemctl", "stop", unit).Run()
}

// RealMeta is the device-local llama-server metadata client.
type RealMeta struct {
	Base   string
	Client *http.Client
}

func (m RealMeta) client() *http.Client {
	if m.Client != nil {
		return m.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Get fetches a metadata path.
func (m RealMeta) Get(path string) (json.RawMessage, error) {
	resp, err := m.client().Get(m.Base + path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// Post posts a JSON body to a metadata path.
func (m RealMeta) Post(path string, body any) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := m.client().Post(m.Base+path, "application/json", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST %s: HTTP %d", path, resp.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// PortOpen reports whether the model port is anything other than refused
// (the device pack's reviewed runtime: only ECONNREFUSED counts as closed — a success
// or any other error is "an unowned model listener").
func (m RealMeta) PortOpen() (bool, error) {
	port := strings.TrimPrefix(m.Base, "http://127.0.0.1:")
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
	if err == nil {
		conn.Close()
		return true, nil
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return false, nil
	}
	return true, nil
}

// RealProc reads /proc/<pid>/cmdline.
type RealProc struct{}

// Cmdline splits the NUL-separated argv.
func (RealProc) Cmdline(pid int) ([]string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	parts := bytes.Split(bytes.TrimRight(raw, "\x00"), []byte("\x00"))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, string(p))
	}
	return out, nil
}

// RealExec replaces the process image (serve()).
func RealExec(argv []string) error {
	return syscall.Exec(argv[0], argv, os.Environ())
}

// WithLock runs fn while holding the device's exclusive control lock
// (/run/lock/mg3-remote-control.lock: the one-serial-actor discipline,
// the device pack's reviewed runtime). A contended lock fails immediately —
// never queues behind another transition.
func WithLock(path string, fn func() error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("remote control lock %s is held; refusing concurrent transition: %w", path, err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
