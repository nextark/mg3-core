package console

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// eventLog records ordered fake-server and fake-sleep events so tests can
// assert cross-side sequencing (e.g. the 5s exit sleep lands after the
// listing that observes the quit file consumed).
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(ev string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ev)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) indexOf(ev string) int {
	for i, e := range l.snapshot() {
		if e == ev {
			return i
		}
	}
	return -1
}

// fakeClock implements the Control's now/sleep seams: sleeps are recorded and
// advance the clock, so bounded polls terminate instantly and testably.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	log    *eventLog
	sleeps []time.Duration
}

func newFakeClock(log *eventLog) *fakeClock {
	return &fakeClock{t: time.Unix(1700000000, 0), log: log}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) sleep(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	if c.log != nil {
		c.log.add(fmt.Sprintf("sleep:%s", d))
	}
}

func (c *fakeClock) recorded() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// fakeFTP is a minimal local synthetic FTP server (the RFC 959 subset the
// client speaks: USER/TYPE/PASV/LIST/STOR/DELE). Each LIST serves the next
// names slice from lists (the last entry repeats). It renders one strict
// listing line per name and records every transfer and DELE.
type fakeFTP struct {
	ln       net.Listener
	log      *eventLog
	mu       sync.Mutex
	lists    [][]string
	listN    int
	stored   map[string]string
	deled    []string
	deleCode int // reply code for DELE; 0 means 250
	retrCode int // reply code for RETR of a KNOWN file; 0 means 226 (a missing file is always 550)
}

func newFakeFTP(t *testing.T, log *eventLog, lists ...[]string) *fakeFTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFTP{ln: ln, log: log, lists: lists, stored: map[string]string{}}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeFTP) port() int {
	return f.ln.Addr().(*net.TCPAddr).Port
}

func (f *fakeFTP) deledPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deled...)
}

func (f *fakeFTP) storedBody(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[path]
}

func (f *fakeFTP) setDeleCode(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleCode = code
}

// seedFile places a readable file in the fake helper's storage (RETR serves
// it) and setRetrCode forces a failure reply for a known file.
func (f *fakeFTP) seedFile(path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stored[path] = body
}

func (f *fakeFTP) setRetrCode(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retrCode = code
}

func (f *fakeFTP) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.serveConn(conn)
	}
}

func (f *fakeFTP) serveConn(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	reply := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
	reply("220 fake FTP ready")
	var dataLn net.Listener
	defer func() {
		if dataLn != nil {
			_ = dataLn.Close()
		}
	}()
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(strings.TrimRight(line, "\r\n"))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "USER":
			reply("230 anonymous ok")
		case "TYPE":
			reply("200 type ok")
		case "PASV":
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				reply("425 cannot open data connection")
				return
			}
			dataLn = ln
			port := ln.Addr().(*net.TCPAddr).Port
			reply(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port>>8, port&0xff))
		case "LIST":
			ordinal, names, quit := f.nextListing()
			if f.log != nil {
				f.log.add(fmt.Sprintf("list:%d:quit=%v", ordinal, quit))
			}
			reply("150 here comes the listing")
			data, err := acceptData(dataLn)
			if err != nil {
				reply("425 cannot open data connection")
				return
			}
			for _, n := range names {
				fmt.Fprintf(data, "-rw-r--r-- 1 owner group 5 Jan  1 00:00 %s\r\n", n)
			}
			_ = data.Close()
			reply("226 transfer complete")
		case "RETR":
			path := ""
			if len(fields) > 1 {
				path = fields[1]
			}
			f.mu.Lock()
			body, known := f.stored[path]
			code := f.retrCode
			f.mu.Unlock()
			if f.log != nil {
				f.log.add("retr:" + path)
			}
			if !known || code != 0 {
				if code == 0 {
					code = 550
				}
				reply(fmt.Sprintf("%d cannot open %s", code, path))
				continue
			}
			reply("150 here comes the file")
			data, err := acceptData(dataLn)
			if err != nil {
				reply("425 cannot open data connection")
				return
			}
			_, _ = data.Write([]byte(body))
			_ = data.Close()
			reply("226 transfer complete")
		case "STOR":
			path := ""
			if len(fields) > 1 {
				path = fields[1]
			}
			reply("150 ready to store")
			data, err := acceptData(dataLn)
			if err != nil {
				reply("425 cannot open data connection")
				return
			}
			body, _ := io.ReadAll(data)
			_ = data.Close()
			f.mu.Lock()
			f.stored[path] = string(body)
			f.mu.Unlock()
			if f.log != nil {
				f.log.add("stor:" + path)
			}
			reply("226 transfer complete")
		case "DELE":
			path := ""
			if len(fields) > 1 {
				path = fields[1]
			}
			f.mu.Lock()
			f.deled = append(f.deled, path)
			code := f.deleCode
			f.mu.Unlock()
			if f.log != nil {
				f.log.add("dele:" + path)
			}
			if code == 0 {
				code = 250
			}
			reply(fmt.Sprintf("%d delete result", code))
		default:
			reply("502 command not implemented")
		}
	}
}

func (f *fakeFTP) nextListing() (int, []string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ordinal := f.listN
	f.listN++
	var names []string
	if len(f.lists) > 0 {
		idx := ordinal
		if idx >= len(f.lists) {
			idx = len(f.lists) - 1
		}
		names = f.lists[idx]
	}
	quit := false
	for _, n := range names {
		if n == "quit" {
			quit = true
		}
	}
	return ordinal, names, quit
}

func acceptData(ln net.Listener) (net.Conn, error) {
	if ln == nil {
		return nil, io.ErrUnexpectedEOF
	}
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(5 * time.Second))
	}
	return ln.Accept()
}
