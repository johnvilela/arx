package web

import (
	"io"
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

func TestHomeShowsTheServer(t *testing.T) {
	s := newSite(t, ip)
	s.socket = dockerSocket(t)
	body := s.home()
	wantText(t, body, "Running", "29.10.1", "Memory", "Disk", "<meter", " GB")
	if strings.Contains(body, "Not running") || strings.Contains(body, "Not available") {
		t.Errorf("the page shows a problem that does not exist:\n%s", body)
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
