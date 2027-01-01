package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ValidHealth permits only a local path without a query, authority or escapes.
func ValidHealth(path, ports string) bool {
	return path == "" || ports != "" && len(path) <= 256 && (path == "/" || target.MatchString(path))
}

// settle is the time in which a new container must not restart. A probe asks
// again after probePause, for probeLimit at most. The tests make them short.
// The README names them too, and the form of a service the limit: change them
// together.
var (
	settle     = 5 * time.Second
	probePause = time.Second
	probeLimit = 30 * time.Second
)

// Compose --wait can return success during a restart loop. Check every
// container, including sidecars. Never read the environment or health logs.
func (p project) check(ctx context.Context, socket string, id int64) error {
	const format = "{{.State.Status}} {{.RestartCount}} {{.State.StartedAt}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}"
	args := []string{"container", "inspect", "--format", format}
	// The admin reads the names: the main container is "app", not its key.
	var names []string
	for name := range p.Services {
		args = append(args, fmt.Sprintf("arx-s%d-%s-1", id, name))
		if name == p.main {
			name = "app"
		}
		names = append(names, name)
	}
	before := ""
	for {
		data, err := dockerCommand(ctx, socket, "/", args...).Output()
		fields := strings.Fields(string(data))
		if err != nil || len(fields) != 4*len(p.Services) {
			return errors.New("Could not inspect the deployed containers.")
		}
		var latest time.Time
		for i := 0; i < len(fields); i += 4 {
			f := fields[i : i+4]
			n, err := strconv.Atoi(f[1])
			started, parseErr := time.Parse(time.RFC3339Nano, f[2])
			if err != nil || parseErr != nil {
				return errors.New("Invalid container inspection result.")
			}
			if f[0] != "running" || f[3] != "none" && f[3] != "healthy" {
				return fmt.Errorf("%s is %s (%s, %d restarts).", names[i/4], f[0], f[3], n)
			}
			if started.After(latest) {
				latest = started
			}
		}
		if before != "" {
			if before != string(data) {
				return errors.New("A container restarted during the deployment check.")
			}
			return nil
		}
		before = string(data)
		if p.probe != "" {
			if err := probe(ctx, p.probe); err != nil {
				return err
			}
		}
		// An unchanged, long-running container needs no startup delay.
		wait := settle - time.Since(latest)
		if wait <= 0 && p.probe == "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(wait, settle)):
		}
	}
}

// Running tells if Docker runs the main container of a service. Only then
// Docker has the port of the service: without the container, another program
// of the server can take the port. The fakes of Docker in the tests say more
// than the state.
func Running(ctx context.Context, socket string, id int64) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, _ := dockerCommand(ctx, socket, "/", "container", "inspect", "--format", "{{.State.Status}}", fmt.Sprintf("arx-s%d-s%d-1", id, id)).Output()
	return strings.HasPrefix(string(data), "running")
}

func probe(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	// No proxy, redirects, credentials or response bodies.
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true, ResponseHeaderTimeout: 3 * time.Second, MaxResponseHeaderBytes: 16 << 10}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	for {
		res, err := transport.RoundTrip(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("HTTP health check failed. Expected a 2xx response on the local port.")
		case <-time.After(probePause):
		}
	}
}
