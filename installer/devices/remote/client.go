package remote

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"github.com/nextark/mg3-core/core/execution/device"
)

// The host-side control transport for the device pack: one typed request per
// ssh forced-command session, dedicated key, pinned known_hosts, BatchMode,
// strict host keys, bounded timeouts — never a password prompt. The wire
// grammar, the typed bodies and the typed client are the KERNEL's
// (core/device): this file supplies only the transport — SSHConfig implements
// device.Channel — and a deployment composes device.Client{Ch: SSHConfig} to
// speak the wire.
type SSHConfig struct {
	SSHPath    string // /usr/bin/ssh
	Port       int    // the device's control sshd port
	User       string // the dedicated control account (registry-declared)
	Host       string // the device address (registry-declared)
	KeyPath    string // the dedicated identity
	KnownHosts string // the pinned known_hosts
	Timeout    time.Duration
}

// Validate checks the endpoint config before any session is opened.
func (c SSHConfig) Validate() error {
	if c.SSHPath == "" || c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("ssh control config: binary/port not set")
	}
	if !accountNameRE.MatchString(c.User) {
		return fmt.Errorf("ssh control config: user %q is outside the account shape", c.User)
	}
	if c.Host == "" || c.KeyPath == "" || c.KnownHosts == "" {
		return fmt.Errorf("ssh control config: host, key and known_hosts are required")
	}
	return nil
}

// Do opens one forced-command session and runs exactly the request line. It
// implements the kernel's device.Channel.
func (c SSHConfig) Do(ctx context.Context, requestLine string) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if _, err := device.ParseRequest(requestLine); err != nil {
		return nil, err
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 180 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := []string{
		"-F", "/dev/null",
		"-p", strconv.Itoa(c.Port),
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=10",
		"-o", "ServerAliveCountMax=3",
		"-o", "UserKnownHostsFile=" + c.KnownHosts,
		"-i", c.KeyPath,
		c.User + "@" + c.Host,
		requestLine,
	}
	cmd := exec.CommandContext(ctx, c.SSHPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("control channel %q: %w: %s", requestLine, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// compile-time proof the transport is the kernel's Channel.
var _ device.Channel = SSHConfig{}
