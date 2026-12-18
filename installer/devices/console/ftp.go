// Package console is the game-console device control pack: the box's
// documented lifecycle channel, ported from the device pack's reviewed
// transport ("No SSH, user credentials, subprocesses or arbitrary
// payloads"):
//
//   - FTP (host:2121, anonymous) carries the app's startup file
//     (<app-dir>/app-args.txt — one argv token per line), its staging/
//     backups, and the quit handshake file (<app-dir>/quit). The app-data
//     directory is the deployment's config input (New requires it).
//   - TCP (host:9021) is the app loader: the pinned title launcher ELF is
//     streamed raw and the write side shuts down (the loader reads to EOF).
//   - HTTP (host:8081) is the llama.cpp server: /health, /props and /slots
//     are the readiness and identity probes.
//
// This file is the minimal FTP subset the transport needs (RFC 959 PASV):
// USER/TYPE I/SIZE/RETR/STOR/LIST/DELE/QUIT. Nothing else.
package console

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// ftpConn is one anonymous FTP session in binary (TYPE I) mode.
type ftpConn struct {
	conn net.Conn
	rd   *bufio.Reader
}

// dialFTP opens the anonymous session exactly as the reviewed transport's
// FTP session:
// connect(host, 2121), login() with no credentials (anonymous), TYPE I.
func dialFTP(host string, port int, timeout time.Duration) (*ftpConn, error) {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return nil, fmt.Errorf("console: ftp dial: %w", err)
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	f := &ftpConn{conn: c, rd: bufio.NewReader(c)}
	if _, _, err := f.readReply(); err != nil { // greeting
		c.Close()
		return nil, err
	}
	if err := f.cmd(0, "USER anonymous"); err != nil {
		c.Close()
		return nil, err
	}
	if err := f.cmd(0, "TYPE I"); err != nil {
		c.Close()
		return nil, err
	}
	return f, nil
}

func (f *ftpConn) close() { _ = f.conn.Close() }

// readReply reads one FTP reply (the leading code line plus continuation).
func (f *ftpConn) readReply() (int, string, error) {
	var last string
	for {
		line, err := f.rd.ReadString('\n')
		if err != nil {
			return 0, "", fmt.Errorf("console: ftp read: %w", err)
		}
		last = strings.TrimRight(line, "\r\n")
		if len(last) < 4 || last[3] != '-' {
			code := 0
			if len(last) >= 3 {
				code, _ = strconv.Atoi(last[:3])
			}
			return code, last, nil
		}
	}
}

// cmd issues one command and requires a 2xx reply unless a specific code is
// allowed (0 = any 2xx).
func (f *ftpConn) cmd(allow int, format string, args ...any) error {
	code, _, err := f.cmdRaw(format, args...)
	if err != nil {
		return err
	}
	if code/100 != 2 && code != allow {
		return fmt.Errorf("console: ftp %q: reply %d", strings.Fields(fmt.Sprintf(format, args...))[0], code)
	}
	return nil
}

func (f *ftpConn) cmdRaw(format string, args ...any) (int, string, error) {
	if _, err := fmt.Fprintf(f.conn, format+"\r\n", args...); err != nil {
		return 0, "", fmt.Errorf("console: ftp write: %w", err)
	}
	return f.readReply()
}

// pasv opens the data connection for one transfer (PASV: the server names the
// host:port to dial).
func (f *ftpConn) pasv() (net.Conn, error) {
	code, line, err := f.cmdRaw("PASV")
	if err != nil {
		return nil, err
	}
	if code != 227 {
		return nil, fmt.Errorf("console: ftp PASV: reply %d", code)
	}
	open := strings.IndexByte(line, '(')
	close_ := strings.IndexByte(line, ')')
	if open < 0 || close_ < open {
		return nil, fmt.Errorf("console: ftp PASV: unparsable reply %q", line)
	}
	parts := strings.Split(line[open+1:close_], ",")
	if len(parts) != 6 {
		return nil, fmt.Errorf("console: ftp PASV: unparsable reply %q", line)
	}
	nums := make([]int, 6)
	for i, p := range parts {
		if nums[i], err = strconv.Atoi(strings.TrimSpace(p)); err != nil {
			return nil, fmt.Errorf("console: ftp PASV: unparsable reply %q", line)
		}
	}
	addr := net.JoinHostPort(
		fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], nums[3]),
		strconv.Itoa(nums[4]<<8|nums[5]))
	d := net.Dialer{Timeout: 15 * time.Second}
	return d.Dial("tcp", addr)
}

// retr reads one file's bytes.
func (f *ftpConn) retr(path string) ([]byte, error) {
	data, err := f.pasv()
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if code, _, err := f.cmdRaw("RETR %s", path); err != nil {
		return nil, err
	} else if code/100 != 1 {
		return nil, fmt.Errorf("console: ftp RETR %s: reply %d", path, code)
	}
	out, err := io.ReadAll(data)
	if err != nil {
		return nil, fmt.Errorf("console: ftp RETR %s: %w", path, err)
	}
	if code, _, err := f.readReply(); err != nil {
		return nil, err
	} else if code/100 != 2 {
		return nil, fmt.Errorf("console: ftp RETR %s: completion %d", path, code)
	}
	return out, nil
}

// stor writes one file's bytes.
func (f *ftpConn) stor(path string, body []byte) error {
	data, err := f.pasv()
	if err != nil {
		return err
	}
	defer data.Close()
	if code, _, err := f.cmdRaw("STOR %s", path); err != nil {
		return err
	} else if code/100 != 1 {
		return fmt.Errorf("console: ftp STOR %s: reply %d", path, code)
	}
	if _, err := data.Write(body); err != nil {
		return fmt.Errorf("console: ftp STOR %s: %w", path, err)
	}
	data.Close()
	if code, _, err := f.readReply(); err != nil {
		return err
	} else if code/100 != 2 {
		return fmt.Errorf("console: ftp STOR %s: completion %d", path, code)
	}
	return nil
}

// delete removes one remote file (FTP DELE), following the same PASV +
// control-reply pattern as retr/stor (the brief's decided shape; see the
// parent flag about ftplib's control-only delete).
func (f *ftpConn) delete(path string) error {
	data, err := f.pasv()
	if err != nil {
		return err
	}
	defer data.Close()
	if code, _, err := f.cmdRaw("DELE %s", path); err != nil {
		return err
	} else if code/100 != 2 {
		return fmt.Errorf("console: ftp DELE %s: reply %d", path, code)
	}
	return nil
}

// listLines returns one directory listing's raw lines (the reviewed
// transport's quit-presence check parses these strictly: LIST but no
// NLST/MLSD).
func (f *ftpConn) listLines(path string) ([]string, error) {
	data, err := f.pasv()
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if code, _, err := f.cmdRaw("LIST %s", path); err != nil {
		return nil, err
	} else if code/100 != 1 {
		return nil, fmt.Errorf("console: ftp LIST %s: reply %d", path, code)
	}
	raw, err := io.ReadAll(data)
	if err != nil {
		return nil, fmt.Errorf("console: ftp LIST %s: %w", path, err)
	}
	if code, _, err := f.readReply(); err != nil {
		return nil, err
	} else if code/100 != 2 {
		return nil, fmt.Errorf("console: ftp LIST %s: completion %d", path, code)
	}
	if len(raw) == 0 {
		return nil, nil // ftplib retrlines yields no lines for an empty listing
	}
	return strings.Split(strings.TrimRight(string(raw), "\n"), "\n"), nil
}
