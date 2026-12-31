package web

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"arx/src/catalog"
)

// The settings of a Git service choose if a push deploys it.
func TestServiceFormHasDeployOnPush(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	const on, off = `<input type="checkbox" name="on_push" checked>`, `<input type="checkbox" name="on_push">`
	want := func(stored bool, box string) {
		t.Helper()
		service, err := catalog.Get(t.Context(), s.db, 1)
		_, page := s.get("/services/1")
		if err != nil || service.OnPush != stored || !strings.Contains(page, box) {
			t.Errorf("deploy on push = %v, %v, want %v and %q on the page:\n%s", service.OnPush, err, stored, box, page)
		}
	}
	// The form of a new service has it on, and shows it with the branch.
	_, list := s.get("/projects")
	wantText(t, list, `<label class="git">`+on+` Deploy on push</label>`)
	const kind, source = "git", "https://github.com/org/repo"
	saveService(t, s, 303, "0", "kind", kind, "source", source, "on_push", "on")
	want(true, on)
	// A box without a mark sends nothing.
	saveService(t, s, 303, "1", "kind", kind, "source", source)
	want(false, off)
	saveService(t, s, 303, "1", "kind", kind, "source", source, "on_push", "on")
	want(true, on)
}

const appSecret = "the-webhook-secret-of-the-App"

// connected is the shop with the GitHub App, where the service Web builds
// the branch main of github.com/org/app and deploys on a push, after its
// first deployment.
func connected(t *testing.T) *site {
	t.Helper()
	s := shop(t)
	if _, err := s.db.Exec("UPDATE services SET kind='git',source='https://github.com/org/app',branch='main',on_push=1,state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SetSecret(t.Context(), s.db, "github-hook", appSecret); err != nil {
		t.Fatal(err)
	}
	return s
}

// add makes more Git services in the shop, after their first deployment.
func (s *site) add(t *testing.T, services ...catalog.Service) {
	t.Helper()
	for _, service := range services {
		service.ProjectID, service.Kind = 1, "git"
		id, err := catalog.SaveService(t.Context(), s.db, service)
		if err == nil {
			err = catalog.SetState(t.Context(), s.db, id, "Deployed")
		}
		if err != nil {
			t.Fatal(service.Name, err)
		}
	}
}

// appPush is the part of a push event that the App of GitHub sends. The
// default branch of the repository is trunk.
func appPush(repository, ref, message string) string {
	body, _ := json.Marshal(map[string]any{
		"ref": ref, "after": commit, "deleted": false,
		"repository":   map[string]string{"full_name": repository, "default_branch": "trunk"},
		"head_commit":  map[string]string{"id": commit, "message": message},
		"installation": map[string]int{"id": 1},
	})
	return string(body)
}

// event sends an event like GitHub does, signed with the secret of the App.
func (s *site) event(event, body string) *httptest.ResponseRecorder {
	return s.call("/hooks/github", body, "X-GitHub-Event", event, "X-Hub-Signature-256", signed(appSecret, body))
}

// deployed checks the answer to an event and the services that got a job
// that waits, in the order of their IDs. Then it ends these jobs.
func (s *site) deployed(t *testing.T, name string, rec *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	status, answer := http.StatusOK, "No service deploys on this event.\n"
	if len(want) > 0 {
		status, answer = http.StatusAccepted, fmt.Sprintf("Deployments in the queue: %d.\n", len(want))
	}
	if rec.Code != status || rec.Body.String() != answer {
		t.Errorf("%s = %d %q, want %d %q", name, rec.Code, rec.Body, status, answer)
	}
	rows, err := s.db.Query(`SELECT s.name FROM jobs j JOIN services s ON s.id=j.service_id
		WHERE j.state='Queued' AND j.action='deploy' AND j.trigger='webhook' ORDER BY s.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var service string
		if err := rows.Scan(&service); err != nil {
			t.Fatal(err)
		}
		got = append(got, service)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s deploys %q, want %q", name, got, want)
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
}

func TestAppPushDeploysTheServicesOfTheRepository(t *testing.T) {
	s := connected(t)
	s.add(t,
		catalog.Service{Name: "Api", Source: "https://github.com/ORG/App.git", OnPush: true}, // The default branch.
		catalog.Service{Name: "Off", Source: "https://github.com/org/app", Branch: "main"},
		catalog.Service{Name: "Lab", Source: "https://gitlab.com/org/app", Branch: "main", OnPush: true},
		catalog.Service{Name: "Two", Source: "https://github.com/org/app2", Branch: "main", OnPush: true},
		catalog.Service{Name: "Pre", Source: "https://github.com/xorg/app", Branch: "main", OnPush: true},
	)
	push := func(repository, ref string) *httptest.ResponseRecorder {
		return s.event("push", appPush(repository, ref, "Fix the bug\n\nThe details."))
	}
	s.deployed(t, "a push to main", push("org/app", "refs/heads/main"), "Web")
	if job := s.wantJobs(t, 1); job.Note != "1234567 Fix the bug" {
		t.Errorf("note = %q", job.Note)
	}
	s.deployed(t, "a push to the default branch", push("Org/APP", "refs/heads/trunk"), "Api")
	s.deployed(t, "a push to a longer name", push("org/app2", "refs/heads/main"), "Two")
	s.deployed(t, "a push to a longer owner", push("xorg/app", "refs/heads/main"), "Pre")
	s.deployed(t, "a push to another branch", push("org/app", "refs/heads/dev"))
	s.deployed(t, "a push to a branch that starts so", push("org/app", "refs/heads/main/x"))
	s.deployed(t, "a tag", push("org/app", "refs/tags/main"))
	s.deployed(t, "a push to another repository", push("other/app", "refs/heads/main"))
	s.deployed(t, "a push to a shorter name", push("org/ap", "refs/heads/main"))
	s.deployed(t, "a push without a repository", s.event("push", `{"ref":"refs/heads/main","head_commit":{"id":"1234567"}}`))
	s.deployed(t, "a deleted branch", s.event("push", `{"ref":"refs/heads/main","deleted":true,"head_commit":null,"repository":{"full_name":"org/app","default_branch":"main"}}`))
	s.deployed(t, "a ping", s.event("ping", `{"zen":"Keep it logically awesome.","hook_id":1}`))
	s.deployed(t, "another event", s.event("issues", appPush("org/app", "refs/heads/main", "x")))
	s.deployed(t, "a new installation", s.event("installation", `{"action":"created","repositories":[{"full_name":"org/app"}]}`))
	s.deployed(t, "the push event of GitLab", s.call("/hooks/github", appPush("org/app", "refs/heads/main", "x"),
		"X-Gitlab-Event", "Push Hook", "X-Hub-Signature-256", signed(appSecret, appPush("org/app", "refs/heads/main", "x"))))
	s.deployed(t, "no event", s.call("/hooks/github", appPush("org/app", "refs/heads/main", "x"),
		"X-Hub-Signature-256", signed(appSecret, appPush("org/app", "refs/heads/main", "x"))))

	// All services of the repository with this branch, but not the one where it is off.
	if _, err := s.db.Exec("UPDATE services SET branch='main' WHERE name='Api'"); err != nil {
		t.Fatal(err)
	}
	s.deployed(t, "a push for two services", push("org/app", "refs/heads/main"), "Web", "Api")
	if _, err := s.db.Exec("UPDATE services SET on_push=0 WHERE name='Web'"); err != nil {
		t.Fatal(err)
	}
	s.deployed(t, "a push with the setting off", push("org/app", "refs/heads/main"), "Api")
	// A service in deletion gets no job, and the others get theirs.
	if _, err := s.db.Exec("UPDATE services SET on_push=1; UPDATE services SET state='Deleting' WHERE name='Web'"); err != nil {
		t.Fatal(err)
	}
	s.deployed(t, "a push with a service in deletion", push("org/app", "refs/heads/main"), "Api", "Off")
	if _, err := s.db.Exec("UPDATE services SET state='Deleting'"); err != nil {
		t.Fatal(err)
	}
	s.deployed(t, "a push with all services in deletion", push("org/app", "refs/heads/main"))
}

// GitHub says which repository got the push. The name is only a name.
func TestAppPushWithANameThatIsNotARepository(t *testing.T) {
	s := connected(t)
	s.add(t, catalog.Service{Name: "Lab", Source: "https://gitlab.com/lab/app", Branch: "main", OnPush: true})
	for _, name := range []string{
		"org/../app", "org/app/../app", "../org/app", "org/app/", "org/app%", "org/%", "%/%", "%", "org/app\n", "org/app\nx", "org\r\n/app",
		"org/app\x00", "org/app?x=1", "org/app#main", "org/app' OR 1=1 --", "https://github.com/org/app", "org/" + strings.Repeat("a", 296),
		"org/" + strings.Repeat("a", 600), "org/app2", "org/ap", "xorg/app", "rg/app", "org/app.git", "o_g/app", "lab/app", "",
	} {
		s.deployed(t, fmt.Sprintf("a push to %q", name), s.event("push", appPush(name, "refs/heads/main", "x")))
	}
	for _, body := range []string{
		`{"ref":"refs/heads/main","head_commit":{"id":"1234567"},"repository":{"full_name":["org/app"]}}`,
		`{"ref":"refs/heads/main","head_commit":{"id":"1234567"},"repository":"org/app"}`,
		"payload=%7B%22ref%22%3A%22refs%2Fheads%2Fmain%22%7D", "", "[]",
	} {
		rec := s.event("push", body)
		if rec.Code != http.StatusBadRequest || rec.Body.String() != "The body is not JSON. Choose the content type application/json.\n" {
			t.Errorf("the body %q = %d %q, want 400", body, rec.Code, rec.Body)
		}
	}
	if rec := s.event("ping", "payload=%7B%22zen%22%3A%22x%22%7D"); rec.Code != http.StatusBadRequest {
		t.Errorf("a ping as a form = %d, want 400", rec.Code)
	}
	s.deployed(t, "at the end", s.event("ping", "{}"))
}

func TestAppHookRefusesWithoutTheSignatureOfTheApp(t *testing.T) {
	s := connected(t)
	// The service also has its own webhook.
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	body := appPush("org/app", "refs/heads/main", "a private commit message")
	good := signed(appSecret, body)
	unknown := s.call("/hooks/1", body)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown webhook = %d, want 404", unknown.Code)
	}
	for name, headers := range map[string][]string{
		"no signature":                       nil,
		"a wrong signature":                  {"X-Hub-Signature-256", "sha256=" + strings.Repeat("0", 64)},
		"an empty signature":                 {"X-Hub-Signature-256", ""},
		"a signature without a value":        {"X-Hub-Signature-256", "sha256="},
		"a signature without the algorithm":  {"X-Hub-Signature-256", strings.TrimPrefix(good, "sha256=")},
		"a short signature":                  {"X-Hub-Signature-256", good[:20]},
		"a long signature":                   {"X-Hub-Signature-256", good + "0"},
		"an upper case signature":            {"X-Hub-Signature-256", "sha256=" + strings.ToUpper(strings.TrimPrefix(good, "sha256="))},
		"an upper case algorithm":            {"X-Hub-Signature-256", "SHA256=" + strings.TrimPrefix(good, "sha256=")},
		"the signature of another body":      {"X-Hub-Signature-256", signed(appSecret, body+" ")},
		"the signature of no body":           {"X-Hub-Signature-256", signed(appSecret, "")},
		"a signature with an empty secret":   {"X-Hub-Signature-256", signed("", body)},
		"SHA-1 in the new header":            {"X-Hub-Signature-256", "sha1=" + sign(sha1.New, appSecret, body)},
		"SHA-1 in the old header":            {"X-Hub-Signature", "sha1=" + sign(sha1.New, appSecret, body)},
		"SHA-256 in the old header":          {"X-Hub-Signature", good},
		"the secret as the signature":        {"X-Hub-Signature-256", appSecret},
		"the secret as a bearer token":       {"Authorization", "Bearer " + appSecret},
		"the secret as the token of GitLab":  {"X-Gitlab-Token", appSecret},
		"the signature of a service webhook": {"X-Hub-Signature-256", signed(secret, body)},
		"the bearer token of a service":      {"Authorization", "Bearer " + secret},
		"the GitLab token of a service":      {"X-Gitlab-Token", secret},
	} {
		refused(t, name, s.call("/hooks/github", body, append(headers, "X-GitHub-Event", "push")...), unknown)
	}
	// The secret is never in an address.
	for _, query := range []string{"?secret=", "?token=", "?X-Hub-Signature-256="} {
		refused(t, "the secret in the address", s.call("/hooks/github"+query+appSecret, body, "X-GitHub-Event", "push"), unknown)
	}
	// More than 1 MiB, also with the signature.
	big := strings.Repeat(" ", 2<<20) + body
	refused(t, "a big signed body", s.call("/hooks/github", big, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, big)), unknown)
	// The secret of the App does not open the webhook of a service.
	for name, headers := range map[string][]string{
		"the signature of the App":    {"X-Hub-Signature-256", good},
		"the App secret as a bearer":  {"Authorization", "Bearer " + appSecret},
		"the App secret as a GitLab":  {"X-Gitlab-Token", appSecret},
		"the address of the App hook": {"X-Hub-Signature-256", signed(secret, body)},
	} {
		target := path
		if name == "the address of the App hook" {
			target = "/hooks/github"
		}
		refused(t, name+" for the webhook of a service", s.call(target, body, append(headers, "X-GitHub-Event", "push")...), unknown)
	}
	s.wantJobs(t, 0)

	// Without the App, nothing opens the address: also not the signature of
	// the old secret or of an empty one.
	if err := catalog.SetSecret(t.Context(), s.db, "github-hook", ""); err != nil {
		t.Fatal(err)
	}
	refused(t, "the old secret without the App", s.call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", good), unknown)
	refused(t, "an empty secret without the App", s.call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed("", body)), unknown)
	refused(t, "no signature without the App", s.call("/hooks/github", body, "X-GitHub-Event", "push"), unknown)
	req := httptest.NewRequest("POST", "/hooks/github", unread{t})
	req.Header.Set("X-Hub-Signature-256", good)
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	refused(t, "a body without the App", rec, unknown)
	s.wantJobs(t, 0)
	if text := output.String(); text != "" {
		t.Errorf("the log has a text for a refused request:\n%s", text)
	}
}

// A new Git service deploys on a push from its first save on, and a push
// can come before the admin set its variables or its limits. So the first
// deployment is by the admin. And a push does not start what the admin
// stopped.
func TestWebhooksNeverDeployANewOrAStoppedService(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	call := s.server()
	const idle = "arx does not deploy a new or a stopped service by itself. Deploy it on its page first.\n"
	state := func(state, service string) {
		t.Helper()
		if _, err := s.db.Exec("UPDATE services SET state=? WHERE name=?", state, service); err != nil {
			t.Fatal(err)
		}
	}
	requests := map[string]func(branch, message string) *httptest.ResponseRecorder{
		"a script": func(string, string) *httptest.ResponseRecorder {
			return call(path, "", "Authorization", "Bearer "+secret)
		},
		"a push of GitLab": func(branch, message string) *httptest.ResponseRecorder {
			return call(path, gitlabPush("refs/heads/"+branch, message), "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret)
		},
		"a push of GitHub": func(branch, message string) *httptest.ResponseRecorder {
			body := githubPush("refs/heads/"+branch, message)
			return call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body))
		},
		"a push to the App": func(branch, message string) *httptest.ResponseRecorder {
			body := appPush("org/app", "refs/heads/"+branch, message)
			return call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
		},
	}
	for _, now := range []string{"Draft", "Stopped"} {
		state(now, "Web")
		for name, request := range requests {
			if rec := request("main", "one"); rec.Code != http.StatusOK || rec.Body.String() != idle {
				t.Errorf("%s for a service in the state %s = %d %q, want 200 and the reason", name, now, rec.Code, rec.Body)
			}
			// Another branch is the first reason.
			if rec := request("dev", "one"); name != "a script" && (rec.Code != http.StatusOK || rec.Body.String() == idle) {
				t.Errorf("%s to another branch for a service in the state %s = %d %q, want 200 for the branch", name, now, rec.Code, rec.Body)
			}
		}
		s.wantJobs(t, 0)
	}
	// After the admin deployed it, every state gets its push: also the push
	// that came too early, when GitHub sends it again.
	for i, now := range []string{"Deployed", "Changed", "Failed", "Deploying"} {
		state(now, "Web")
		for name, request := range requests {
			if rec := request("main", []string{"one", "two", "three", "four"}[i]); rec.Code != http.StatusAccepted {
				t.Errorf("%s for a service in the state %s = %d %q, want 202", name, now, rec.Code, rec.Body)
			}
			if job := s.wantJobs(t, 1); job.State != "Queued" {
				t.Errorf("%s for a service in the state %s: job = %+v, want one that waits", name, now, job)
			}
			if _, err := s.db.Exec("DELETE FROM jobs"); err != nil {
				t.Fatal(err)
			}
		}
	}

	// The App deploys the other services of the repository, and tells the
	// reason only when no service deploys.
	s.add(t, catalog.Service{Name: "Api", Source: "https://github.com/org/app", Branch: "main", OnPush: true},
		catalog.Service{Name: "Dev", Source: "https://github.com/org/app", Branch: "dev", OnPush: true})
	state("Draft", "Api")
	state("Stopped", "Dev")
	s.deployed(t, "a push for a service that runs and a new one", requests["a push to the App"]("main", "five"), "Web")
	if rec := requests["a push to the App"]("dev", "six"); rec.Code != http.StatusOK || rec.Body.String() != idle {
		t.Errorf("a push for a stopped service = %d %q, want 200 and the reason", rec.Code, rec.Body)
	}
	s.deployed(t, "a push to a branch of no service", requests["a push to the App"]("other", "seven"))
	state("Draft", "Web")
	if rec := requests["a push to the App"]("main", "eight"); rec.Code != http.StatusOK || rec.Body.String() != idle {
		t.Errorf("a push for two new services = %d %q, want 200 and the reason", rec.Code, rec.Body)
	}
	s.deployed(t, "the pushes for new and stopped services", s.event("ping", "{}"))
}

// The admin stops a service with a job. A push does not start the service
// again, in whatever state the stop found it, and also after a change of
// its settings.
func TestWebhooksDoNotStartWhatTheAdminStopped(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	count := 0
	// requests sends a push to the App and a script to the webhook.
	requests := func() []*httptest.ResponseRecorder {
		count++
		return []*httptest.ResponseRecorder{s.event("push", appPush("org/app", "refs/heads/main", strconv.Itoa(count))), s.call(path, "", "Authorization", "Bearer "+secret)}
	}
	stopped := func(name string) {
		t.Helper()
		for _, rec := range requests() {
			if rec.Code != http.StatusOK || rec.Body.String() != onlyAdmin {
				t.Errorf("%s = %d %q, want 200 and the reason", name, rec.Code, rec.Body)
			}
		}
	}
	runs := func(name string) {
		t.Helper()
		for _, rec := range requests() {
			if rec.Code != http.StatusAccepted {
				t.Errorf("%s = %d %q, want 202", name, rec.Code, rec.Body)
			}
		}
		if _, err := s.db.Exec("DELETE FROM jobs WHERE trigger='webhook'"); err != nil {
			t.Fatal(err)
		}
	}
	// job adds a job like the button of the admin does, in this state.
	job := func(action, state string) {
		t.Helper()
		id, err := s.jobs.Add(t.Context(), 1, action, "manual", "")
		if err == nil {
			_, err = s.db.Exec("UPDATE jobs SET state=? WHERE id=?", state, id)
		}
		if err != nil {
			t.Fatal(action, err)
		}
	}
	for _, state := range []string{"Changed", "Failed", "Deployed"} {
		s.setState(t, state)
		runs("a service in the state " + state)
		job("stop", "Queued")
		stopped("a service in the state " + state + " with a stop that waits")
		if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
			t.Fatal(err)
		}
		stopped("a service in the state " + state + " after a stop")
		job("start", "Failed")
		stopped("a service in the state " + state + " after a start that failed")
		job("restart", "Failed")
		stopped("a service in the state " + state + " after a restart that failed")
		// The admin took the deployment back.
		job("deploy", "Canceled")
		stopped("a service in the state " + state + " after a deployment that the admin canceled")
		// The admin asked for a deployment: a push with the correction deploys.
		job("deploy", "Failed")
		runs("a service in the state " + state + " after a deployment of the admin that failed")
		job("stop", "Failed")
		runs("a service in the state " + state + " after a failed deployment and a stop that failed")
		job("stop", "Done")
		stopped("a service in the state " + state + " after a second stop")
		job("start", "Done")
		runs("a service in the state " + state + " after a start")
	}
	// The stop makes the state Stopped, and a change of the settings takes it away.
	s.setState(t, "Stopped")
	job("stop", "Done")
	if _, err := catalog.SaveService(t.Context(), s.db, catalog.Service{ID: 1, ProjectID: 1, Name: "Web", Kind: "git", Source: "https://github.com/org/app", Branch: "main", OnPush: true}); err != nil {
		t.Fatal(err)
	}
	stopped("a stopped service after a change of its settings")
	job("stop", "Failed")
	stopped("a stopped service after a second stop that failed")
	job("deploy", "Done")
	runs("a service that the admin deployed again")
	// A stop that failed, or that the admin canceled, did not stop the service.
	job("stop", "Failed")
	runs("a service after a stop that failed")
	id, err := s.jobs.Add(t.Context(), 1, "stop", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	stopped("a service with a new stop that waits")
	if err := s.jobs.Cancel(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	runs("a service after a stop that the admin canceled")
	// And a start of the admin that waits ends the stop: the admin wants the
	// service to run.
	job("stop", "Done")
	stopped("a service after the last stop")
	job("start", "Queued")
	runs("a stopped service with a start that waits")
}

// Without the key file, arx cannot open the secret of a webhook. A caller
// must not learn from this that the webhook is there, and cannot fill the log.
func TestWebhooksWithoutTheKeyAnswerLikeNoWebhook(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	var key string
	if err := s.db.QueryRow("SELECT file||'.key' FROM pragma_database_list WHERE name='main'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	unknown := s.call("/hooks/1", "")
	body := appPush("org/app", "refs/heads/main", "x")
	for _, damage := range []struct {
		name string
		do   func() error
	}{
		{"a key that others can read", func() error { return os.Chmod(key, 0o644) }},
		{"a lost key", func() error { return os.Remove(key) }},
	} {
		if err := damage.do(); err != nil {
			t.Fatal(err)
		}
		refused(t, damage.name+": a script", s.call(path, "", "Authorization", "Bearer "+secret), unknown)
		refused(t, damage.name+": a push to the service", s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)), unknown)
		refused(t, damage.name+": a push to the App", s.event("push", body), unknown)
		refused(t, damage.name+": a ping to the App", s.event("ping", "{}"), unknown)
		// arx reads no body for a secret that it cannot check.
		for _, target := range []string{path, "/hooks/github"} {
			req := httptest.NewRequest("POST", target, unread{t})
			req.Header.Set("Authorization", "Bearer "+secret)
			rec := httptest.NewRecorder()
			NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
			refused(t, damage.name+": a body for "+target, rec, unknown)
		}
	}
	s.wantJobs(t, 0)
	if text := output.String(); text != "" {
		t.Errorf("the log has a text for a request without the key:\n%s", text)
	}
}

func TestAppHookAcceptsOnlyPostFromAServer(t *testing.T) {
	s := connected(t)
	body := appPush("org/app", "refs/heads/main", "x")
	for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE"} {
		req := httptest.NewRequest(method, "/hooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-Hub-Signature-256", signed(appSecret, body))
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s = %d, want a redirect to /login", method, rec.Code)
		}
	}
	// A page of another site cannot send the event in a browser.
	for _, header := range [][2]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "https://evil.example"}} {
		rec := s.call("/hooks/github", body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body), header[0], header[1])
		if rec.Code != http.StatusForbidden {
			t.Errorf("a browser with %s: %s = %d, want 403", header[0], header[1], rec.Code)
		}
	}
	s.deployed(t, "the refused requests", s.event("ping", "{}"))
	s.deployed(t, "GitHub", s.event("push", body), "Web")
}

// A burst of pushes makes one deployment that waits for each service.
func TestAppPushKeepsOneWaitingJobForEachService(t *testing.T) {
	s := connected(t)
	s.add(t, catalog.Service{Name: "Api", Source: "https://github.com/org/app", Branch: "main", OnPush: true})
	for i := range 20 {
		rec := s.event("push", appPush("org/app", "refs/heads/main", "commit "+strconv.Itoa(i)))
		if rec.Code != http.StatusAccepted || rec.Body.String() != "Deployments in the queue: 2.\n" {
			t.Fatalf("push %d = %d %q, want 202 for 2 services", i, rec.Code, rec.Body)
		}
	}
	var jobs int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE note='1234567 commit 19'").Scan(&jobs); err != nil || jobs != 2 {
		t.Errorf("%d jobs with the note of the last push, %v, want 2", jobs, err)
	}
	s.deployed(t, "the last push", s.event("push", appPush("org/app", "refs/heads/main", "commit 20")), "Web", "Api")
}

// The commit message comes from somebody who can push: it stays a text.
func TestAppPushNoteIsPlainText(t *testing.T) {
	s := connected(t)
	const script = `<script>alert(1)</script><img src=x onerror=alert(2)>`
	s.event("push", appPush("org/app", "refs/heads/main", script+"\nsecond line"))
	job := s.wantJobs(t, 1)
	if job.Note != "1234567 "+script {
		t.Errorf("note = %q", job.Note)
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{"/services/1", "/jobs/" + strconv.FormatInt(job.ID, 10)} {
		_, body := s.get(page)
		wantText(t, body, "1234567 &lt;script&gt;alert(1)&lt;/script&gt;&lt;img src=x onerror=alert(2)&gt;")
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img src=x") || strings.Contains(body, "second line") {
			t.Errorf("%s has the HTML of the commit message, or its second line:\n%s", page, body)
		}
	}
}

func TestAppHookHidesDatabaseErrors(t *testing.T) {
	s := connected(t)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	check := func(name string) {
		t.Helper()
		rec := s.event("push", appPush("org/app", "refs/heads/main", "a private commit message"))
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, rec.Code, rec.Body)
		}
	}
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	check("without the jobs")
	if _, err := s.db.Exec("ALTER TABLE services RENAME COLUMN on_push TO old"); err != nil {
		t.Fatal(err)
	}
	check("without the setting")
	s.db.Close()
	check("without the database")
	if text := output.String(); strings.Count(text, "\n") != 3 || strings.Contains(text, appSecret) || strings.Contains(text, "private") || strings.Contains(text, "sha256=") {
		t.Errorf("the log has the secret, the body or a header, or not the three problems:\n%s", text)
	}
}

// The webhook part tells which way is for what. It asks GitHub nothing.
func TestServicePageExplainsTheTwoWaysToDeployOnPush(t *testing.T) {
	s := shop(t)
	const app, secret = "With the GitHub App, a push to GitHub deploys this service by itself when <strong>Deploy on push</strong> is on.", "A webhook with a secret is for GitLab, scripts and CI."
	_, page := s.get("/services/1")
	wantText(t, page, secret)
	if strings.Contains(page, "by itself") {
		t.Errorf("the page of an image tells about a push to GitHub:\n%s", page)
	}
	if _, err := s.db.Exec("UPDATE services SET kind='git',source='https://github.com/org/app'"); err != nil {
		t.Fatal(err)
	}
	_, page = s.get("/services/1")
	wantText(t, page, app+" "+secret)
	s.newHook(t, 1)
	_, page = s.get("/services/1")
	wantText(t, page, app+" "+secret, `good">On`)
}
