package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/proxy"
)

// routed returns a runner with the proxy, its service with a public domain
// and the file with the routes of the services.
func routed(t *testing.T) (r *Runner, web int64, file string) {
	t.Helper()
	r, web = start(t)
	dir := t.TempDir()
	var err error
	if r.Proxy, err = proxy.New(t.Context(), r.db, dir, "", "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec("UPDATE services SET ports='8200:80',domain='site.example.com'"); err != nil {
		t.Fatal(err)
	}
	return r, web, filepath.Join(dir, "services.yml")
}

// marked tells if the database has the domain of the service as public.
func marked(t *testing.T, r *Runner, web int64) (public bool) {
	t.Helper()
	if err := r.db.QueryRow("SELECT coalesce((SELECT published FROM services WHERE id=?),0)", web).Scan(&public); err != nil {
		t.Fatal(err)
	}
	return public
}

// wantRoute checks if the proxy has the route of the service. The database
// must say the same.
func wantRoute(t *testing.T, r *Runner, web int64, file, when string, want bool) {
	t.Helper()
	body, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if route, mark := strings.Contains(string(body), `"http://127.0.0.1:8200"`), marked(t, r, web); route != want || mark != want {
		t.Errorf("%s: the proxy has the route: %v, the database has it: %v, want %v", when, route, mark, want)
	}
}

// edit saves the service with another limit of memory, as the page does.
// The domain and the port stay.
func edit(t *testing.T, r *Runner, web int64, memory string) {
	t.Helper()
	if _, err := r.Proxy.Save(t.Context(), func(routes func(*sql.Tx) error) (int64, error) {
		return catalog.SaveService(t.Context(), r.db, catalog.Service{
			ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: "nginx", Ports: "8200:80", Domain: "site.example.com", Memory: memory,
		}, routes)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRoutes(t *testing.T) {
	r, web, file := routed(t)
	docker(t, "exit 0")
	run(t, r)
	wantRoute(t, r, web, file, "before the first deployment", false)
	for _, step := range []struct {
		action string
		public bool
	}{{"deploy", true}, {"stop", false}, {"start", true}, {"restart", true}, {"stop", false}, {"restart", true}, {"deploy", true}} {
		if out, job := act(t, r, web, step.action); job.State != "Done" {
			t.Fatal(step.action, out)
		}
		wantRoute(t, r, web, file, step.action, step.public)
	}
	if err := r.Remove(t.Context(), web); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, r, web, file, "delete", false)
}

// One push that does not build must not take the site away: the containers
// from before still run. The route stays during a deployment, and after one
// that failed or that the admin canceled.
func TestADeploymentKeepsTheRoute(t *testing.T) {
	r, web, file := routed(t)
	docker(t, "exit 0")
	run(t, r)
	if out, job := act(t, r, web, "deploy"); job.State != "Done" {
		t.Fatal(out)
	}
	wantRoute(t, r, web, file, "the first deployment", true)
	docker(t, "echo broken; exit 1")
	if out, job := act(t, r, web, "deploy"); job.State != "Failed" || state(t, r, web) != "Failed" {
		t.Fatalf("job = %+v, want a failed job and a failed service:\n%s", job, out)
	}
	wantRoute(t, r, web, file, "a deployment that failed", true)
	waiting(t)
	id, err := r.Add(t.Context(), web, "deploy", "webhook", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := watch(t, r, id)
	wantLine(t, output, "started\n")
	wantRoute(t, r, web, file, "during a deployment", true)
	if err := r.Cancel(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if job := job(); job.State != "Canceled" {
		t.Fatalf("job = %+v, want a canceled job", job)
	}
	wantRoute(t, r, web, file, "a deployment that the admin canceled", true)
}

// A start or a restart does not deploy the settings of an edit, and the
// service keeps the state Changed. The route stays as it was: the site does
// not go away, and a domain that was off does not come back before the
// deployment of the new settings.
func TestAControlAfterAnEditKeepsTheRouteAsItIs(t *testing.T) {
	r, web, file := routed(t)
	docker(t, "exit 0")
	run(t, r)
	for i, step := range []struct {
		action, state string
		public        bool
	}{
		{"deploy", "Deployed", true}, {"edit", "Changed", true}, {"restart", "Changed", true}, {"start", "Changed", true},
		{"stop", "Changed", false}, {"start", "Changed", false}, {"restart", "Changed", false}, {"deploy", "Deployed", true},
	} {
		if step.action == "edit" {
			edit(t, r, web, "64")
		} else if out, job := act(t, r, web, step.action); job.State != "Done" {
			t.Fatal(step.action, out)
		}
		if got := state(t, r, web); got != step.state {
			t.Fatalf("step %d, %s: state = %s, want %s", i, step.action, got, step.state)
		}
		wantRoute(t, r, web, file, step.action, step.public)
	}
}

// arx can stop in the middle of a job. Its next start reads the routes from
// the database: it keeps the route of a deployment that did not end, and it
// does not give back the route that a stop took away.
func TestTheNextStartOfArxKeepsTheRoutesOfItsLastJobs(t *testing.T) {
	for action, public := range map[string]bool{"deploy": true, "stop": false} {
		t.Run(action, func(t *testing.T) {
			r, web, file := routed(t)
			docker(t, "exit 0")
			stop := run(t, r)
			if out, job := act(t, r, web, "deploy"); job.State != "Done" {
				t.Fatal(out)
			}
			waiting(t)
			id, err := r.Add(t.Context(), web, action, "manual", "")
			if err != nil {
				t.Fatal(err)
			}
			output, _ := watch(t, r, id)
			wantLine(t, output, "started\n")
			stop()
			if got := state(t, r, web); got != "Failed" {
				t.Errorf("state = %s, want Failed", got)
			}
			// The file is lost too: only the database tells the routes.
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if r.Proxy, err = proxy.New(t.Context(), r.db, filepath.Dir(file), "", "http://127.0.0.1:8080"); err != nil {
				t.Fatal(err)
			}
			wantRoute(t, r, web, file, "the next start of arx", public)
		})
	}
}

// Docker frees the port of a service that stops or goes away. The route
// must be gone before that: the proxy would send the visitors of the domain
// to the next program on the port.
func TestTheRouteGoesBeforeDockerFreesThePort(t *testing.T) {
	r, web, file := routed(t)
	docker(t, "exit 0")
	run(t, r)
	deploy := func() {
		t.Helper()
		if out, job := act(t, r, web, "deploy"); job.State != "Done" {
			t.Fatal(out)
		}
		wantRoute(t, r, web, file, "a deployment", true)
	}
	deploy()
	open := waiting(t)
	id, err := r.Add(t.Context(), web, "stop", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := watch(t, r, id)
	wantLine(t, output, "started\n")
	wantRoute(t, r, web, file, "while Docker stops the containers", false)
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if job := job(); job.State != "Done" {
		t.Fatalf("job = %+v, want a done job", job)
	}
	docker(t, "exit 0")
	deploy()
	dir := t.TempDir()
	gate, started := filepath.Join(dir, "gate"), filepath.Join(dir, "started")
	docker(t, `echo started >> `+started+`; until rm `+gate+` 2>/dev/null || ! kill -0 $PPID 2>/dev/null; do sleep 0.01; done`)
	done := make(chan error, 1)
	go func() { done <- r.Remove(context.Background(), web) }()
	for end := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("Docker did not start")
		}
	}
	if got := state(t, r, web); got != "Deleting" {
		t.Errorf("state = %s, want Deleting", got)
	}
	wantRoute(t, r, web, file, "while Docker removes the containers", false)
	if err := pass(t, gate, done); err != nil {
		t.Fatal(err)
	}
}

// When the route cannot go, Docker must not free the port: the stop and the
// removal fail before Docker, and the route stays in the proxy and in the
// database.
func TestAWithdrawalThatFailsKeepsTheContainers(t *testing.T) {
	r, web, file := routed(t)
	calls := recording(t)
	run(t, r)
	if out, job := act(t, r, web, "deploy"); job.State != "Done" {
		t.Fatal(out)
	}
	// A second route: the file stays after the first one goes, so the proxy
	// needs a write, and a folder has the place of its temporary file.
	if _, err := r.db.Exec(`INSERT INTO services(project_id,name,kind,source,volumes,ports,domain,state,published)
		VALUES(1,'Other','image','nginx','','8300:80','other.example.com','Deployed',1)`); err != nil {
		t.Fatal(err)
	}
	block := file + ".tmp"
	if err := errors.Join(os.Mkdir(block, 0o700), os.Remove(calls)); err != nil {
		t.Fatal(err)
	}
	if out, job := act(t, r, web, "stop"); job.State != "Failed" || !strings.Contains(out, block) || state(t, r, web) != "Deployed" {
		t.Errorf("job = %+v, state = %s, want a failed job with the reason and the service as before:\n%s", job, state(t, r, web), out)
	}
	wantRoute(t, r, web, file, "a stop that could not take the route away", true)
	if err := r.Remove(t.Context(), web); err == nil || !strings.Contains(err.Error(), block) {
		t.Errorf("removal: %v, want the error of the file", err)
	}
	wantRoute(t, r, web, file, "a removal that could not take the route away", true)
	if got, err := os.ReadFile(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran: %s, %v", got, err)
	}
}

// arx can run without the proxy for a time. A stop or a removal in such a
// run takes the mark of the public domain away too: the next run with the
// proxy would give the route again, to a port that Docker freed.
func TestStopAndRemoveTakeTheMarkWithoutTheProxy(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	publish := func() {
		t.Helper()
		if _, err := r.db.Exec("UPDATE services SET ports='8200:80',domain='site.example.com',state='Deployed',published=1"); err != nil {
			t.Fatal(err)
		}
	}
	publish() // As a run with the proxy left it.
	calls := recording(t)
	run(t, r)
	// The database refuses the change: Docker must not free the port.
	room := full(t, r, "UPDATE OF published ON services")
	if out, job := act(t, r, web, "stop"); job.State != "Failed" || !strings.Contains(out, "the disk is full") {
		t.Errorf("job = %+v, want a failed job with the reason:\n%s", job, out)
	}
	if err := r.Remove(ctx, web); err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Errorf("removal: %v, want the error of the database", err)
	}
	if got, err := os.ReadFile(calls); !errors.Is(err, os.ErrNotExist) || !marked(t, r, web) {
		t.Errorf("Docker ran: %s, %v, the mark: %v, want no Docker and the mark", got, err, marked(t, r, web))
	}
	room()
	publish() // The removal that failed left the state Deleting.
	if out, job := act(t, r, web, "stop"); job.State != "Done" || marked(t, r, web) {
		t.Errorf("job = %+v, the mark: %v, want a done job and no mark:\n%s", job, marked(t, r, web), out)
	}
	// Nothing gives the mark without the proxy.
	if out, job := act(t, r, web, "start"); job.State != "Done" || state(t, r, web) != "Deployed" || marked(t, r, web) {
		t.Errorf("job = %+v, state = %s, the mark: %v, want a deployed service with no mark:\n%s", job, state(t, r, web), marked(t, r, web), out)
	}
	// A removal that Docker refuses keeps the service, without the mark.
	publish()
	docker(t, "exit 1")
	if err := r.Remove(ctx, web); !errors.Is(err, ErrDocker) || state(t, r, web) != "Deleting" || marked(t, r, web) {
		t.Errorf("removal: %v, state = %s, the mark: %v, want ErrDocker and a service in deletion with no mark", err, state(t, r, web), marked(t, r, web))
	}
	// The next run with the proxy has no route for it.
	dir := t.TempDir()
	if _, err := proxy.New(ctx, r.db, dir, "", "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "services.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the proxy has a route of a service in deletion: %v", err)
	}
}

// taken is a fake Docker after another program took the port of the app:
// the container cannot start, and the one from before is gone.
func taken(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
if [ "$3" = network ]; then exit 0; fi
if [ "$3" = container ]; then echo created; exit 0; fi
echo "failed to bind host port 127.0.0.1:8200/tcp: address already in use"; exit 1
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// A deployment makes the container again, and a restart stops it first: for
// a moment no program has the port of the app. Another program of the
// server can take it then. Docker fails, and the proxy would send the
// visitors of the domain to that program, with the certificate of the site.
// So a job that fails takes the route away when the app does not run.
func TestAFailedJobTakesTheRouteWhenTheAppDoesNotRun(t *testing.T) {
	r, web, file := routed(t)
	run(t, r)
	for _, action := range []string{"deploy", "restart", "start"} {
		docker(t, "exit 0")
		if out, job := act(t, r, web, "deploy"); job.State != "Done" {
			t.Fatal(out)
		}
		wantRoute(t, r, web, file, "a deployment", true)
		taken(t)
		out, job := act(t, r, web, action)
		if job.State != "Failed" || !strings.Contains(out, "address already in use") || !strings.Contains(out, "arx took its domain away") {
			t.Errorf("%s: job = %+v, want a failed job that tells why the domain is off:\n%s", action, job, out)
		}
		wantRoute(t, r, web, file, "a "+action+" that failed without the app", false)
	}
	// The first deployment has no route to lose: the output tells only what
	// Docker said.
	if _, err := r.db.Exec("UPDATE services SET state='Draft'"); err != nil {
		t.Fatal(err)
	}
	if out, job := act(t, r, web, "deploy"); job.State != "Failed" || strings.Contains(out, "domain") {
		t.Errorf("job = %+v, want a failed job with no word about the domain:\n%s", job, out)
	}
}

// When the route cannot go, the admin must know it: the output has the
// reason, and the database still tells that the domain is public.
func TestAFailedJobTellsThatTheRouteStays(t *testing.T) {
	r, web, file := routed(t)
	docker(t, "exit 0")
	run(t, r)
	if out, job := act(t, r, web, "deploy"); job.State != "Done" {
		t.Fatal(out)
	}
	// A second route and a folder in the place of the temporary file: see
	// TestAWithdrawalThatFailsKeepsTheContainers.
	if _, err := r.db.Exec(`INSERT INTO services(project_id,name,kind,source,volumes,ports,domain,state,published)
		VALUES(1,'Other','image','nginx','','8300:80','other.example.com','Deployed',1)`); err != nil {
		t.Fatal(err)
	}
	block := file + ".tmp"
	if err := os.Mkdir(block, 0o700); err != nil {
		t.Fatal(err)
	}
	taken(t)
	if out, job := act(t, r, web, "deploy"); job.State != "Failed" || !strings.Contains(out, block) || strings.Contains(out, "arx took its domain away") {
		t.Errorf("job = %+v, want a failed job with the error of the file:\n%s", job, out)
	}
	wantRoute(t, r, web, file, "a route that could not go", true)
}
