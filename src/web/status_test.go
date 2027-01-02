package web

import (
	"encoding/json"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// dockerSocket is the socket of a Docker Engine that answers.
func dockerSocket(t *testing.T) string {
	t.Helper()
	return engineSocket(t, "29.10.1")
}

// engineSocket is the socket of a Docker Engine with this version.
func engineSocket(t *testing.T, version string) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"Components": []map[string]string{{"Name": "Engine", "Version": version}}})
	}))
	return socket
}

func TestHomeShowsTheServer(t *testing.T) {
	s := newSite(t, ip)
	s.socket = dockerSocket(t)
	body := s.home()
	wantText(t, body, "Running", "29.10.1", "Memory", "Disk", "<meter", " GB")
	if strings.Contains(body, "Not running") || strings.Contains(body, "Not available") {
		t.Errorf("the page shows a problem that does not exist:\n%s", body)
	}
}

// An old Docker Engine opens the ports of the apps to the network of the
// server. The page says it, also for a version that nobody can read.
func TestHomeWarnsAboutAnOldDocker(t *testing.T) {
	const warning = `<p class="problem">Other hosts of the same network can reach the ports of the apps. Update Docker Engine to 28.3.3 or newer.</p>`
	for version, old := range map[string]bool{"27.5.1": true, "28.3.3-rc.1": true, "<b>dev": true, "28.3.3": false} {
		s := newSite(t, ip)
		s.socket = engineSocket(t, version)
		body := s.home()
		wantText(t, body, "<p>v"+html.EscapeString(version)+"</p>")
		for text, want := range map[string]bool{warning: old, `<span class="state bad">Too old</span>`: old, `<span class="state good">Running</span>`: !old} {
			if strings.Contains(body, text) != want {
				t.Errorf("Docker Engine %s: the page has %q = %v, want %v", version, text, !want, want)
			}
		}
	}
}

func TestHomeWorksWhenTheServerHasProblems(t *testing.T) {
	defer func(old string) { procDir = old }(procDir)
	procDir = t.TempDir()
	s := newSite(t, ip)
	s.socket = filepath.Join(t.TempDir(), "missing.sock")
	body := s.home()
	wantText(t, body, "Not running", "systemctl restart docker", "Not available", `action="/domain"`)
	if strings.Contains(body, s.socket) || strings.Contains(body, procDir) {
		t.Error("the page shows the details of an error")
	}
}

// Browsers keep the files until arx changes them.
func TestStaticFilesAreCached(t *testing.T) {
	db := openDB(t)
	page := request(db, "GET", "/login").Body.String()
	links := regexp.MustCompile(`(?:href|src)="(/[^"]+\.[a-z0-9]+(?:\?v=\w+)?)"`).FindAllStringSubmatch(page, -1)
	if len(links) < 5 {
		t.Fatalf("the page has %d files: %v", len(links), links)
	}
	const forever = "public, max-age=31536000, immutable"
	for _, link := range links {
		rec := request(db, "GET", link[1])
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != forever {
			t.Errorf("GET %s = %d, cache %q, want 200 and %q", link[1], rec.Code, rec.Header().Get("Cache-Control"), forever)
		}
	}
	// After an update, an old page must not save a new file under the old name.
	for _, path := range []string{"/style.css", "/style.css?v=old", "/login"} {
		if got := request(db, "GET", path).Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET %s: cache = %q, want no-store", path, got)
		}
	}
	if got := httptest.NewRequest("GET", links[0][1], nil).URL.Query().Get("v"); got == "" && !strings.Contains(links[0][1], "woff2") {
		t.Errorf("%s has no version", links[0][1])
	}
}

func TestHomeShowsVersions(t *testing.T) {
	defer func(old string) { expectedProxy = old }(expectedProxy)
	expectedProxy = "v3.8.3"
	s := newSite(t, ip)
	t.Setenv("ARX_TRAEFIK_VERSION", "v3.7.0")
	wantText(t, s.home(), "Arx build ", "Traefik v3.7.0", "Run the installer again")
	t.Setenv("ARX_TRAEFIK_VERSION", "v3.8.3")
	body := s.home()
	wantText(t, body, "Traefik v3.8.3")
	if strings.Contains(body, "Run the installer again") {
		t.Error("warning for the pinned proxy")
	}
}
