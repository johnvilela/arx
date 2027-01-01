package deploy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeploymentStability(t *testing.T) {
	s := Spec{ID: 5, Network: 9, Slug: "web", Kind: "image", Source: "nginx"}
	for _, tc := range []struct{ inspect, want string }{
		{"exit 1", "inspect"},
		{"echo invalid", "inspect"},
		{"echo running 1 invalid healthy", "inspect"},
		{"echo restarting 4 2025-01-01T00:00:00Z none", "4 restarts"},
		{"echo running 0 2025-01-01T00:00:00Z unhealthy", "unhealthy"},
		{"echo running 5 2025-01-01T00:00:00Z healthy", ""},
	} {
		t.Run(tc.inspect, func(t *testing.T) {
			dockerScript(t, `if [ "$3" = container ]; then `+tc.inspect+`; fi`)
			err := Up(t.Context(), "/run/docker.sock", s, nil)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v want %s", err, tc.want)
			}
		})
	}
}

// The admin reads the name in the output of the job. The main container is
// "app" there, not the key that arx gives it, and a sidecar has its own key.
func TestStabilityNamesTheContainer(t *testing.T) {
	s := Spec{ID: 5, Network: 9, Slug: "web", Kind: "compose", Source: stack}
	for bad, want := range map[string]string{"arx-s5-s5-1": "app", "arx-s5-cache-1": "cache"} {
		// One line for each container, in the order of the arguments.
		dockerScript(t, `if [ "$3" = container ]; then shift 6; for name; do
  if [ "$name" = `+bad+` ]; then echo restarting 4 2025-01-01T00:00:00Z none
  else echo running 0 2025-01-01T00:00:00Z none; fi
done; fi`)
		if err := Up(t.Context(), "/run/docker.sock", s, nil); err == nil || err.Error() != want+" is restarting (none, 4 restarts)." {
			t.Errorf("%s restarts: %v, want the name %s", bad, err, want)
		}
	}
}

// A redirect and an error are no answer from 200 to 299: the probe asks again,
// and it follows no redirect.
func TestHealthProbe(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ready":
			switch calls.Add(1) {
			case 1:
				http.Redirect(w, r, "/stolen", 302)
			case 2:
				http.Error(w, "sensitive", 503)
			default:
				w.WriteHeader(204)
			}
		case "/redirect":
			http.Redirect(w, r, "/stolen", 302)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer server.Close()
	probePause = time.Millisecond
	t.Cleanup(func() { probePause, probeLimit = time.Second, 30*time.Second })
	s := Spec{ID: 5, Network: 9, Slug: "web", Kind: "image", Source: "nginx", Ports: strings.TrimPrefix(server.URL, "http://127.0.0.1:") + ":80", HealthPath: "/ready"}
	dockerScript(t, `if [ "$3" = container ]; then echo running 0 2025-01-01T00:00:00Z none; fi`)
	if err := Up(t.Context(), "/run/docker.sock", s, nil); err != nil || calls.Load() != 3 {
		t.Fatal(err, calls.Load())
	}
	// Without a good answer the probe ends by itself. Its time starts after
	// the commands of Docker: a slow server gets the same error.
	s.HealthPath = "/redirect"
	probeLimit = 100 * time.Millisecond
	if err := Up(t.Context(), "/run/docker.sock", s, nil); err == nil || !strings.Contains(err.Error(), "HTTP health check") {
		t.Fatal(err)
	}
}

// A start in the future: the container is new, however slow Docker is.
func TestDeploymentWaitsForNewContainers(t *testing.T) {
	settle = 10 * time.Millisecond
	t.Cleanup(func() { settle = 5 * time.Second })
	start := time.Now().Add(time.Hour).UTC()
	stamp := start.Format(time.RFC3339Nano)
	for mode, want := range map[string]string{"stable": "", "restart": "A container restarted during the deployment check."} {
		t.Run(mode, func(t *testing.T) {
			next := stamp
			if mode == "restart" {
				next = start.Add(time.Second).Format(time.RFC3339Nano)
			}
			flag := t.TempDir() + "/inspected"
			dockerScript(t, `if [ "$3" = container ]; then
   if [ -e `+flag+` ]; then echo running 2 `+next+` none
   else touch `+flag+`; echo running 2 `+stamp+` none; fi
 fi`)
			s := Spec{ID: 5, Network: 9, Slug: "web", Kind: "image", Source: "nginx"}
			err := Up(t.Context(), "/run/docker.sock", s, nil)
			if (err == nil) != (want == "") || err != nil && err.Error() != want {
				t.Fatalf("%v, want %q", err, want)
			}
		})
	}
}

// A cancel ends the wait for a new container. The cancel comes when the probe
// closes its connection, and the probe does that after it has the answer: the
// check waits then, and Docker runs no command that the cancel could end.
func TestCancelEndsTheWaitForNewContainers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // The answer, with a body that does not end.
		<-r.Context().Done()
		cancel()
	}))
	defer server.Close()
	settle = time.Minute // Long: only the cancel ends the wait.
	t.Cleanup(func() { settle = 5 * time.Second })
	dockerScript(t, `if [ "$3" = container ]; then echo running 0 `+time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)+` none; fi`)
	s := Spec{ID: 5, Network: 9, Slug: "web", Kind: "image", Source: "nginx", Ports: strings.TrimPrefix(server.URL, "http://127.0.0.1:") + ":80", HealthPath: "/"}
	if err := Up(ctx, "/run/docker.sock", s, nil); err != context.Canceled {
		t.Fatalf("%v, want the cancel", err)
	}
}

// Docker has the port of a service only while the main container runs. With
// no answer of Docker nobody knows it: the answer is no.
func TestRunning(t *testing.T) {
	for status, want := range map[string]bool{"echo running": true, "echo created": false, "echo restarting": false, "echo exited": false, "exit 1": false} {
		dockerScript(t, `[ "$*" = "--host unix:///run/docker.sock container inspect --format {{.State.Status}} arx-s7-s7-1" ] && `+status)
		if got := Running(t.Context(), "/run/docker.sock", 7); got != want {
			t.Errorf("%s: the main container runs: %v, want %v", status, got, want)
		}
	}
}
