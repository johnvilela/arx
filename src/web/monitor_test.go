package web

import (
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestContainerPages(t *testing.T) {
	s := shop(t)
	if _, err := s.db.Exec("UPDATE services SET run_id=7,state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	for path, live := range map[string]string{"/services/1": `id="deployment" data-live`, "/projects": `id="runtime-7" data-live`} {
		_, body := s.get(path)
		wantText(t, body, "Deployed", "Unknown", `id="lost"`, live)
	}
	s.socket = filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	id := strings.Repeat("a", 64)
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			fmt.Fprintf(w, `[{"Id":"%s","State":"running","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"s7"},"Status":"Up 5 seconds (healthy)"},{"Id":"%s","State":"restarting","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"<script>"}},{"Id":"%s","State":"exited","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.service":"worker"}}]`, id, strings.Repeat("b", 64), strings.Repeat("c", 64))
		case "/containers/" + id + "/stats":
			fmt.Fprint(w, `{"read":"2026-01-01T00:00:01Z","memory_stats":{"usage":1048576}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	for _, path := range []string{"/services/1", "/projects"} {
		_, body := s.get(path)
		wantText(t, body, "Deployed", "Running", "Healthy", "Restarting", "&lt;script&gt;", "Exited")
		if strings.Contains(body, "1.0 MiB") != (path == "/services/1") {
			t.Errorf("stats on wrong page %s", path)
		}
	}
	if _, err := s.db.Exec("UPDATE services SET state='Stopped'"); err != nil {
		t.Fatal(err)
	}
	_, stopped := s.get("/services/1")
	wantText(t, stopped, "<span>Stopped</span>")
	if _, err := s.db.Exec("UPDATE services SET run_id=8"); err != nil {
		t.Fatal(err)
	}
	_, body := s.get("/services/1")
	wantText(t, body, "No container")
}

// The page of a service asks Docker for the containers only in a state where
// it shows them: each question is a call for the list and one for each
// container.
func TestServicePageAsksDockerOnlyForContainersThatItShows(t *testing.T) {
	s := shop(t)
	s.socket = filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var asked atomic.Int32
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		fmt.Fprint(w, "[]")
	}))
	for state, want := range map[string]int32{"Draft": 0, "Deploying": 0, "Deleting": 0, "Deployed": 1, "Changed": 1, "Stopped": 1, "Failed": 1} {
		if _, err := s.db.Exec("UPDATE services SET state = ?", state); err != nil {
			t.Fatal(err)
		}
		asked.Store(0)
		code, body := s.get("/services/1")
		if got := asked.Load(); code != http.StatusOK || got != want {
			t.Errorf("%s: status = %d, arx asked Docker %d times, want %d", state, code, got, want)
		}
		if strings.Contains(body, "No container") != (want == 1) || strings.Contains(body, "Unknown") {
			t.Errorf("%s: the page is wrong about the containers:\n%s", state, body)
		}
	}
}

func TestStorage(t *testing.T) {
	s := shop(t)
	if got := request(s.db, "GET", "/storage"); got.Code != 303 || got.Header().Get("Location") != "/login" {
		t.Fatal("public storage")
	}
	wantText(t, s.home(), `href="/storage"`)
	if _, err := s.db.Exec("UPDATE services SET run_id=7,volumes='data:/db'"); err != nil {
		t.Fatal(err)
	}
	s.socket = filepath.Join(t.TempDir(), "docker.sock")
	_, body := s.get("/storage")
	wantText(t, body, "Cannot read volume usage")
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/system/df?type=volume" {
			t.Error(r.Method, r.URL)
		}
		fmt.Fprint(w, `{"Volumes":[
			{"Name":"arx-s7_data","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.volume":"data"},"UsageData":{"RefCount":0,"Size":100}},
			{"Name":"arx-s7_old","Labels":{"com.docker.compose.project":"arx-s7","com.docker.compose.volume":"old"},"UsageData":{"RefCount":0,"Size":12345}},
			{"Name":"arx-s9_busy","Labels":{"com.docker.compose.project":"arx-s9","com.docker.compose.volume":"busy"},"UsageData":{"RefCount":1}},
			{"Name":"arx-s9_unknown","Labels":{"com.docker.compose.project":"arx-s9","com.docker.compose.volume":"unknown"}},
			{"Name":"arx-s8_other","UsageData":{"RefCount":0}}
		]}`)
	}))
	code, body := s.get("/storage")
	wantText(t, body, "arx-s7_old", "12345 bytes", "docker image prune", "docker builder prune")
	if code != 200 || strings.Count(body, "arx-s") != 1 || strings.Contains(body, "volume prune") {
		t.Errorf("storage = %d %s", code, body)
	}
}
