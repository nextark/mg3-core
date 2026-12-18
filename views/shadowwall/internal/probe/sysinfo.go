package probe

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SysInfo reads the kernel's own counters: /proc/loadavg, /proc/meminfo and
// /proc/stat (CPU% as a delta between ticks). ProcRoot is injectable so
// tests run against synthetic fixtures, never live /proc reads.
type SysInfo struct {
	ProcRoot string        // default "/proc"
	Every    time.Duration // default 2s
	Now      func() time.Time

	mu        sync.Mutex
	havePrev  bool
	prevTotal uint64
	prevBusy  uint64
}

// NewSysInfo returns the sample probe: live /proc, 2 s interval.
func NewSysInfo() *SysInfo {
	return &SysInfo{ProcRoot: "/proc", Every: 2 * time.Second, Now: time.Now}
}

// ID implements Probe.
func (s *SysInfo) ID() string { return "sys" }

// Interval implements Probe.
func (s *SysInfo) Interval() time.Duration {
	if s.Every <= 0 {
		return 2 * time.Second
	}
	return s.Every
}

// Collect implements Probe. All three counters are read per call; any
// failure returns an error (the source goes stale) and no partial signals.
func (s *SysInfo) Collect(ctx context.Context) ([]Signal, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := s.ProcRoot
	if root == "" {
		root = "/proc"
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}

	l1, l5, l15, err := parseLoadAvg(readFile(root + "/loadavg"))
	if err != nil {
		return nil, err
	}
	totalKB, availKB, err := parseMemInfo(readFile(root + "/meminfo"))
	if err != nil {
		return nil, err
	}
	total, busy, err := parseStatCPU(readFile(root + "/stat"))
	if err != nil {
		return nil, err
	}

	sigs := []Signal{
		{Name: SignalLoad1, Value: l1, At: now},
		{Name: SignalLoad5, Value: l5, At: now},
		{Name: SignalLoad15, Value: l15, At: now},
		{Name: SignalMemTotalBytes, Value: float64(totalKB) * 1024, At: now},
		{Name: SignalMemAvailBytes, Value: float64(availKB) * 1024, At: now},
		{Name: SignalMemUsedBytes, Value: float64(totalKB-availKB) * 1024, At: now},
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.havePrev && total > s.prevTotal {
		pct := 100 * float64(busy-s.prevBusy) / float64(total-s.prevTotal)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		sigs = append(sigs, Signal{Name: SignalCPUPct, Value: pct, At: now})
	}
	s.prevTotal, s.prevBusy, s.havePrev = total, busy, true
	return sigs, nil
}

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// parseLoadAvg parses "0.42 0.31 0.22 1/731 12345" into the three averages.
func parseLoadAvg(content string, err error) (float64, float64, float64, error) {
	if err != nil {
		return 0, 0, 0, fmt.Errorf("loadavg: %w", err)
	}
	f := strings.Fields(content)
	if len(f) < 3 {
		return 0, 0, 0, fmt.Errorf("loadavg: want 3 fields, got %d", len(f))
	}
	out := [3]float64{}
	for i := 0; i < 3; i++ {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("loadavg: field %d: %w", i, err)
		}
		out[i] = v
	}
	return out[0], out[1], out[2], nil
}

// parseMemInfo extracts MemTotal and MemAvailable (kB). Used = Total-Avail.
func parseMemInfo(content string, err error) (uint64, uint64, error) {
	if err != nil {
		return 0, 0, fmt.Errorf("meminfo: %w", err)
	}
	var total, avail uint64
	for _, line := range strings.Split(content, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue // tolerate odd lines rather than failing the sample
		}
		switch name {
		case "MemTotal":
			total = v
		case "MemAvailable":
			avail = v
		}
	}
	if total == 0 {
		return 0, 0, fmt.Errorf("meminfo: MemTotal missing or zero")
	}
	if avail == 0 {
		return 0, 0, fmt.Errorf("meminfo: MemAvailable missing or zero")
	}
	if avail > total {
		return 0, 0, fmt.Errorf("meminfo: MemAvailable %d exceeds MemTotal %d", avail, total)
	}
	return total, avail, nil
}

// parseStatCPU reads the aggregate "cpu" line of /proc/stat and returns
// total and busy jiffies (busy = total - idle - iowait).
func parseStatCPU(content string, err error) (uint64, uint64, error) {
	if err != nil {
		return 0, 0, fmt.Errorf("stat: %w", err)
	}
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		f := strings.Fields(line)
		// cpu user nice system idle iowait irq softirq steal [guest guest_nice]
		if len(f) < 5 {
			return 0, 0, fmt.Errorf("stat: cpu line has %d fields, want >= 4", len(f)-1)
		}
		var vals [8]uint64
		for i := 1; i < len(f) && i <= 8; i++ {
			v, err := strconv.ParseUint(f[i], 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("stat: cpu field %d: %w", i, err)
			}
			vals[i-1] = v
		}
		total := vals[0] + vals[1] + vals[2] + vals[3] + vals[4] + vals[5] + vals[6] + vals[7]
		idleAll := vals[3] + vals[4]
		return total, total - idleAll, nil
	}
	return 0, 0, fmt.Errorf("stat: no aggregate cpu line")
}
