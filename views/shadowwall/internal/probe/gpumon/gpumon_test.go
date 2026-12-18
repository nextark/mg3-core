package gpumon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const fixtureXML = `<?xml version="1.0"?>
<!DOCTYPE nvidia_smi_log SYSTEM "nvsmi_device_v11.dtd">
<nvidia_smi_log>
  <gpu id="00000000:01:00.0">
    <product_name>NVIDIA GeForce RTX card-a</product_name>
    <uuid>GPU-aaaa1111-2222-3333-4444-555566667777</uuid>
    <minor_number>0</minor_number>
    <pci><pci_bus_id>00000000:01:00.0</pci_bus_id></pci>
    <utilization>
      <gpu_util>37 %</gpu_util>
      <memory_util>5 %</memory_util>
    </utilization>
    <fb_memory_usage>
      <used>1234 MiB</used>
      <total>32607 MiB</total>
    </fb_memory_usage>
    <temperature>
      <gpu_temp>44 C</gpu_temp>
    </temperature>
    <gpu_power_readings>
      <power_draw>121.50 W</power_draw>
    </gpu_power_readings>
    <processes>
      <process_info>
        <pid>1234</pid>
        <type>C</type>
        <process_name>/usr/bin/python3 /opt/field/bin/field-webui.py</process_name>
        <used_memory>2048 MiB</used_memory>
      </process_info>
      <process_info>
        <pid>4321</pid>
        <type>C</type>
        <process_name>/usr/bin/llama-server</process_name>
        <used_memory>18000 MiB</used_memory>
      </process_info>
    </processes>
  </gpu>
  <gpu id="00000000:72:00.0">
    <product_name>NVIDIA GeForce RTX card-b</product_name>
    <uuid>GPU-bbbb1111-2222-3333-4444-555566667777</uuid>
    <minor_number>1</minor_number>
    <pci><pci_bus_id>00000000:72:00.0</pci_bus_id></pci>
    <utilization>
      <gpu_util>[N/A]</gpu_util>
      <memory_util>[N/A]</memory_util>
    </utilization>
    <fb_memory_usage>
      <used>0 MiB</used>
      <total>24564 MiB</total>
    </fb_memory_usage>
    <temperature>
      <gpu_temp>[N/A]</gpu_temp>
    </temperature>
    <gpu_power_readings>
      <power_draw>[Not Supported]</power_draw>
    </gpu_power_readings>
    <processes>N/A</processes>
  </gpu>
</nvidia_smi_log>
`

func TestParseNormal(t *testing.T) {
	snap, err := Parse([]byte(fixtureXML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(snap.GPUs) != 2 {
		t.Fatalf("GPUs = %d, want 2", len(snap.GPUs))
	}
	g0 := snap.GPUs[0]
	if g0.Index != 0 || g0.Name != "NVIDIA GeForce RTX card-a" {
		t.Errorf("gpu0 identity: index=%d name=%q", g0.Index, g0.Name)
	}
	if g0.UtilPct == nil || *g0.UtilPct != 37 {
		t.Errorf("gpu0 util = %v, want 37", g0.UtilPct)
	}
	if g0.MemUsedMiB == nil || *g0.MemUsedMiB != 1234 || g0.MemTotalMiB == nil || *g0.MemTotalMiB != 32607 {
		t.Errorf("gpu0 mem = %v/%v", g0.MemUsedMiB, g0.MemTotalMiB)
	}
	if g0.TempC == nil || *g0.TempC != 44 {
		t.Errorf("gpu0 temp = %v, want 44", g0.TempC)
	}
	if g0.PowerDrawW == nil || *g0.PowerDrawW != 121.5 {
		t.Errorf("gpu0 power = %v, want 121.5", g0.PowerDrawW)
	}
	if !g0.ProcessesKnown || len(g0.Processes) != 2 {
		t.Fatalf("gpu0 processes = %v known=%v", g0.Processes, g0.ProcessesKnown)
	}
	// Sorted heaviest first.
	if g0.Processes[0].PID != 4321 || g0.Processes[0].UsedMemMiB == nil || *g0.Processes[0].UsedMemMiB != 18000 {
		t.Errorf("heaviest process = %+v", g0.Processes[0])
	}
	if g0.Processes[0].Name != "llama-server" {
		t.Errorf("process name = %q, want llama-server", g0.Processes[0].Name)
	}

	g1 := snap.GPUs[1]
	if g1.Index != 1 {
		t.Errorf("gpu1 index = %d, want 1", g1.Index)
	}
	if g1.UtilPct != nil || g1.TempC != nil || g1.PowerDrawW != nil {
		t.Errorf("gpu1 N/A metrics must stay nil: util=%v temp=%v power=%v", g1.UtilPct, g1.TempC, g1.PowerDrawW)
	}
	if g1.ProcessesKnown {
		t.Error("gpu1 processes must be unknown (driver reported N/A)")
	}
	if g1.MemUsedMiB == nil || *g1.MemUsedMiB != 0 {
		t.Errorf("gpu1 mem used = %v, want 0", g1.MemUsedMiB)
	}
}

func TestParseEmptyValid(t *testing.T) {
	// A well-formed document with no devices is a valid empty sample.
	snap, err := Parse([]byte(`<?xml version="1.0"?><nvidia_smi_log></nvidia_smi_log>`))
	if err != nil {
		t.Fatalf("Parse empty: %v", err)
	}
	if len(snap.GPUs) != 0 {
		t.Errorf("GPUs = %d, want 0", len(snap.GPUs))
	}
}

func TestParseMalformed(t *testing.T) {
	for name, raw := range map[string]string{
		"garbage":   "this is not xml at all",
		"truncated": `<?xml version="1.0"?><nvidia_smi_log><gpu><product_name>x`,
		"binary":    "\x00\x01\x02\xff\xfe",
	} {
		snap, err := Parse([]byte(raw))
		if err == nil {
			t.Errorf("%s: Parse succeeded, want error", name)
			continue
		}
		if !IsKind(err, KindMalformed) {
			t.Errorf("%s: error kind = %v, want malformed", name, err)
		}
		if snap != nil {
			t.Errorf("%s: snapshot = %v, want nil", name, snap)
		}
	}
}

func TestFetchError(t *testing.T) {
	c := New()
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("exit status 9")
	}
	snap, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindCommandFailed) {
		t.Fatalf("Fetch err = %v, want command_failed", err)
	}
	if snap != nil {
		t.Errorf("snapshot = %v, want nil", snap)
	}
}

func TestFetchTimeout(t *testing.T) {
	c := New()
	c.Timeout = 20 * time.Millisecond
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := New().Fetch(ctx)
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

func TestFetchNormalRunner(t *testing.T) {
	c := New()
	var gotName string
	var gotArgs []string
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte(fixtureXML), nil
	}
	c.Now = func() time.Time { return time.Unix(1700, 0) }
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotName != "nvidia-smi" || len(gotArgs) != 2 || gotArgs[0] != "-q" || gotArgs[1] != "-x" {
		t.Errorf("command = %q %v", gotName, gotArgs)
	}
	if snap.At.Unix() != 1700 {
		t.Errorf("At = %v", snap.At)
	}
	if len(snap.GPUs) != 2 {
		t.Errorf("GPUs = %d, want 2", len(snap.GPUs))
	}
}

// --- classifier ---

func writeCmdline(t *testing.T, root string, pid int, argv ...string) {
	t.Helper()
	dir := filepath.Join(root, itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := ""
	for _, a := range argv {
		body += a + "\x00"
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

func TestClassifierLabels(t *testing.T) {
	root := t.TempDir()
	writeCmdline(t, root, 10, "/usr/bin/python3", "/opt/field/bin/field-webui.py", "--port", "7070")
	writeCmdline(t, root, 11, "/usr/local/bin/llama-server", "--model-path", "/models/demo-V2.6-9B-q6.gguf")
	writeCmdline(t, root, 12, "/usr/local/bin/llama-server", "--model=/models/Demo-V3.5-32B-q4_K_XL.gguf")
	writeCmdline(t, root, 13, "/usr/bin/nvidia-smi", "-q", "-x")
	writeCmdline(t, root, 14) // empty cmdline
	c := &Classifier{ProcRoot: root}

	for pid, want := range map[int]string{
		10: "FIELD-WEBUI",
		11: "DEMO9B",
		12: "DEMO32B",
		13: "NVIDIA-SMI",
		14: "UNKNOWN",
		15: "UNKNOWN", // missing pid
		0:  "UNKNOWN",
	} {
		if got := c.Label(pid); got != want {
			t.Errorf("Label(%d) = %q, want %q", pid, got, want)
		}
	}
}

func TestClassifierGarbageCmdline(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "77")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("\x00\x00\xff\xfe\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Classifier{ProcRoot: root}
	if got := c.Label(77); got != "UNKNOWN" {
		t.Errorf("Label(77) = %q, want UNKNOWN", got)
	}
}

func TestClassifierGenericEntrypoint(t *testing.T) {
	root := t.TempDir()
	writeCmdline(t, root, 20, "/opt/render/render-svc/.venv/bin/python", "main.py", "--port", "8188")
	writeCmdline(t, root, 21, "/usr/local/bin/python3", "app.py")
	writeCmdline(t, root, 22, "/var/lib/mg3/bin/mg3-worker", "serve")
	c := &Classifier{ProcRoot: root}

	if got := c.Label(20); got != "RENDER-SVC" {
		t.Errorf("Label(20) = %q, want RENDER-SVC", got)
	}
	// No meaningful directory at all: the entrypoint name is the last resort.
	if got := c.Label(21); got != "APP" {
		t.Errorf("Label(21) = %q, want APP", got)
	}
	if got := c.Label(22); got != "MG3-WORKER" {
		t.Errorf("Label(22) = %q, want MG3-WORKER", got)
	}
}

func TestGGUFModelLabel(t *testing.T) {
	for path, want := range map[string]string{
		"/models/demo-V2.6-9B-q6.gguf":       "DEMO9B",
		"/models/Demo-V3.5-32B-q4_K_XL.gguf": "DEMO32B",
		"/models/alpha-9b-q6_k_m.gguf":       "ALPHA",
		"demo2.5-7B-instruct-q4.gguf":        "DEMO25",
		"":                                   "",
		"/models/.gguf":                      "",
	} {
		if got := ggufModelLabel(path); got != want {
			t.Errorf("ggufModelLabel(%q) = %q, want %q", path, got, want)
		}
	}
}
