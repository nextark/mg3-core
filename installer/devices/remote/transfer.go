package remote

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The transfer/publish integrity primitive (one installer-owned library):
// a pinned local whole-file sha256,
// the exact remote size, five distributed 1MiB range-hash matches BEFORE the
// rename publish, and a post-publish whole-file digest. The staging name is
// task-owned (…​.partial); a failure never publishes and always cleans its
// staging file.

// MinPublishSize is the smallest artifact Publish will range-check: the five
// distributed 1MiB ranges must fit. Smaller artifacts travel inside the
// bundle (manifest-pinned) instead.
const MinPublishSize = 5 << 20

// RangeLength is each distributed range-hash check's window.
const RangeLength = 1 << 20

// RangeCheck is one pre-publish distributed range-hash match.
type RangeCheck struct {
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	Sha256 string `json:"sha256"`
}

// PublishReceipt records what was proven for one published artifact. Every
// phase is evidence, not intention.
type PublishReceipt struct {
	Final          string       `json:"final"`
	Size           int64        `json:"size"`
	WholeSHA256    string       `json:"whole_sha256"`
	RangeChecks    []RangeCheck `json:"range_checks"`
	PostPublishSHA string       `json:"post_publish_sha256"`
}

// Remote is the transfer channel's file half. The library owns the integrity
// phases; the channel owns bytes. Link must NOT overwrite an existing
// destination (the reviewed transport's hard-link publish — "a hard link
// publishes without overwriting a concurrent destination").
type Remote interface {
	// Put stages the exact bytes of r at path (the task-owned partial name).
	Put(path string, r io.Reader) error
	// Size returns the byte count of path.
	Size(path string) (int64, error)
	// ReadRange returns n bytes of path at off.
	ReadRange(path string, off, n int64) ([]byte, error)
	// Open streams the whole file at path.
	Open(path string) (io.ReadCloser, error)
	// Link publishes staging under final without overwriting final.
	Link(staging, final string) error
	// Remove deletes path; a missing path is not an error.
	Remove(path string) error
}

// RangeOffsets returns the five distributed 1MiB offsets over a file of size
// bytes: head, quarter, mid, three-quarter, tail. size must be >=
// MinPublishSize.
func RangeOffsets(size int64) ([]int64, error) {
	if size < MinPublishSize {
		return nil, fmt.Errorf("artifact size %d is below the publish minimum %d", size, MinPublishSize)
	}
	span := size - RangeLength
	out := make([]int64, 5)
	for i := range out {
		out[i] = span * int64(i) / 4
	}
	return out, nil
}

// Publish verifies and publishes one artifact:
//
//  1. the local whole-file sha256 equals wantSHA (BY NAME on mismatch),
//  2. the bytes are staged under the task-owned partial name,
//  3. the remote size equals the local size exactly,
//  4. five distributed 1MiB range hashes match the local blocks,
//  5. the final name is published without overwriting a concurrent
//     destination,
//  6. the published file's post-publish whole-file digest equals wantSHA.
//
// A failure before step 5 removes the staging file and publishes nothing; a
// failure in step 6 removes the published name (it is ours — Link refused to
// shadow anyone) and reports the mismatch.
func Publish(ctx context.Context, remote Remote, localPath, staging, final, wantSHA string) (PublishReceipt, error) {
	_ = ctx
	localSHA, size, err := hashLocal(localPath)
	if err != nil {
		return PublishReceipt{}, err
	}
	if localSHA != wantSHA {
		return PublishReceipt{}, fmt.Errorf("artifact %s: local whole-file sha256 mismatch: got %s want %s", localPath, localSHA, wantSHA)
	}
	if _, err := RangeOffsets(size); err != nil {
		return PublishReceipt{}, fmt.Errorf("artifact %s: %w", localPath, err)
	}
	src, err := os.Open(localPath)
	if err != nil {
		return PublishReceipt{}, fmt.Errorf("artifact %s: %w", localPath, err)
	}
	err = remote.Put(staging, src)
	src.Close()
	if err != nil {
		return PublishReceipt{}, fmt.Errorf("stage %s: %w", staging, err)
	}
	fail := func(err error) (PublishReceipt, error) {
		_ = remote.Remove(staging)
		return PublishReceipt{}, err
	}
	remoteSize, err := remote.Size(staging)
	if err != nil {
		return fail(fmt.Errorf("stage %s: %w", staging, err))
	}
	if remoteSize != size {
		return fail(fmt.Errorf("stage %s: remote size %d does not match the pinned size %d", staging, remoteSize, size))
	}
	offsets, _ := RangeOffsets(size)
	checks := make([]RangeCheck, 0, len(offsets))
	for _, off := range offsets {
		localBlock, err := readLocalRange(localPath, off, RangeLength)
		if err != nil {
			return fail(fmt.Errorf("artifact %s: %w", localPath, err))
		}
		remoteBlock, err := remote.ReadRange(staging, off, RangeLength)
		if err != nil {
			return fail(fmt.Errorf("stage %s: %w", staging, err))
		}
		localSum := sha256Hex(localBlock)
		if len(remoteBlock) != RangeLength || sha256Hex(remoteBlock) != localSum {
			return fail(fmt.Errorf("stage %s: range hash mismatch at offset %d", staging, off))
		}
		checks = append(checks, RangeCheck{Offset: off, Length: RangeLength, Sha256: localSum})
	}
	if err := remote.Link(staging, final); err != nil {
		return fail(fmt.Errorf("publish %s: %w", final, err))
	}
	published, err := remote.Open(final)
	if err != nil {
		return PublishReceipt{}, fmt.Errorf("post-publish %s: %w", final, err)
	}
	post, err := DigestStream(published)
	published.Close()
	if err != nil {
		return PublishReceipt{}, fmt.Errorf("post-publish %s: %w", final, err)
	}
	if post != wantSHA {
		_ = remote.Remove(final)
		return PublishReceipt{}, fmt.Errorf("post-publish %s: whole-file sha256 mismatch: got %s want %s", final, post, wantSHA)
	}
	_ = remote.Remove(staging)
	return PublishReceipt{
		Final:          final,
		Size:           size,
		WholeSHA256:    localSHA,
		RangeChecks:    checks,
		PostPublishSHA: post,
	}, nil
}

func hashLocal(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("artifact %s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", 0, fmt.Errorf("artifact %s: %w", path, err)
	}
	sum, err := DigestStream(f)
	if err != nil {
		return "", 0, fmt.Errorf("artifact %s: %w", path, err)
	}
	return sum, st.Size(), nil
}

func readLocalRange(path string, off, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:read], nil
}

// LocalRemote is a same-filesystem Remote over a root directory: the staging
// shape of a real transfer and the test double for the integrity phases
// (Link is os.Link — publish refuses to overwrite). Paths are relative to the
// root and must stay inside it.
type LocalRemote struct {
	Root string
}

func (l LocalRemote) resolve(path string) (string, error) {
	clean := filepath.Clean("/" + path) // force absolute semantics
	full := filepath.Join(l.Root, clean)
	if !strings.HasPrefix(full, filepath.Clean(l.Root)+string(os.PathSeparator)) {
		return "", fmt.Errorf("remote path %q escapes the root", path)
	}
	return full, nil
}

// Put stages r at path.
func (l LocalRemote) Put(path string, r io.Reader) error {
	full, err := l.resolve(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	f, err := os.Create(full)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Size returns path's byte count.
func (l LocalRemote) Size(path string) (int64, error) {
	full, err := l.resolve(path)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// ReadRange returns n bytes at off.
func (l LocalRemote) ReadRange(path string, off, n int64) ([]byte, error) {
	full, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:read], nil
}

// Open streams the whole file.
func (l LocalRemote) Open(path string) (io.ReadCloser, error) {
	full, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	return os.Open(full)
}

// Link publishes staging as final without overwriting final.
func (l LocalRemote) Link(staging, final string) error {
	src, err := l.resolve(staging)
	if err != nil {
		return err
	}
	dst, err := l.resolve(final)
	if err != nil {
		return err
	}
	return os.Link(src, dst)
}

// Remove deletes path; a missing path is fine.
func (l LocalRemote) Remove(path string) error {
	full, err := l.resolve(path)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
