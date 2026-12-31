package docker

import (
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMonitor(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	id := strings.Repeat("a", 64)
	var reads atomic.Int32
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			if r.FormValue("all") != "1" || !strings.Contains(r.FormValue("filters"), "com.docker.compose.project") {
				t.Error(r.URL)
			}
			fmt.Fprintf(w, `[
    {"Id":"%s","State":"running","Health":{"Status":"healthy"},"Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"s7"}},
    {"Id":"%s","State":"running","Status":"Up 1 minute (unhealthy)","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"cache"}},
    {"Id":"%s","State":"running","Status":"Up 1 second (health: starting)","Labels":{"com.docker.compose.project":"arx-s8","com.docker.compose.service":"other"}},
    {"Id":"%s","State":"restarting","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"jobs"}},
    {"Id":"../../version","State":"running","Labels":{"com.docker.compose.project":"arx-s7"}},
    {"Id":"%s","State":"running","Labels":{"com.docker.compose.project":"7"}}
   ]`, id, strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64), id)
		case "/containers/" + strings.Repeat("d", 64) + "/json":
			fmt.Fprint(w, `{"RestartCount":4,"State":{"ExitCode":137,"Health":{"Log":[{"Output":"sensitive"}]}}}`)
		case "/containers/" + id + "/stats":
			if r.FormValue("stream") != "false" || r.FormValue("one-shot") != "true" {
				t.Error(r.URL)
			}
			n := reads.Add(1)
			fmt.Fprintf(w, `{"read":"2026-01-01T00:00:0%dZ","cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":10485760,"stats":{"inactive_file":1572864}}}`, n, int64(n)*1500000000)
		case "/containers/" + strings.Repeat("b", 64) + "/stats":
			http.Redirect(w, r, "/version", http.StatusFound)
		default:
			t.Error("unexpected Docker API call", r.URL)
		}
	}))
	m := Monitor{Socket: socket}
	all := m.List(t.Context(), 0)
	if len(all) != 2 || len(all[7]) != 3 || len(all[8]) != 1 || all[8][0].Health != "Starting" || reads.Load() != 0 {
		t.Fatalf("list: %+v", all)
	}
	for _, cpu := range []string{"", "150.0%"} {
		got := m.List(t.Context(), 7)
		if len(got) != 1 || len(got[7]) != 3 || got[7][2].Detail != "exit 137, 4 restarts" {
			t.Fatalf("service: %+v", got)
		}
		app, cache := got[7][0], got[7][1]
		if app.Name != "app" || app.Health != "Healthy" || app.Memory != "8.5 MiB" || app.CPU != cpu || cache.Name != "cache" || cache.Health != "Unhealthy" || cache.Memory != "" {
			t.Fatalf("service: %+v", got)
		}
	}
}

func TestMonitorUnavailable(t *testing.T) {
	m := Monitor{Socket: filepath.Join(t.TempDir(), "missing.sock")}
	if m.List(t.Context(), 7) != nil {
		t.Fatal("Docker status must be unknown")
	}
}
