package runner

import (
	"errors"
	"testing"

	"arx/src/catalog"
)

// Only the admin deploys a new service, and a service that the admin
// stopped. The statement that adds the job has this check: a stop cannot
// come between the check and the job. The admin is never refused by it.
func TestAddRefusesAWebhookWhereOnlyTheAdminDeploys(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	refused := func(name string) {
		t.Helper()
		// Who is not the admin gets the check: also a name that arx does not know.
		for _, trigger := range []string{"webhook", "push", ""} {
			if id, err := r.Add(ctx, web, "deploy", trigger, "a push"); !errors.Is(err, catalog.ErrRefused) {
				t.Errorf("%s: a deployment by %q = job %d, %v, want a refusal", name, trigger, id, err)
			}
		}
	}
	admin := func(name, action string) int64 {
		t.Helper()
		id, err := r.Add(ctx, web, action, "manual", "")
		if err != nil {
			t.Fatalf("%s: the admin got %v for the action %s, want a job", name, err, action)
		}
		return id
	}
	end := func(state string) {
		t.Helper()
		if _, err := r.db.Exec("UPDATE jobs SET state='Done' WHERE state='Queued'"); err != nil {
			t.Fatal(err)
		}
		if err := catalog.SetState(ctx, r.db, web, state); err != nil {
			t.Fatal(err)
		}
	}
	// wantJob checks the newest job of the service.
	wantJob := func(name string, id int64, trigger, note string) {
		t.Helper()
		jobs, err := Jobs(ctx, r.db, web)
		if err != nil || jobs[0].ID != id || jobs[0].Trigger != trigger || jobs[0].Note != note {
			t.Errorf("%s: the newest job = %+v, %v, want the job %d by %q with the note %q", name, jobs[0], err, id, trigger, note)
		}
	}

	refused("a new service")
	first := admin("a new service", "deploy")
	// The deployment of the admin that waits stays the one of the admin.
	refused("a new service with a deployment that waits")
	wantJob("a new service", first, "manual", "")
	end("Deployed")

	deployment, err := r.Add(ctx, web, "deploy", "webhook", "a push")
	if err != nil {
		t.Fatalf("a deployed service: %v, want a job", err)
	}
	stop := admin("a deployed service", "stop")
	refused("a service with a stop that waits")
	if jobs, err := Jobs(ctx, r.db, web); err != nil || len(jobs) != 3 {
		t.Errorf("jobs = %+v, %v, want the first deployment, the one of the webhook and the stop", jobs, err)
	}
	// The admin takes the deployment that waits: it is before the stop.
	if id := admin("a service with a stop that waits", "deploy"); id != deployment {
		t.Errorf("the deployment of the admin = job %d, want the job %d that waits", id, deployment)
	}
	refused("a service with a stop behind a deployment")
	wantJob("a service with a stop that waits", stop, "manual", "")

	// The state alone does not tell: an edit takes the place of Stopped.
	for _, state := range []string{"Stopped", "Changed"} {
		end(state)
		refused("a stopped service in the state " + state)
	}
	end("Stopped")
	for _, action := range []string{"start", "restart", "deploy"} {
		admin("a stopped service", action)
	}
	// The admin asked for the service to run: a webhook deploys again.
	end("Stopped")
	refused("a service with the state Stopped")
	end("Deployed")
	if _, err := r.Add(ctx, web, "deploy", "webhook", "a push"); err != nil {
		t.Errorf("a service that the admin deployed again: %v, want a job", err)
	}
}
