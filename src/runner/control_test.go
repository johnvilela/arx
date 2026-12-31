package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/catalog"
)

// act adds a job, waits for its end and returns its output and the job.
func act(t *testing.T, r *Runner, service int64, action string) (string, Job) {
	t.Helper()
	id, err := r.Add(t.Context(), service, action, "manual", "")
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	return follow(t, r, id)
}

func setState(t *testing.T, r *Runner, service int64, state string) {
	t.Helper()
	if err := catalog.SetState(t.Context(), r.db, service, state); err != nil {
		t.Fatal(err)
	}
}

func TestRunStopsStartsAndRestartsAService(t *testing.T) {
	r, web := start(t)
	docker(t, `echo "$@"; env`)
	setState(t, r, web, "Deployed")
	// The three actions need no secret: they work when the key of the
	// variables is lost.
	if err := os.Remove(filepath.Join(filepath.Dir(r.dir), "arx.db.key")); err != nil {
		t.Fatal(err)
	}
	var project string
	if err := r.db.QueryRow("SELECT 'arx-s'||run_id FROM services WHERE id=?", web).Scan(&project); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	for _, tc := range [][2]string{{"stop", "Stopped"}, {"start", "Deployed"}, {"restart", "Deployed"}, {"stop", "Stopped"}, {"restart", "Deployed"}} {
		action, want := tc[0], tc[1]
		output, job := act(t, r, web, action)
		if job.State != "Done" || job.Action != action {
			t.Errorf("%s: job = %+v, want a done job:\n%s", action, job, output)
		}
		// Docker finds the containers by the name of the project: a Compose
		// file would hide them.
		if line, _, _ := strings.Cut(output, "\n"); !strings.HasSuffix(line, " --project-name "+project+" --env-file /dev/null "+action) || strings.Contains(line, "--file") {
			t.Errorf("%s: Docker got %q", action, line)
		}
		if strings.Contains(output, secret) {
			t.Errorf("%s: the output shows the value of a variable:\n%s", action, output)
		}
		if got := state(t, r, web); got != want {
			t.Errorf("%s: state = %s, want %s", action, got, want)
		}
	}
}

// A saved edit and a failed deployment stay in view: only a deployment
// answers them.
func TestControlKeepsTheStateThatOnlyADeploymentChanges(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	run(t, r)
	for _, before := range []string{"Changed", "Failed"} {
		setState(t, r, web, before)
		for _, action := range []string{"stop", "start", "restart"} {
			if output, job := act(t, r, web, action); job.State != "Done" || output != "ran\n" {
				t.Errorf("%s of a service that is %s: job = %+v:\n%s", action, before, job, output)
			}
			if got := state(t, r, web); got != before {
				t.Errorf("%s: state = %s, want %s", action, got, before)
			}
		}
	}
}

func TestAFailedControlChangesNoState(t *testing.T) {
	r, web := start(t)
	docker(t, `echo "no container found"; env; exit 1`)
	run(t, r)
	for _, before := range []string{"Deployed", "Stopped"} {
		setState(t, r, web, before)
		for _, action := range []string{"stop", "start", "restart"} {
			output, job := act(t, r, web, action)
			if job.State != "Failed" || !strings.HasPrefix(output, "no container found\n") || !strings.HasSuffix(output, "\nexit status 1\n") || strings.Contains(output, secret) {
				t.Errorf("%s: job = %+v, want a failed job with the reason and no secret:\n%s", action, job, output)
			}
			if got := state(t, r, web); got != before {
				t.Errorf("%s: state = %s, want %s", action, got, before)
			}
		}
	}
}

// Docker has nothing of a draft. There, stop and restart would end without
// an error and without a container.
func TestAddRefusesToControlAServiceWithoutADeployment(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	calls := recording(t)
	run(t, r)
	refused := func(service int64) {
		t.Helper()
		for _, action := range []string{"start", "stop", "restart"} {
			if _, err := r.Add(ctx, service, action, "manual", ""); !errors.Is(err, catalog.ErrInvalid) || !strings.Contains(err.Error(), "not deployed yet") {
				t.Errorf("%s of the service %d that is %s: %v, want a refusal", action, service, state(t, r, web), err)
			}
		}
	}
	refused(web)
	refused(web + 1) // No such service.
	setState(t, r, web, "Deleting")
	refused(web)
	if jobs, err := Jobs(ctx, r.db, web); err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %+v, %v, want none", jobs, err)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran for a refused action: %v", err)
	}
	// A deployment that waits or runs comes first in the queue: the service
	// has containers when the next job starts.
	for _, before := range []string{"Deploying", "Deployed", "Stopped", "Changed", "Failed"} {
		setState(t, r, web, before)
		for _, action := range []string{"start", "stop", "restart"} {
			if _, job := act(t, r, web, action); job.State != "Done" {
				t.Errorf("%s of a service that is %s: job = %+v, want a done job", action, before, job)
			}
		}
	}
}

func TestControlFailsWhenTheDatabaseFails(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	setState(t, r, web, "Deployed")
	run(t, r)
	// The containers stopped, but the state cannot follow: the job tells it.
	if _, err := r.db.Exec("CREATE TRIGGER fixed BEFORE UPDATE OF state ON services BEGIN SELECT RAISE(ABORT,'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	if output, job := act(t, r, web, "stop"); job.State != "Failed" || !strings.HasPrefix(output, "ran\n") || !strings.Contains(output, "blocked") {
		t.Errorf("job = %+v, want a failed job with the reason:\n%s", job, output)
	}
	// A damaged table does not tell which containers the service has.
	if _, err := r.db.Exec("ALTER TABLE services RENAME COLUMN run_id TO lost"); err != nil {
		t.Fatal(err)
	}
	if output, job := act(t, r, web, "stop"); job.State != "Failed" || !strings.Contains(output, "run_id") || strings.Contains(output, "ran") {
		t.Errorf("job = %+v, want a failed job with the reason, and no Docker:\n%s", job, output)
	}
}

// A container from before the check can hold the port: the admin stops it
// here. Start and restart are refused like a deployment.
func TestRunStopsAServiceOnThePortOfArx(t *testing.T) {
	r, web := start(t)
	if _, err := catalog.SaveService(t.Context(), r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: "nginx", Ports: "9090:80"}); err != nil {
		t.Fatal(err)
	}
	setState(t, r, web, "Deployed")
	r.Port = 9090
	docker(t, `echo "Docker ran"`)
	run(t, r)
	for action, want := range map[string]string{"stop": "Done", "start": "Failed", "restart": "Failed"} {
		output, job := act(t, r, web, action)
		if job.State != want || strings.Contains(output, "Docker ran") != (want == "Done") {
			t.Errorf("%s: job = %+v, want a job that %s:\n%s", action, job, want, output)
		}
	}
}
