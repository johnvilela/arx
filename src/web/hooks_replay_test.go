package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"arx/src/catalog"
	"arx/src/proxy"
	"arx/src/runner"
	"arx/src/storage"
)

// server returns the way to call one server of arx many times, like call
// does one time: this server remembers the deliveries that it accepted.
func (s *site) server() func(path, body string, headers ...string) *httptest.ResponseRecorder {
	handler := NewServer(s.db, s.proxy, s.socket, s.jobs).Handler
	var caller atomic.Uint32
	return func(path, body string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.RemoteAddr = "192.0.2." + strconv.Itoa(int(caller.Add(1)%8)+1) + ":443"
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

// restart closes arx and its database, and starts arx on the same file.
func (s *site) restart(t *testing.T) {
	t.Helper()
	var path string
	err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path)
	if err == nil {
		err = s.db.Close()
	}
	if err == nil {
		s.db, err = storage.Open(path)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	if s.proxy, err = proxy.New(t.Context(), s.db, s.dir, ip, "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	s.jobs = runner.New(s.db, "/missing/docker.sock", s.logs)
}

// The attack: somebody keeps a signed delivery and sends it again after arx
// starts again.
func TestWebhookRemembersTheDeliveriesAfterARestart(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	app, service := appPush("org/app", "refs/heads/main", "one"), githubPush("refs/heads/main", "one")
	toService := []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, service)}
	s.deployed(t, "a delivery to the App", s.event("push", app), "Web")
	s.wantDeploy(t, s.call(path, service, toService...), 2)
	s.restart(t)
	s.repeated(t, "the delivery to the App after a restart", s.event("push", app))
	s.repeated(t, "the delivery to the service after a restart", s.call(path, service, toService...))
	s.wantJobs(t, 2)
	// The database has no signature that somebody can send.
	var known int
	hash := sha256.Sum256([]byte(signed(appSecret, app)))
	if err := s.db.QueryRow("SELECT count(*) FROM deliveries WHERE signature=?", hash[:]).Scan(&known); err != nil || known != 1 {
		t.Errorf("%d rows have the SHA-256 of the signature, %v, want 1", known, err)
	}
}

// fill makes the table of the deliveries full, after the ones that it has.
func (s *site) fill(t *testing.T, count int) {
	t.Helper()
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO deliveries(signature) SELECT randomblob(32) FROM n`, count); err != nil {
		t.Fatal(err)
	}
}

// deliveries returns all rows of the table, to compare them.
func (s *site) deliveries(t *testing.T) (rows string) {
	t.Helper()
	if err := s.db.QueryRow("SELECT ifnull(group_concat(id||hex(signature)), '') FROM (SELECT * FROM deliveries ORDER BY id)").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// The attack: a stranger sends many requests, so that arx forgets a
// delivery. Only a delivery that adds a job can take the place of another.
func TestWebhookForgetsNoDeliveryForAStranger(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	call := s.server()
	body := appPush("org/app", "refs/heads/main", "one")
	s.deployed(t, "a delivery", s.event("push", body), "Web")
	s.fill(t, 4095) // The delivery is the next one that arx forgets.
	before := s.deliveries(t)
	for i := range 300 {
		forged := appPush("org/app", "refs/heads/main", strconv.Itoa(i))
		for _, target := range []string{"/hooks/github", path} {
			if rec := call(target, forged, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed("wrong", forged)); rec.Code != http.StatusNotFound {
				t.Fatalf("a wrong signature = %d %q, want 404", rec.Code, rec.Body)
			}
		}
	}
	// A token is no signature: it adds a job and no delivery.
	s.wantDeploy(t, call(path, "", "Authorization", "Bearer "+secret), 2)
	if s.deliveries(t) != before {
		t.Error("requests without a correct signature changed the known deliveries")
	}
	// Somebody can also send a real delivery that adds no job again and again.
	idle := appPush("org/other", "refs/heads/main", "two")
	for range 30 {
		s.deployed(t, "a push to another repository", call("/hooks/github", idle, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, idle)))
	}
	s.repeated(t, "the delivery after the attack", s.event("push", body))
}

// arx remembers the last 4096 deliveries, and the table does not grow.
func TestWebhookRemembersTheLastDeliveries(t *testing.T) {
	s := connected(t)
	body := appPush("org/app", "refs/heads/main", "one")
	s.deployed(t, "a delivery", s.event("push", body), "Web")
	s.fill(t, 4096)
	s.repeated(t, "the delivery before 4096 others", s.event("push", body))
	s.fill(t, 1)
	s.deployed(t, "the delivery before 4097 others", s.event("push", body), "Web")
	s.fill(t, 5000)
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM deliveries").Scan(&count); err != nil || count != 4097 {
		t.Errorf("arx keeps %d deliveries, %v, want the newest one and 4096 before it", count, err)
	}
}

// Two copies come at the same time: one adds the job.
func TestWebhookDeploysOneTimeForTwoCopiesAtTheSameTime(t *testing.T) {
	s := connected(t)
	// Two servers share only the database: it must refuse the copy itself.
	servers := [2]func(path, body string, headers ...string) *httptest.ResponseRecorder{s.server(), s.server()}
	for round := range 30 {
		body := appPush("org/app", "refs/heads/main", strconv.Itoa(round))
		var answers [2]*httptest.ResponseRecorder
		var group sync.WaitGroup
		for i, call := range servers {
			group.Go(func() {
				answers[i] = call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
			})
		}
		group.Wait()
		if answers[0].Code == http.StatusOK {
			answers[0], answers[1] = answers[1], answers[0]
		}
		s.deployed(t, "one of two copies", answers[0], "Web")
		s.repeated(t, "the other copy", answers[1])
	}
	s.wantJobs(t, 30)
}

// When arx cannot remember a delivery, it does not deploy: the delivery
// would work again. When it cannot forget one that added no job, it tells.
func TestWebhookWhenTheDatabaseRefusesADelivery(t *testing.T) {
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	for trigger, repository := range map[string]string{"INSERT": "org/app", "DELETE": "org/other"} {
		if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE " + trigger + " ON deliveries BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
			t.Fatal(err)
		}
		if rec := s.event("push", appPush(repository, "refs/heads/main", trigger)); rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("a push to the App without %s = %d %q, want 500 without details", trigger, rec.Code, rec.Body)
		}
		if trigger == "INSERT" {
			body := githubPush("refs/heads/main", "one")
			if rec := s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)); rec.Code != http.StatusInternalServerError {
				t.Errorf("a push to the service = %d %q, want 500", rec.Code, rec.Body)
			}
		}
		if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
			t.Fatal(err)
		}
	}
	s.wantJobs(t, 0)
	if strings.Contains(output.String(), "sha256=") {
		t.Errorf("the log has a signature:\n%s", &output)
	}
}

// A caller that goes away before its job is in the queue can send the same
// delivery again.
func TestWebhookForgetsTheDeliveryOfACallerThatLeft(t *testing.T) {
	s := connected(t)
	h := newHooks(s.db, s.jobs, new(journal))
	ctx, leave := context.WithCancel(t.Context())
	first, err := h.first(ctx, "sha256=one", func() (bool, error) {
		leave()
		return false, ctx.Err()
	})
	if !first || !errors.Is(err, context.Canceled) {
		t.Errorf("first = %v, %v, want true and the error of the caller", first, err)
	}
	if rows := s.deliveries(t); rows != "" {
		t.Errorf("arx knows the delivery: %s", rows)
	}
}
