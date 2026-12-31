package main

import (
	"bufio"
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// fakeDocker answers like Docker Engine and returns its socket.
func fakeDocker(t *testing.T) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Components":[{"Name":"Engine","Version":"29.10.1"}]}`)
	}))
	return socket
}

// start calls run with a new database and a fake Docker. It returns the
// first line of the output, and a function that stops run.
func start(t *testing.T, values map[string]string) (string, func() error) {
	t.Helper()
	settings := map[string]string{
		"ARX_DB":            filepath.Join(t.TempDir(), "arx.db"),
		"ARX_DOCKER_SOCKET": fakeDocker(t),
	}
	maps.Copy(settings, values)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, nil, env(settings), nil, in)
		in.Close()
		done <- err
	}()
	line, _ := bufio.NewReader(out).ReadString('\n')
	return line, func() error {
		cancel()
		return <-done
	}
}

func TestRunServesUntilCancelled(t *testing.T) {
	line, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0"})
	url, ok := strings.CutSuffix(strings.TrimPrefix(line, "arx is listening on "), " with Docker Engine 29.10.1\n")
	if !ok {
		t.Errorf("output = %q, want the version of Docker Engine", line)
	}
	res, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

func TestRunListensOnLocalhostByDefault(t *testing.T) {
	// The port is in use or free: the address is in the output or in the error.
	line, stop := start(t, nil)
	if err := stop(); err != nil {
		line += err.Error()
	}
	if !strings.Contains(line, "127.0.0.1:8080") {
		t.Errorf("output = %q, want the address 127.0.0.1:8080", line)
	}
}

func TestRunFailsOnBadSettings(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "file")
	for name, values := range map[string]map[string]string{
		"open the database":        {"ARX_DB": missing},
		"connect to Docker Engine": {"ARX_DOCKER_SOCKET": missing},
		"listen":                   {"ARX_ADDR": "not an address"},
		"tell systemd":             {"NOTIFY_SOCKET": missing},
		"write the routes":         {"ARX_ROUTES": missing, "ARX_PUBLIC_IP": "203.0.113.7"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := map[string]string{"ARX_ADDR": "127.0.0.1:0"}
			maps.Copy(settings, values)
			_, stop := start(t, settings)
			if err := stop(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("error = %v, want %q", err, name)
			}
		})
	}
}

func TestRunTellsSystemdWhenItIsReady(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	_, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0", "NOTIFY_SOCKET": socket})
	message := make([]byte, 64)
	n, _, err := conn.ReadFrom(message)
	if got := string(message[:n]); got != "READY=1" {
		t.Errorf("message = %q, %v, want READY=1", got, err)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}

func TestRunWritesTheRoutesBeforeItIsReady(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	dir := t.TempDir()
	line, stop := start(t, map[string]string{
		"ARX_ADDR": "127.0.0.1:0", "NOTIFY_SOCKET": socket, "ARX_ROUTES": dir, "ARX_PUBLIC_IP": "203.0.113.7",
	})
	if _, _, err := conn.ReadFrom(make([]byte, 64)); err != nil {
		t.Error(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "dashboard.yml"))
	url := strings.Fields(strings.TrimPrefix(line, "arx is listening on "))[0]
	for _, want := range []string{url, "203.0.113.7"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("routes = %s, %v, want %s", content, err, want)
		}
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}

func TestServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serve(t.Context(), &http.Server{}, ln); err == nil {
		t.Error("want an error")
	}
}

func TestMainExitsWithOneOnError(t *testing.T) {
	t.Setenv("ARX_DB", filepath.Join(t.TempDir(), "missing", "arx.db"))
	os.Args = []string{"arx"}
	code := 0
	exit = func(c int) { code = c }
	main()
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}
