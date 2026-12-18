package main

import (
	"bytes"
	"log"
	"os"
	"syscall"
	"unsafe"
)

// The wall owns one virtual terminal (operator 2026-11-24: Ctrl+Alt+F2/F3
// must reach a console). The GPU backend holds the KMS CRTC as DRM master and
// never sees a VT switch, so without this the wall keeps scanning out over
// whatever VT the operator switched to. The kernel sysfs_notify()s
// /sys/class/tty/tty0/active on every switch (what logind waits on); the wall
// releases the display when its VT is left and takes it back on return.

const vtActivePath = "/sys/class/tty/tty0/active"

// watchVT sends the active VT name now and after every switch. It stops
// (closing the channel) only if the sysfs attribute cannot be read or polled,
// which the caller logs: the wall then simply keeps the display, as before.
func watchVT() <-chan string {
	ch := make(chan string, 1)
	f, err := os.Open(vtActivePath)
	if err != nil {
		log.Printf("vt: %v (VT switching will not release the display)", err)
		close(ch)
		return ch
	}
	go func() {
		defer close(ch)
		defer f.Close()
		buf := make([]byte, 32)
		last := ""
		for {
			n, err := f.ReadAt(buf, 0)
			if n == 0 && err != nil {
				log.Printf("vt: read %s: %v (VT switching will not release the display)", vtActivePath, err)
				return
			}
			if vt := string(bytes.TrimSpace(buf[:n])); vt != last {
				last = vt
				ch <- vt
			}
			if err := pollPri(f.Fd()); err != nil {
				log.Printf("vt: poll %s: %v (VT switching will not release the display)", vtActivePath, err)
				return
			}
		}
	}()
	return ch
}

// pollPri blocks until a sysfs attribute is notified (POLLPRI|POLLERR).
func pollPri(fd uintptr) error {
	const pollPRI, pollERR = 0x2, 0x8
	pfd := struct {
		fd      int32
		events  int16
		revents int16
	}{fd: int32(fd), events: pollPRI | pollERR}
	for {
		_, _, e := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&pfd)), 1, ^uintptr(0)) // timeout -1
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return e
		}
		return nil
	}
}
