package host

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// proc is a folder with the files of a server with 4 GB of memory.
func proc(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"loadavg": "0.42 0.30 0.20 1/234 5678\n",
		"uptime":  "93784.21 100000.00\n",
		"meminfo": "MemTotal:        4194304 kB\nMemFree:          524288 kB\nMemAvailable:    3145728 kB\nBuffers: 1 kB\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRead(t *testing.T) {
	got, err := Read(proc(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got.Load != 0.42 || got.CPUs < 1 || got.Uptime != 93784*time.Second {
		t.Errorf("load, cpus, uptime = %v, %v, %v", got.Load, got.CPUs, got.Uptime)
	}
	// Linux gives the cache back to the apps, so it is not in use.
	if want := (Usage{1 << 30, 4 << 30}); got.Memory != want {
		t.Errorf("memory = %v, want %v", got.Memory, want)
	}
	if got.Disk.Total == 0 || got.Disk.Used > got.Disk.Total {
		t.Errorf("disk = %v", got.Disk)
	}
}

func TestReadTheRealServer(t *testing.T) {
	got, err := Read("/proc", "/")
	if err != nil || got.Memory.Used == 0 || got.Memory.Used >= got.Memory.Total || got.Uptime == 0 {
		t.Errorf("Read = %+v, %v", got, err)
	}
}

func TestReadFails(t *testing.T) {
	for _, name := range []string{"loadavg", "uptime", "meminfo"} {
		dir := proc(t)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir, "/"); err == nil {
			t.Errorf("a broken %s is not an error", name)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir, "/"); err == nil {
			t.Errorf("a missing %s is not an error", name)
		}
	}
	if _, err := Read(proc(t), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing disk is not an error")
	}
}

func TestTexts(t *testing.T) {
	usage := Usage{1 << 30, 4 << 30}
	if usage.Percent() != 25 || usage.String() != "1.0 of 4.0 GB" {
		t.Errorf("usage = %d%%, %s", usage.Percent(), usage)
	}
	if got := (Usage{}).Percent(); got != 0 {
		t.Errorf("an empty disk = %d%%", got)
	}
	// More processes than CPUs wait: the meter is full.
	for load, want := range map[float64]int{0: 0, 1: 50, 2: 100, 9: 100} {
		if got := (Status{Load: load, CPUs: 2}).LoadPercent(); got != want {
			t.Errorf("load %v = %d%%, want %d%%", load, got, want)
		}
	}
	for uptime, want := range map[time.Duration]string{
		59 * time.Second: "0 min", 119 * time.Minute: "119 min", 2 * time.Hour: "2 hours", 47 * time.Hour: "47 hours", 50 * time.Hour: "2 days",
	} {
		if got := (Status{Uptime: uptime}).Up(); got != want {
			t.Errorf("up %v = %q, want %q", uptime, got, want)
		}
	}
}
