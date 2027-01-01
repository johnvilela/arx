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

// The installer has the same rule: see TestOldDocker.
func TestOld(t *testing.T) {
	for version, old := range map[string]bool{
		"28.3.3": false, "28.3.4": false, "28.10.0": false, "29.10.2": false, "100.0.0": false,
		// The version of a distribution, and a test version after 28.3.3.
		"28.3.3+dfsg1": false, "28.3.4-rc.1": false, "29.0.0-rc.1": false,
		"28.3.2": true, "28.2.99": true, "27.5.1": true, "9.99.99": true, "20.10.24+dfsg1": true, "26.1.5+dfsg1": true,
		// A test version comes before its release.
		"28.3.3-rc.1": true, "28.3.3+dfsg1-rc.1": true,
		// Nobody knows what these are: they count as old.
		"28.3": true, "29": true, "29.0.0.1": true, "29.x.0": true, "29.0.+1": true, "v29.0.0": true, "-29.0.0": true, "dev": true, "": true,
	} {
		if got := Old(version); got != old {
			t.Errorf("Old(%q) = %v, want %v", version, got, old)
		}
	}
}
