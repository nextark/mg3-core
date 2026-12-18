// Package gpumon reads NVIDIA GPU telemetry for the shadow-wall: it runs
// `nvidia-smi -q -x` (one bounded sample per Fetch) and parses the XML into
// typed per-GPU records — index, name, util%, VRAM used/total, temperature,
// power draw and the compute process list with per-PID used memory.
//
// It is self-contained and read-only: no wall-schema types, no state store.
// Occupant labelling (PID -> human label) lives in classify.go.
package gpumon

import (
	"context"
	"encoding/xml"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindCommandFailed: nvidia-smi exited non-zero or could not run.
	KindCommandFailed ErrorKind = "command_failed"
	// KindTimeout: the bounded fetch ran out of time.
	KindTimeout ErrorKind = "timeout"
	// KindMalformed: the sample was not parseable nvidia-smi XML.
	KindMalformed ErrorKind = "malformed"
)

// Error is a typed gpumon failure. Kind is stable for callers; Err carries
// the underlying cause for errors.Is/As.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "gpumon: " + e.Op + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "gpumon: " + e.Op + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Process is one compute process holding GPU memory.
type Process struct {
	PID        int
	Name       string // basename of the reported process name
	Type       string // "C", "G", "C+G" when the driver reports it
	UsedMemMiB *int64 // nil when the driver reports [N/A]
}

// GPU is one sampled device. Nullable metrics stay nil when the driver
// reports N/A / Not Supported; callers must not treat nil as zero.
type GPU struct {
	Index       int
	Name        string
	UUID        string
	PCIBusID    string
	UtilPct     *float64
	MemUsedMiB  *int64
	MemTotalMiB *int64
	TempC       *int64
	PowerDrawW  *float64
	// ProcessesKnown is false when the driver's <processes> block was
	// N/A (process inventory unavailable on this driver/handle).
	ProcessesKnown bool
	Processes      []Process // sorted by used memory, heaviest first
}

// Snapshot is one `nvidia-smi -q -x` sample.
type Snapshot struct {
	At   time.Time
	GPUs []GPU
}

// Runner executes a command and returns its stdout. Injectable for tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Collector samples GPU telemetry. Zero value is not usable; call New.
type Collector struct {
	// Command is the argv to run; default {"nvidia-smi", "-q", "-x"}.
	Command []string
	// Run executes Command; default runs it via exec.CommandContext.
	Run Runner
	// Timeout bounds one Fetch; default 2s (the old wall's sample budget).
	Timeout time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
}

// New returns a live collector: `nvidia-smi -q -x`, 2 s bound.
func New() *Collector {
	return &Collector{
		Command: []string{"nvidia-smi", "-q", "-x"},
		Timeout: 2 * time.Second,
		Now:     time.Now,
	}
}

// Fetch runs one bounded sample and parses it. A command failure or
// malformed XML returns a typed *Error and a nil snapshot; it never panics.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := c.Command
	if len(cmd) == 0 {
		cmd = []string{"nvidia-smi", "-q", "-x"}
	}
	run := c.Run
	if run == nil {
		run = defaultRunner
	}
	raw, err := run(ctx, cmd[0], cmd[1:]...)
	if err != nil {
		kind := KindCommandFailed
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kind = KindTimeout
		}
		return nil, &Error{Kind: kind, Op: "run nvidia-smi", Err: err}
	}

	snap, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	snap.At = now
	return snap, nil
}

func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// Parse turns one `nvidia-smi -q -x` document into a Snapshot. Garbage input
// returns a KindMalformed *Error; it never panics.
func Parse(raw []byte) (*Snapshot, error) {
	var doc struct {
		GPUs []gpuXML `xml:"gpu"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, &Error{Kind: KindMalformed, Op: "parse nvidia-smi xml", Err: err}
	}
	snap := &Snapshot{GPUs: make([]GPU, 0, len(doc.GPUs))}
	for ordinal, node := range doc.GPUs {
		g := GPU{
			Name:      firstText(node.ProductName),
			UUID:      firstText(node.UUID),
			PCIBusID:  firstText(node.PCI.PCIBusID),
			Processes: nil,
		}
		if idx := firstInt(node.MinorNumber); idx != nil {
			g.Index = int(*idx)
		} else {
			g.Index = ordinal
		}
		if g.PCIBusID == "" {
			g.PCIBusID = node.ID
		}
		g.UtilPct = firstFloat(node.Utilization.GPUUtil)
		g.MemUsedMiB = firstInt(node.FBMemoryUsage.Used)
		g.MemTotalMiB = firstInt(node.FBMemoryUsage.Total)
		g.TempC = firstInt(node.Temperature.GPUTemp)
		g.PowerDrawW = firstFloat(firstText(node.PowerReadings.PowerDraw, node.PowerReadings.InstantPowerDraw))

		procBlock := node.Processes
		// The driver writes a literal "N/A" when the process inventory is
		// unavailable; anything else (including empty) counts as known.
		g.ProcessesKnown = procBlock != nil && strings.ToUpper(strings.TrimSpace(procBlock.Raw)) != "N/A"
		if g.ProcessesKnown {
			for _, p := range procBlock.Info {
				pid := firstInt(p.PID)
				if pid == nil {
					continue
				}
				mem := firstInt(firstText(p.UsedMemory, p.UsedGPUMemory))
				g.Processes = append(g.Processes, Process{
					PID:        int(*pid),
					Name:       baseName(firstText(p.ProcessName)),
					Type:       firstText(p.Type),
					UsedMemMiB: mem,
				})
			}
			sortProcesses(g.Processes)
		}
		snap.GPUs = append(snap.GPUs, g)
	}
	sortGPUs(snap.GPUs)
	return snap, nil
}

func sortProcesses(ps []Process) {
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0 && procMem(ps[j]) > procMem(ps[j-1]); j-- {
			ps[j], ps[j-1] = ps[j-1], ps[j]
		}
	}
}

func procMem(p Process) int64 {
	if p.UsedMemMiB == nil {
		return -1
	}
	return *p.UsedMemMiB
}

func sortGPUs(gs []GPU) {
	for i := 1; i < len(gs); i++ {
		for j := i; j > 0 && gs[j].Index < gs[j-1].Index; j-- {
			gs[j], gs[j-1] = gs[j-1], gs[j]
		}
	}
}

// --- XML shapes (nvidia-smi -q -x) ---

type gpuXML struct {
	ID          string `xml:"id,attr"`
	ProductName string `xml:"product_name"`
	UUID        string `xml:"uuid"`
	MinorNumber string `xml:"minor_number"`
	PCI         struct {
		PCIBusID string `xml:"pci_bus_id"`
	} `xml:"pci"`
	Utilization struct {
		GPUUtil    string `xml:"gpu_util"`
		MemoryUtil string `xml:"memory_util"`
	} `xml:"utilization"`
	FBMemoryUsage struct {
		Used  string `xml:"used"`
		Total string `xml:"total"`
	} `xml:"fb_memory_usage"`
	Temperature struct {
		GPUTemp string `xml:"gpu_temp"`
	} `xml:"temperature"`
	PowerReadings struct {
		PowerDraw        string `xml:"power_draw"`
		InstantPowerDraw string `xml:"instant_power_draw"`
	} `xml:"gpu_power_readings"`
	Processes *struct {
		Raw  string `xml:",chardata"`
		Info []struct {
			PID           string `xml:"pid"`
			ProcessName   string `xml:"process_name"`
			Type          string `xml:"type"`
			UsedMemory    string `xml:"used_memory"`
			UsedGPUMemory string `xml:"used_gpu_memory"`
		} `xml:"process_info"`
	} `xml:"processes"`
}

// --- small parsers, N/A-tolerant like the old wall ---

// firstText returns the first non-empty, non-N/A candidate.
func firstText(values ...string) string {
	for _, v := range values {
		if !isNA(v) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isNA(v string) bool {
	u := strings.TrimSpace(v)
	if u == "" {
		return true
	}
	up := strings.ToUpper(u)
	return up == "N/A" || up == "[N/A]" || up == "NOT SUPPORTED" || up == "[NOT SUPPORTED]"
}

// firstInt parses the first integer in the value (tolerating "42 C",
// "[123 MiB]", thousands commas); nil for N/A or unparsable.
func firstInt(v string) *int64 {
	n := firstNumber(v)
	if n == nil {
		return nil
	}
	i := int64(*n)
	return &i
}

// firstFloat parses the first number in the value; nil for N/A/unparsable.
func firstFloat(v string) *float64 {
	return firstNumber(v)
}

func firstNumber(v string) *float64 {
	s := strings.TrimSpace(v)
	if isNA(s) {
		return nil
	}
	s = strings.ReplaceAll(s, ",", "")
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			start = i
			break
		}
		if (s[i] == '-' || s[i] == '+') && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	end := start
	dot := false
	for end < len(s) {
		c := s[end]
		if c >= '0' && c <= '9' {
			end++
			continue
		}
		if c == '.' && !dot {
			dot = true
			end++
			continue
		}
		break
	}
	f, err := strconv.ParseFloat(s[start:end], 64)
	if err != nil {
		return nil
	}
	return &f
}

func baseName(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[i+1:]
	}
	return p
}
