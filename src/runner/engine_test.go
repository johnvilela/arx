//go:build install

package runner

import (
	"context"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/deploy"
	dashboard "arx/src/proxy" // The test has a proxy of its own, for Docker.
)

// Real jobs on the Docker of this computer, with a local scratch image: the
// test never pulls an external app.
func TestEngine(t *testing.T) {
	const socket = "/var/run/docker.sock"
	patience = 2 * time.Minute
	tag := "arx-runner-test-" + strconv.FormatInt(rand.Int64N(1<<60), 10) + ":job"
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
		"main.go": `package main
import ("os";"time";"os/signal";"syscall")
func main(){if os.Getenv("CRASH")=="yes"{os.Exit(3)};done:=make(chan os.Signal,1);signal.Notify(done,syscall.SIGTERM);select{case <-done:case <-time.After(time.Hour):}}`,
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
	// answers the pull of the image when the test lets it, refuses the pull
	// of every other image, and gives all other requests to Docker.
	pull := make(chan struct{}, 1)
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
		default:
			select {
			case <-pull:
			case <-r.Context().Done():
			}
		}
	}))

	r, web := start(t)
	r.socket = proxy
	ctx := t.Context()
	service(t, r.db, 1, "DB")
	save := func(image string) {
		t.Helper()
		if _, err := catalog.SaveService(ctx, r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: image, Env: "TOKEN=$docker.db.TOKEN\nHOST=$docker.db"}); err != nil {
			t.Fatal(err)
		}
	}
	save(tag)
	var id int64
	if err := r.db.QueryRow("SELECT run_id FROM services WHERE id=?", web).Scan(&id); err != nil {
		t.Fatal(err)
	}
	project := "arx-s" + strconv.FormatInt(id, 10)
	t.Logf("the Compose project is %s", project)
	containers := func() []string {
		t.Helper()
		return strings.Fields(docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+project))
	}
	defer func() {
		if err := deploy.Down(context.Background(), socket, id); err != nil {
			t.Error(err)
		}
		var network int64
		if err := r.db.QueryRow("SELECT coalesce(run_id,0) FROM projects WHERE id=1").Scan(&network); err == nil && network != 0 {
			if err := deploy.RemoveNetwork(context.Background(), socket, network); err != nil {
				t.Error(err)
			}
		}

		if left := docker("network", "ls", "-q", "--filter", "name="+project); len(containers()) != 0 || left != "" {
			t.Errorf("the test left containers or the network %q", left)
		}
	}()
	run(t, r)
	deployJob := func() int64 {
		t.Helper()
		job, err := r.Add(ctx, web, "deploy", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	// saved returns the output file of a job, which never has a secret.
	saved := func(job Job) string {
		t.Helper()
		content, err := os.ReadFile(r.path(job))
		if err != nil || strings.Contains(string(content), secret) {
			t.Errorf("the output file is missing or shows a secret: %v\n%s", err, content)
		}
		return string(content)
	}
	// pulling follows a new job until Docker waits for the proxy: the output
	// comes while the job runs. The function returns the job when it ends.
	pulling := func() func() Job {
		t.Helper()
		job := deployJob()
		output, result := watch(t, r, job)
		seen := ""
		for !strings.Contains(seen, "Pulling") {
			line, err := output.ReadString('\n')
			if err != nil {
				t.Fatalf("output = %q, %v, want the pull", seen, err)
			}
			seen += line
		}
		if now, err := Get(ctx, r.db, job); err != nil || now.State != "Running" {
			t.Fatalf("job = %+v, %v, want a running job", now, err)
		}
		return result
	}

	// A follower gets the output while Docker works. The job ends Done.
	end := pulling()
	pull <- struct{}{}
	job := end()
	if got := state(t, r, web); job.State != "Done" || got != "Deployed" || len(containers()) != 1 {
		t.Errorf("job = %+v, state = %s, %d containers, want a deployed service", job, got, len(containers()))
	}
	if output := saved(job); !strings.Contains(output, "Pulled") || !strings.Contains(output, "Started") {
		t.Errorf("the file does not have the output of Docker:\n%s", output)
	}

	// Stop, start and restart go through the queue and keep the container.
	container := containers()[0]
	inspect := func(format string) string {
		t.Helper()
		return docker("inspect", "--format", format, container)
	}
	env := inspect("{{json .Config.Env}}")
	if !strings.Contains(env, "\"TOKEN="+secret+"\"") || !strings.Contains(env, `"HOST=db.internal"`) {
		t.Error("the running container did not receive resolved values")
	}
	var sealed bool
	if err := r.db.QueryRow("SELECT resolved IS NOT NULL FROM services WHERE id=?", web).Scan(&sealed); err != nil || !sealed || catalog.ReferencesChanged(ctx, r.db, web) {
		t.Error("missing or stale reference digest", err)
	}
	for _, tc := range []struct{ action, state, running string }{
		{"stop", "Stopped", "false"}, {"start", "Deployed", "true"}, {"restart", "Deployed", "true"},
	} {
		before := inspect("{{.State.StartedAt}}")
		var output string
		output, job = act(t, r, web, tc.action) // The next part cancels the job after this one.
		if got := state(t, r, web); job.State != "Done" || got != tc.state || inspect("{{.State.Running}}") != tc.running {
			t.Errorf("%s: job = %+v, state = %s, want a done job and a service that is %s:\n%s", tc.action, job, got, tc.state, output)
		}
		// Only a stop keeps the time of the last start.
		if after := inspect("{{.State.StartedAt}}"); (tc.action == "stop") != (after == before) {
			t.Errorf("%s: the container started at %s, and before at %s", tc.action, after, before)
		}
		if output != saved(job) || !strings.Contains(output, "Container") {
			t.Errorf("%s: the file does not have the output of Docker:\n%s", tc.action, output)
		}
	}

	// A canceled job stops Docker, which waits for the proxy.
	end = pulling()
	if err := r.Cancel(ctx, job.ID+1); err != nil {
		t.Fatal(err)
	}
	job = end()
	if got := state(t, r, web); job.State != "Canceled" || got != "Failed" {
		t.Errorf("job = %+v, state = %s, want a canceled job", job, got)
	}
	saved(job)

	// A failed job keeps the reason of Docker.
	save(strings.Replace(tag, ":job", "-missing:job", 1))
	output, job := follow(t, r, deployJob())
	if got := state(t, r, web); job.State != "Failed" || got != "Failed" || !strings.Contains(output, "pull access denied") {
		t.Errorf("job = %+v, state = %s, want a failed job with the reason:\n%s", job, got, output)
	}
	if output != saved(job) {
		t.Error("the follower and the file have another output")
	}

	// An immediate exit with restart enabled can satisfy Compose --wait.
	if _, err := catalog.SaveService(ctx, r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: tag, Env: "CRASH=yes"}); err != nil {
		t.Fatal(err)
	}
	pull <- struct{}{}
	output, job = follow(t, r, deployJob())
	if job.State != "Failed" || state(t, r, web) != "Failed" || !strings.Contains(output, "restart") {
		t.Errorf("a crash loop must fail the deployment: %s\n%s", job.State, output)
	}

	// Another program of the server takes the port of the app while the
	// container does not run. Docker cannot start the app: the proxy would
	// send the visitors of the domain to that program, so the route goes.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	free.Close()
	_, port, _ := net.SplitHostPort(address)
	routes := t.TempDir()
	if r.Proxy, err = dashboard.New(ctx, r.db, routes, "", "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	public := func(image string) {
		t.Helper()
		if _, err := catalog.SaveService(ctx, r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: image, Env: "-", Ports: port + ":80", Domain: "site.example.com"}); err != nil {
			t.Fatal(err)
		}
	}
	public(tag)
	routed := func() bool {
		t.Helper()
		file, _ := os.ReadFile(filepath.Join(routes, "services.yml"))
		return strings.Contains(string(file), `"http://`+address+`"`)
	}
	pull <- struct{}{}
	if output, job = follow(t, r, deployJob()); job.State != "Done" || !routed() || !marked(t, r, web) {
		t.Fatalf("job = %+v, the proxy has the route: %v, want a deployed service with its route:\n%s", job, routed(), output)
	}
	docker("stop", containers()[0])
	thief, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer thief.Close()
	pull <- struct{}{}
	output, job = follow(t, r, deployJob())
	if job.State != "Failed" || !strings.Contains(output, "address already in use") || !strings.Contains(output, lost) {
		t.Errorf("job = %+v, want a failed job that tells about the port and the domain:\n%s", job, output)
	}
	if routed() || marked(t, r, web) {
		t.Errorf("the proxy has the route: %v, the database has it: %v, want no route to the port of another program", routed(), marked(t, r, web))
	}
	// A failure with the container from before keeps the site.
	thief.Close()
	pull <- struct{}{}
	if output, job = follow(t, r, deployJob()); job.State != "Done" || !routed() {
		t.Fatalf("job = %+v, the proxy has the route: %v, want the route again:\n%s", job, routed(), output)
	}
	public(strings.Replace(tag, ":job", "-missing:job", 1))
	if output, job = follow(t, r, deployJob()); job.State != "Failed" || !marked(t, r, web) || strings.Contains(output, lost) {
		t.Errorf("job = %+v, the database has the route: %v, want a failed job that keeps the site:\n%s", job, marked(t, r, web), output)
	}
}
