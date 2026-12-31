// Package host reads the state of the server.
package host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// Usage is an amount of memory or disk, in bytes.
type Usage struct{ Used, Total uint64 }

// Percent returns the used part.
func (u Usage) Percent() int { return int(u.Used * 100 / max(u.Total, 1)) }

func (u Usage) String() string {
	return fmt.Sprintf("%.1f of %.1f GB", float64(u.Used)/(1<<30), float64(u.Total)/(1<<30))
}

// Status is the state of the server now.
type Status struct {
	Uptime       time.Duration
	Load         float64 // The processes that use or wait for a CPU, in the last minute.
	CPUs         int
	Memory, Disk Usage
}

// LoadPercent returns 100 when every CPU has work.
func (s Status) LoadPercent() int { return min(100, int(s.Load*100/float64(s.CPUs))) }

// Up returns the uptime as a short text.
func (s Status) Up() string {
	hours := int(s.Uptime.Hours())
	switch {
	case hours >= 48:
		return fmt.Sprintf("%d days", hours/24)
	case hours >= 2:
		return fmt.Sprintf("%d hours", hours)
	}
	return fmt.Sprintf("%d min", int(s.Uptime.Minutes()))
}

// Read reads the files in proc, which is /proc, and the size of the disk
// that has the path disk.
func Read(proc, disk string) (Status, error) {
	scan := func(name, format string, values ...any) error {
		content, err := os.ReadFile(filepath.Join(proc, name))
		if err == nil {
			_, err = fmt.Sscanf(string(content), format, values...)
		}
		return err
	}
	var uptime, load float64
	var total, free, available uint64
	var fs syscall.Statfs_t
	err := errors.Join(
		scan("uptime", "%f", &uptime),
		scan("loadavg", "%f", &load),
		scan("meminfo", "MemTotal: %d kB\nMemFree: %d kB\nMemAvailable: %d kB", &total, &free, &available),
		syscall.Statfs(disk, &fs),
	)
	// Like df: the blocks that only root can use are not in the total.
	used := (fs.Blocks - fs.Bfree) * uint64(fs.Bsize)
	return Status{
		Uptime: time.Duration(uptime) * time.Second,
		Load:   load,
		CPUs:   runtime.NumCPU(),
		Memory: Usage{(total - available) << 10, total << 10},
		Disk:   Usage{used, used + fs.Bavail*uint64(fs.Bsize)},
	}, err
}
