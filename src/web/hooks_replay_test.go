package web

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"arx/src/catalog"
)

// server returns the way to call one server of arx many times, like call
// does one time: this server remembers the deliveries that it accepted.
func (s *site) server() func(path, body string, headers ...string) *httptest.ResponseRecorder {
	handler := NewServer(s.db, s.proxy, s.socket, s.jobs).Handler
	return func(path, body string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
}

// repeated checks that arx got the delivery before, and added no job.
func (s *site) repeated(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Body.String() != again {
		t.Errorf("%s = %d %q, want 200 and no second deployment", name, rec.Code, rec.Body)
	}
	var waiting int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE state='Queued'").Scan(&waiting); err != nil || waiting != 0 {
		t.Errorf("%s: %d jobs wait, %v, want none", name, waiting, err)
	}
}

// Somebody who saw a delivery of GitHub cannot make arx deploy with it again.
func TestWebhookDeploysOneTimeForADelivery(t *testing.T) {
	s, path, secret := hooked(t)
	call := s.server()
	body := githubPush("refs/heads/main", "one")
	github := func(body string, more ...string) *httptest.ResponseRecorder {
		return call(path, body, append(more, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body))...)
	}
	s.wantDeploy(t, github(body), 1)
	s.repeated(t, "the same delivery", github(body))
	s.repeated(t, "the same delivery with another ID", github(body, "X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958"))
	s.repeated(t, "the same delivery as GitLab", call(path, body, "X-Gitlab-Event", "Push Hook", "X-Hub-Signature-256", signed(secret, body)))
	s.repeated(t, "the same delivery with a wrong token", github(body, "Authorization", "Bearer wrong"))
	s.wantJobs(t, 1)
	// Another push is another delivery, and the first one stays known.
	other := githubPush("refs/heads/main", "two")
	s.wantDeploy(t, github(other), 2)
	s.repeated(t, "the first delivery after another", github(body))
	s.repeated(t, "the second delivery", github(other))
	// A caller with the secret itself always deploys: nobody else has it.
	s.wantDeploy(t, call(path, body, "X-GitHub-Event", "push", "Authorization", "Bearer "+secret, "X-Hub-Signature-256", signed(secret, body)), 3)
	s.wantDeploy(t, call(path, "", "Authorization", "Bearer "+secret), 4)
	s.wantDeploy(t, call(path, "", "Authorization", "Bearer "+secret), 5)
	s.wantDeploy(t, call(path, gitlabPush("refs/heads/main", "x"), "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret), 6)
	s.wantDeploy(t, call(path, gitlabPush("refs/heads/main", "x"), "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret), 7)

	// A delivery that added no job is not known: GitHub can send it again.
	dev := githubPush("refs/heads/dev", "three")
	for range 2 {
		if rec := github(dev); rec.Code != http.StatusOK || rec.Body.String() == again {
			t.Errorf("a push to another branch = %d %q, want 200 for another branch", rec.Code, rec.Body)
		}
	}
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
		t.Fatal(err)
	}
	failed := githubPush("refs/heads/main", "four")
	for range 2 {
		if rec := github(failed); rec.Code != http.StatusInternalServerError {
			t.Errorf("a push with a queue that takes no job = %d %q, want 500", rec.Code, rec.Body)
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER broken; UPDATE services SET state='Deleting'"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		refused(t, "a push to a service in deletion", github(failed), call("/hooks/1", ""))
	}
	if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	s.wantDeploy(t, github(failed), 8)
	s.repeated(t, "the delivery that worked at last", github(failed))

	// The same delivery from many places at the same time: one deployment.
	burst := githubPush("refs/heads/main", "five")
	answers := make([]*httptest.ResponseRecorder, 8)
	var group sync.WaitGroup
	for i := range answers {
		group.Go(func() { answers[i] = github(burst) })
	}
	group.Wait()
	accepted := 0
	for _, rec := range answers {
		if rec.Code == http.StatusAccepted {
			accepted++
		} else if rec.Code != http.StatusOK || rec.Body.String() != again {
			t.Errorf("one of many = %d %q, want 202 or 200 for a known delivery", rec.Code, rec.Body)
		}
	}
	if accepted != 1 {
		t.Errorf("%d of 8 deliveries at the same time got a deployment, want 1", accepted)
	}
	s.wantJobs(t, 9)
}

func TestAppDeploysOneTimeForADelivery(t *testing.T) {
	s := connected(t)
	s.add(t, catalog.Service{Name: "Api", Source: "https://github.com/org/app", Branch: "main", OnPush: true})
	call := s.server()
	github := func(body string) *httptest.ResponseRecorder {
		return call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
	}
	body := appPush("org/app", "refs/heads/main", "one")
	s.deployed(t, "a delivery", github(body), "Web", "Api")
	s.repeated(t, "the same delivery", github(body))
	s.repeated(t, "the same delivery again", github(body))
	s.deployed(t, "another delivery", github(appPush("org/app", "refs/heads/main", "two")), "Web", "Api")
	s.repeated(t, "the first delivery after another", github(body))

	// A delivery that added no job, or not all of them, is not known.
	other := appPush("org/other", "refs/heads/main", "three")
	s.deployed(t, "a push to another repository", github(other))
	s.deployed(t, "a push to another repository again", github(other))
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON jobs WHEN NEW.service_id=2 BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
		t.Fatal(err)
	}
	half := appPush("org/app", "refs/heads/main", "four")
	for range 2 {
		if rec := github(half); rec.Code != http.StatusInternalServerError {
			t.Errorf("a push with a job that fails = %d %q, want 500", rec.Code, rec.Body)
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	s.deployed(t, "the delivery that failed before", github(half), "Web", "Api")
	s.repeated(t, "the delivery that worked at last", github(half))
	// The secret of a service is another secret: its delivery is another one.
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	s.wantDeploy(t, call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)), 4)
	s.repeated(t, "the same delivery to the service", call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)))
}

// arx remembers the last 256 deliveries, until it starts again.
func TestWebhookRemembersTheLastDeliveries(t *testing.T) {
	s := connected(t)
	call := s.server()
	github := func(i int) *httptest.ResponseRecorder {
		body := appPush("org/app", "refs/heads/main", "commit "+strconv.Itoa(i))
		return call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
	}
	for i := range 257 {
		if rec := github(i); rec.Code != http.StatusAccepted {
			t.Fatalf("delivery %d = %d %q, want 202", i, rec.Code, rec.Body)
		}
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 257; i++ {
		if rec := github(i); rec.Code != http.StatusOK || rec.Body.String() != again {
			t.Fatalf("delivery %d again = %d %q, want 200 for a known delivery", i, rec.Code, rec.Body)
		}
	}
	s.deployed(t, "the oldest of 257 deliveries", github(0), "Web")
	s.repeated(t, "the oldest delivery again", github(0))
	// Now the second one is the oldest that arx forgot.
	s.deployed(t, "the second of 258 deliveries", github(1), "Web")
	// Another start of arx knows no delivery.
	s.deployed(t, "a delivery after a new start", s.event("push", appPush("org/app", "refs/heads/main", "commit 200")), "Web")
}
