package rostermon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"
)

// The status file is the only thing that crosses from the operator's account
// to the wall's: the sanitized projection, never the control socket.
const (
	// DefaultStatusPath sits on tmpfs (/dev/shm), NOT on the btrfs disk: the
	// publisher rewrites it every beat (1 s = 86,400 writes/day on disk, SSD
	// wear for a value that never needs to survive a reboot). A handoff dir is
	// created operator:mg3 2750 by ensureHandoffDir so the wall (mg3) reads
	// it. MG3_SHADOW_ROSTER_STATUS overrides (tests, the disk fallback).
	DefaultStatusPath = "/dev/shm/mg3-shadowwall-roster/status.json"
	// PublishEvery is the publisher's cadence, the wall's ROSTER interval. The
	// coder roster is the operator's live view of his sessions, so it publishes
	// at 1 s (the socket read is one bounded request); MaxStatusAge scales with
	// it so a dead publisher still reads stale within a few beats, not frozen.
	PublishEvery = 1 * time.Second
	// MaxStatusAge is the oldest file the wall accepts: inside the wall's
	// WARN window, so a dead publisher reads stale instead of frozen.
	MaxStatusAge = 10 * time.Second

	statusVersion  = 1
	maxStatusBytes = 1 << 20
)

// StatusPath resolves the status file (MG3_SHADOW_ROSTER_STATUS overrides).
func StatusPath() string {
	if p := os.Getenv("MG3_SHADOW_ROSTER_STATUS"); p != "" {
		return p
	}
	return DefaultStatusPath
}

// statusFile is the file's closed shape.
type statusFile struct {
	Version int `json:"version"`
	Snapshot
}

// WriteStatus publishes one sample atomically: a reader sees the old file or
// the new one, never half of either. It provisions the handoff dir when it is
// missing (setgid + group mg3, so the wall's mg3 account reads what the
// operator's account writes); an existing dir is left untouched, so a
// pre-provisioned dir (the disk handoff's ACL setup) keeps its own permissions.
func WriteStatus(path string, s *Snapshot) error {
	body, err := json.Marshal(statusFile{Version: statusVersion, Snapshot: *s})
	if err != nil {
		return err
	}
	if err := EnsureHandoffDir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".status-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// The file must carry the wall's read group even when the dir lost its
	// setgid bit before this file was created (the 2026-12-08 tmpfs bug: a
	// setgid-less dir made every file operator:operator, and the wall read "permission
	// denied"). chgrpWall points the file at the wall's group without root.
	chgrpWall(tmp.Name())
	return os.Rename(tmp.Name(), path)
}

// EnsureHandoffDir creates the publisher's handoff dir when it is missing:
// setgid 2750 with group mg3, the group the wall (User=mg3) reads by.
// The operator account is a mg3 member, so chgrp succeeds without root. An
// existing dir is re-setgid when it lost the bit (files then inherit the group
// again); its group is left as-is, so a pre-provisioned dir keeps its own.
func EnsureHandoffDir(dir string) error {
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		if fi.Mode()&os.ModeSetgid == 0 {
			_ = os.Chmod(dir, fi.Mode().Perm()|os.ModeSetgid)
		}
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(dir, 0o2750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// Setgid alone inherits the CREATING account's group (operator), not mg3;
	// chgrp makes the wall's group the reader, and setgid makes every file the
	// publisher create inside inherit it. Both are set explicitly: Mkdir's mode
	// bits can be masked by a umask, so Chmod re-asserts setgid+2750.
	if g, err := user.LookupGroup("mg3"); err == nil {
		if gid, err2 := strconv.Atoi(g.Gid); err2 == nil {
			_ = os.Chown(dir, -1, gid)
		}
	}
	_ = os.Chmod(dir, 0o2750)
	return nil
}

// chgrpWall points one file at the wall's read group. Setgid on the dir
// covers files created inside it, but a file renamed from a pre-setgid era, or
// a dir that lost the bit once, keeps the old group; this repairs the file the
// wall must read. Best-effort: the operator account is a mg3 member, so the
// chgrp succeeds without root, and a failure leaves the file as the dir's rules
// made it (the wall then reports the roster stale, not a publish failure).
func chgrpWall(path string) {
	if g, err := user.LookupGroup("mg3"); err == nil {
		if gid, err2 := strconv.Atoi(g.Gid); err2 == nil {
			_ = os.Chown(path, -1, gid)
		}
	}
}

// Reader is the wall's side of the status file.
type Reader struct {
	Path string
	Now  func() time.Time
}

// NewReader returns the live reader.
func NewReader() *Reader { return &Reader{Path: StatusPath(), Now: time.Now} }

// Fetch reads the published roster. A missing, malformed or aged file is a
// typed error: the pane goes stale rather than showing a dead roster as live.
func (r *Reader) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "read status", Err: err}
	}
	f, err := os.Open(r.Path)
	if err != nil {
		return nil, &Error{Kind: KindUnavailable, Op: "read status", Err: err}
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxStatusBytes+1))
	if err != nil {
		return nil, &Error{Kind: KindUnavailable, Op: "read status", Err: err}
	}
	if len(body) > maxStatusBytes {
		return nil, &Error{Kind: KindTooLarge, Op: "read status", Err: errors.New("status exceeds cap")}
	}
	var st statusFile
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, &Error{Kind: KindProtocol, Op: "read status", Err: err}
	}
	if st.Version != statusVersion {
		return nil, &Error{Kind: KindProtocol, Op: "read status",
			Err: fmt.Errorf("status version %d, want %d", st.Version, statusVersion)}
	}
	if age := r.Now().Sub(st.At); age > MaxStatusAge {
		return nil, &Error{Kind: KindStale, Op: "read status",
			Err: fmt.Errorf("published %s ago", age.Round(time.Second))}
	}
	return &st.Snapshot, nil
}
