package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestRunServesUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, env(map[string]string{
			"ARX_ADDR": "127.0.0.1:0",
			"ARX_DB":   filepath.Join(t.TempDir(), "arx.db"),
		}), in)
		in.Close()
		done <- err
	}()

	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("no address was printed: %v", err)
	}
	url := strings.TrimSpace(strings.TrimPrefix(line, "arx is listening on "))
	res, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

func TestRunListensOnLocalhostByDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	// The port is in use or free: the address is in the output or in the error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	err := run(ctx, env(nil), &out)
	text := out.String()
	if err != nil {
		text += err.Error()
	}
	if !strings.Contains(text, "127.0.0.1:8080") {
		t.Errorf("output = %q, want the address 127.0.0.1:8080", text)
	}
}

func TestRunFailsOnBadSettings(t *testing.T) {
	dir := t.TempDir()
	for name, values := range map[string]map[string]string{
		"database": {"ARX_ADDR": "127.0.0.1:0", "ARX_DB": filepath.Join(dir, "missing", "arx.db")},
		"address":  {"ARX_ADDR": "not an address", "ARX_DB": filepath.Join(dir, "arx.db")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := run(ctx, env(values), io.Discard); err == nil {
				t.Error("want an error")
			}
		})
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
	code := 0
	exit = func(c int) { code = c }
	main()
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}
