package docker

import (
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		version string
	}{
		"engine":   {200, `{"Components":[{"Name":"containerd","Version":"v2.4.2"},{"Name":"Engine","Version":"29.10.1"}]}`, "29.10.1"},
		"podman":   {200, `{"Version":"5.8.0","Components":[{"Name":"Podman Engine","Version":"5.8.0"}]}`, ""},
		"error":    {500, `{"message":"broken"}`, ""},
		"not json": {200, `hello`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "docker.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/version" {
					t.Errorf("path = %q, want /version", r.URL.Path)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))

			got, err := Version(t.Context(), socket)
			if got != tc.version || (err == nil) != (tc.version != "") {
				t.Errorf("Version = %q, %v, want %q", got, err, tc.version)
			}
		})
	}
}

func TestVersionFailsWithoutDocker(t *testing.T) {
	if _, err := Version(t.Context(), filepath.Join(t.TempDir(), "missing.sock")); err == nil {
		t.Error("want an error")
	}
}
