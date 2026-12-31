package web

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"

	"arx/src/catalog"
)

// A request can be open when the admin makes a new secret, removes the
// webhook or deletes the service. The reason can be that the old secret
// leaked: from that moment on it opens nothing, also for the open request.
func TestWebhookOpenDuringAChangeOfTheSecretIsRefused(t *testing.T) {
	proofs := map[string]struct {
		body    string
		headers func(secret, body string) []string
	}{
		"the signature of GitHub": {githubPush("refs/heads/main", "open"), func(secret, body string) []string {
			return []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)}
		}},
		"the token of GitLab": {gitlabPush("refs/heads/main", "open"), func(secret, _ string) []string {
			return []string{"X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret}
		}},
		"a bearer token": {"{}", func(secret, _ string) []string { return []string{"Authorization", "Bearer " + secret} }},
	}
	// Each change returns the new secret, or nothing when no secret is left.
	changes := map[string]func(t *testing.T, s *site) string{
		"a new secret": func(t *testing.T, s *site) string { return s.newHook(t, 1) },
		"the removal of the webhook": func(t *testing.T, s *site) string {
			if err := catalog.RemoveHook(t.Context(), s.db, 1); err != nil {
				t.Fatal(err)
			}
			return ""
		},
		"the deletion of the service": func(t *testing.T, s *site) string {
			if err := s.jobs.Remove(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			return ""
		},
	}
	for proofName, proof := range proofs {
		for changeName, change := range changes {
			t.Run(proofName+" and "+changeName, func(t *testing.T) {
				s, path, secret := hooked(t)
				fakeDocker(t, "exit 0")
				var fresh string
				rec := s.during(t, func() { fresh = change(t, s) }, path, proof.body, proof.headers(secret, proof.body)...)
				refused(t, "the open request with the old secret", rec, s.call("/hooks/1", ""))
				s.wantJobs(t, 0)
				if fresh != "" {
					s.wantDeploy(t, s.call(path, proof.body, proof.headers(fresh, proof.body)...), 1)
				}
			})
		}
	}
}

// The service too is as the database has it after the body: a push to the
// branch that the service had before does not deploy.
func TestWebhookOpenDuringAChangeOfTheBranchDeploysNothing(t *testing.T) {
	s, path, secret := hooked(t)
	body := githubPush("refs/heads/main", "open")
	rec := s.during(t, func() {
		if _, err := s.db.Exec("UPDATE services SET branch='next'"); err != nil {
			t.Fatal(err)
		}
	}, path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "only on a push to the branch") {
		t.Errorf("a push to the old branch = %d %q, want 200 and the reason", rec.Code, rec.Body)
	}
	s.wantJobs(t, 0)
}

// The same for the GitHub App: after a disconnect, or with the secret of
// another App, the old secret opens nothing, also for an open request.
func TestAppPushOpenDuringADisconnectIsRefused(t *testing.T) {
	body := appPush("org/app", "refs/heads/main", "open")
	push := func(secret string) []string {
		return []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)}
	}
	for name, change := range map[string]func(t *testing.T, s *site) string{
		"the disconnect of the App": func(t *testing.T, s *site) string {
			if err := forgetApp(t.Context(), s.db); err != nil {
				t.Fatal(err)
			}
			return ""
		},
		"the secret of another App": func(t *testing.T, s *site) string {
			const other = "the-webhook-secret-of-another-App"
			if err := catalog.SetSecret(t.Context(), s.db, "github-hook", other); err != nil {
				t.Fatal(err)
			}
			return other
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := connected(t)
			var fresh string
			rec := s.during(t, func() { fresh = change(t, s) }, "/hooks/github", body, push(appSecret)...)
			refused(t, "the open push with the old secret", rec, s.call("/hooks/1", ""))
			s.wantJobs(t, 0)
			if fresh != "" {
				s.deployed(t, "a push with the new secret", s.call("/hooks/github", body, push(fresh)...), "Web")
			}
		})
	}
}

// When the admin removes the webhook or disconnects the App, no secret is
// left. An open request must not pass then with the proof of an empty
// secret: no token at all, or a signature that everybody can make.
func TestWebhookOpenWhenTheSecretGoesNeedsASecret(t *testing.T) {
	body := appPush("org/app", "refs/heads/main", "open")
	for name, headers := range map[string][]string{
		"no proof":                         nil,
		"an empty bearer token":            {"Authorization", "Bearer "},
		"an empty token of GitLab":         {"X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", ""},
		"the signature of an empty secret": {"X-GitHub-Event", "push", "X-Hub-Signature-256", signed("", body)},
	} {
		t.Run(name, func(t *testing.T) {
			s := connected(t)
			path := s.hookPath(t, 1)
			s.newHook(t, 1)
			unknown := s.call("/hooks/1", "")
			refused(t, "the webhook that the admin removed", s.during(t, func() {
				if err := catalog.RemoveHook(t.Context(), s.db, 1); err != nil {
					t.Fatal(err)
				}
			}, path, body, headers...), unknown)
			refused(t, "the App that the admin disconnected", s.during(t, func() {
				if err := forgetApp(t.Context(), s.db); err != nil {
					t.Fatal(err)
				}
			}, "/hooks/github", body, headers...), unknown)
			s.wantJobs(t, 0)
		})
	}
}

// The database fails while a request is open: the answer has no details,
// and the log has nothing of the request.
func TestWebhookOpenWhenTheDatabaseFails(t *testing.T) {
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	body := appPush("org/app", "refs/heads/main", "a private commit message")
	for name, request := range map[string]func(t *testing.T, s *site) (path string, headers []string){
		"a push to the App": func(t *testing.T, s *site) (string, []string) {
			return "/hooks/github", []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body)}
		},
		"a script": func(t *testing.T, s *site) (string, []string) {
			return s.hookPath(t, 1), []string{"Authorization", "Bearer " + s.newHook(t, 1)}
		},
	} {
		s := connected(t)
		path, headers := request(t, s)
		rec := s.during(t, func() { s.db.Close() }, path, body, headers...)
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, rec.Code, rec.Body)
		}
		if text := strings.Join(headers, " "); strings.Contains(output.String(), text[strings.LastIndex(text, " ")+1:]) {
			t.Errorf("%s: the log has the proof of the request:\n%s", name, &output)
		}
	}
	if text := output.String(); strings.Count(text, "\n") != 2 || strings.Contains(text, "private") {
		t.Errorf("the log has the body, or not the two problems:\n%s", text)
	}
}
