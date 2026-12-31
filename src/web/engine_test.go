//go:build install

package web

import (
	"context"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/deploy"
	"arx/src/runner"
)

// The page of the logs of a real service on the Docker of this computer, with
// a local scratch image: the test never pulls an external app.
func TestLogsPageOfARealService(t *testing.T) {
	const socket = "/var/run/docker.sock"
	tag := "arx-web-test-" + strconv.FormatInt(rand.Int64N(1<<60), 10) + ":logs"
	docker := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("docker", append([]string{"--host", "unix://" + socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	source := t.TempDir()
	for name, content := range map[string]string{
		// The app says its line in red, then one more line each second.
		"main.go": `package main
import ("fmt";"os";"time";"os/signal";"syscall")
func main(){
 fmt.Println("\x1b[31mthe app says "+os.Getenv("LINE")+"\x1b[0m <b>")
 done:=make(chan os.Signal,1);signal.Notify(done,syscall.SIGTERM)
 for i:=1;;i++ {select{case <-done:return;case <-time.After(time.Second):fmt.Println(os.Getenv("LINE"),"more",i)}}
}`,
		"Dockerfile": "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-o", "app", "main.go")
	build.Dir = source
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	docker("build", "-t", tag, source)
	defer docker("image", "rm", tag)

	// The local image has no registry, and Compose always pulls. This proxy
	// answers the pull of the image with nothing new, refuses the pull of
	// every other image, and gives all other requests to Docker.
	engine := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "docker" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}},
	}
	proxy := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !strings.HasSuffix(r.URL.Path, "/images/create"):
			engine.ServeHTTP(w, r)
		case r.FormValue("fromImage")+":"+r.FormValue("tag") != "docker.io/library/"+tag:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"message":"pull access denied, repository does not exist"}`))
		}
	}))

	s := newSite(t, ip)
	s.socket = proxy
	s.jobs = runner.New(s.db, proxy, s.logs)
	ctx := t.Context()
	save := func(id int64, line string) int64 {
		t.Helper()
		id, err := catalog.SaveService(ctx, s.db, catalog.Service{ID: id, ProjectID: 1, Name: "Web", Kind: "image", Source: tag, Env: "LINE=" + line})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if _, err := catalog.SaveProject(ctx, s.db, catalog.Project{Name: "Shop"}); err != nil {
		t.Fatal(err)
	}
	service, err := catalog.Get(ctx, s.db, save(0, "first"))
	if err != nil {
		t.Fatal(err)
	}
	project := "arx-s" + strconv.FormatInt(service.RunID, 10)
	t.Logf("the Compose project is %s", project)
	defer func() {
		if err := deploy.Down(context.Background(), socket, service.RunID); err != nil {
			t.Error(err)
		}
		var network int64
		if err := s.db.QueryRow("SELECT coalesce(run_id,0) FROM projects WHERE id=1").Scan(&network); err == nil && network != 0 {
			if err := deploy.RemoveNetwork(context.Background(), socket, network); err != nil {
				t.Error(err)
			}
		}

		left := docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+project) + docker("network", "ls", "-q", "--filter", "name="+project)
		if left != "" {
			t.Errorf("the test left containers or the network: %q", left)
		}
	}()
	s.work(t)
	// run deploys the service through its page and waits for the end.
	run := func() {
		t.Helper()
		if _, page := s.get(s.deploy(t)); !strings.Contains(page, ">Done</span>") {
			t.Fatalf("the deployment did not work:\n%s", page)
		}
	}
	run()

	server := httptest.NewServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	t.Cleanup(server.Close)
	for i := range 2 {
		req := httptest.NewRequest("GET", "/services/1", nil)
		req.AddCookie(s.cookie)
		rec := httptest.NewRecorder()
		server.Config.Handler.ServeHTTP(rec, req)
		body := rec.Body.String()
		wantText(t, body, "Running", "Memory ", " MiB", "CPU ")
		if i == 1 && !regexp.MustCompile(`CPU [0-9]+\.[0-9]%`).MatchString(body) {
			t.Error("no CPU sample on refresh")
		}
	}
	res, page := s.follow(t, server, 200, "first more 1\n")
	// A read of the page has no end by itself.
	late := time.AfterFunc(2*time.Minute, func() { res.Body.Close() })
	defer late.Stop()
	until := func(text string) {
		t.Helper()
		for buffer := make([]byte, 4096); !strings.Contains(page, text); {
			n, err := res.Body.Read(buffer)
			page += string(buffer[:n])
			if err != nil && !strings.Contains(page, text) {
				t.Fatalf("the page ended before %q: %v\n%s", text, err, page)
			}
		}
	}
	// Each line has its container and its time, and the app decides nothing
	// on the page.
	if !regexp.MustCompile(`<pre>s[0-9]+-1 +\| \d{4}-\d\d-\d\dT[\d:.]+Z the app says first &lt;b&gt;\n`).MatchString(page) || strings.ContainsAny(page, "\x1b") {
		t.Errorf("the page does not have the first line of the app as text:\n%s", page)
	}

	// A new deployment replaces the container. The open page continues
	// with the lines of the new one.
	save(service.ID, "second")
	run()
	until("second more 1\n")
	if !strings.Contains(page, " the app says second &lt;b&gt;\n") || strings.Contains(page, `class="result"`) {
		t.Errorf("the page does not continue with the new container:\n%s", page)
	}

	// A stop ends the page: Docker follows no container that does not run.
	if code, place := s.redirect(form("/services/1/jobs", "action", "stop")); code != http.StatusSeeOther {
		t.Fatalf("stop = %d %s", code, place)
	}
	until("</html>")
	wantText(t, page, `</pre></div>`, `<p class="result">The containers stopped.</p>`)
}
