package docker

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Monitor samples running containers only when a visitor opens a service.
type Monitor struct {
	Socket string
	mu     sync.Mutex
	last   map[string]sample
}

type sample struct {
	at  time.Time
	cpu uint64
}

type Container struct {
	Name, State, Health, Detail, Memory, CPU string
}

var containerID = regexp.MustCompile("^[0-9a-f]{64}$")

// List groups containers by Arx run ID. Zero requests all services without
// resource usage. A nil result means Docker did not answer.
func (m *Monitor) List(ctx context.Context, runID int64) map[int64][]Container {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	label := "com.docker.compose.project"
	if runID != 0 {
		label += "=arx-s" + strconv.FormatInt(runID, 10)
	}
	var list []struct {
		ID, State, Status string
		Labels            map[string]string
		Health            struct{ Status string }
	}
	query := "all=1&filters=" + url.QueryEscape(`{"label":["`+label+`"]}`)
	if get(ctx, m.Socket, "/containers/json", query, &list) != nil {
		return nil
	}
	result := make(map[int64][]Container)
	for _, item := range list {
		project := item.Labels["com.docker.compose.project"]
		id, _ := strconv.ParseInt(strings.TrimPrefix(project, "arx-s"), 10, 64)
		if id <= 0 || project != "arx-s"+strconv.FormatInt(id, 10) || runID != 0 && runID != id || !containerID.MatchString(item.ID) {
			continue
		}
		c := Container{Name: item.Labels["com.docker.compose.service"], State: item.State}
		if c.Name == strings.TrimPrefix(project, "arx-") {
			c.Name = "app"
		}
		if c.State == "running" {
			// Older engines put health only in the status text.
			switch {
			case item.Health.Status == "unhealthy" || strings.HasSuffix(item.Status, "(unhealthy)"):
				c.Health = "Unhealthy"
			case item.Health.Status == "starting" || strings.HasSuffix(item.Status, "(health: starting)"):
				c.Health = "Starting"
			case item.Health.Status == "healthy" || strings.HasSuffix(item.Status, "(healthy)"):
				c.Health = "Healthy"
			}
			if runID != 0 {
				m.usage(ctx, item.ID, &c)
			}
		} else if runID != 0 && (c.State == "exited" || c.State == "restarting") {
			var info struct {
				RestartCount int
				State        struct{ ExitCode int }
			}
			if get(ctx, m.Socket, "/containers/"+item.ID+"/json", "", &info) == nil {
				c.Detail = fmt.Sprintf("exit %d, %d restarts", info.State.ExitCode, info.RestartCount)
			}
		}
		result[id] = append(result[id], c)
	}
	return result
}

func (m *Monitor) usage(ctx context.Context, id string, c *Container) {
	var stats struct {
		Read time.Time
		CPU  struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
		Memory struct {
			Usage uint64
			Stats struct {
				Inactive uint64 `json:"inactive_file"`
			}
		} `json:"memory_stats"`
	}
	if get(ctx, m.Socket, "/containers/"+id+"/stats", "stream=false&one-shot=true", &stats) != nil {
		return
	}
	used := stats.Memory.Usage
	if stats.Memory.Stats.Inactive < used {
		used -= stats.Memory.Stats.Inactive
	}
	c.Memory = fmt.Sprintf("%.1f MiB", float64(used)/(1<<20))
	// One-shot stats lack a previous sample. Compare CPU and wall time in
	// nanoseconds. A fully busy core is 100%.
	now := sample{stats.Read, stats.CPU.Usage.Total}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil || len(m.last) >= 1024 {
		m.last = make(map[string]sample)
	}
	prev := m.last[id]
	if now.at.After(prev.at) {
		m.last[id] = now
		if !prev.at.IsZero() && now.cpu >= prev.cpu && now.at.Sub(prev.at) <= time.Minute {
			c.CPU = fmt.Sprintf("%.1f%%", 100*float64(now.cpu-prev.cpu)/float64(now.at.Sub(prev.at)))
		}
	}
}
