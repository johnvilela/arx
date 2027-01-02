package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"arx/src/catalog"
	"arx/src/runner"
)

// hooked is the shop where the service Web builds the branch main and has a
// webhook, after its first deployment. It returns the path of the webhook
// and its secret.
func hooked(t *testing.T) (s *site, path, secret string) {
	t.Helper()
	s = shop(t)
	if _, err := s.db.Exec("UPDATE services SET kind='git',source='https://github.com/org/repo',branch='main',state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	return s, s.hookPath(t, 1), s.newHook(t, 1)
}

func (s *site) newHook(t *testing.T, service int64) string {
	t.Helper()
	secret, err := catalog.NewHook(t.Context(), s.db, service)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func (s *site) hookPath(t *testing.T, service int64) string {
	t.Helper()
	var runID int64
	if err := s.db.QueryRow("SELECT run_id FROM services WHERE id=?", service).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	return "/hooks/" + strconv.FormatInt(runID, 10)
}

// call sends a request like another server does: without a session and
// without the headers of a browser.
func (s *site) call(path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	return rec
}

// wantJobs checks how many jobs the service Web has, and returns the newest.
func (s *site) wantJobs(t *testing.T, count int) runner.Job {
	t.Helper()
	jobs, err := runner.Jobs(t.Context(), s.db, 1)
	if err != nil || len(jobs) != count {
		t.Fatalf("jobs = %+v, %v, want %d", jobs, err, count)
	}
	if count == 0 {
		return runner.Job{}
	}
	return jobs[0]
}

// wantDeploy checks that the answer says which job deploys, and that it is
// a new job, the only one that waits. It ends the job and returns it.
func (s *site) wantDeploy(t *testing.T, rec *httptest.ResponseRecorder, count int) runner.Job {
	t.Helper()
	job := s.wantJobs(t, count)
	if rec.Code != http.StatusAccepted || rec.Body.String() != fmt.Sprintf("Deployment in the queue: job %d.\n", job.ID) {
		t.Fatalf("answer = %d %q, want 202 with the job %d", rec.Code, rec.Body, job.ID)
	}
	if job.Action != "deploy" || job.Trigger != "webhook" || job.State != "Queued" {
		t.Fatalf("job = %+v, want a deployment by the webhook that waits", job)
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
	return job
}

func sign(algorithm func() hash.Hash, secret, body string) string {
	mac := hmac.New(algorithm, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

// signed returns the header of GitHub for the body.
func signed(secret, body string) string { return "sha256=" + sign(sha256.New, secret, body) }

const commit = "1234567890abcdef1234567890abcdef12345678"

// githubPush is the part of a push event of GitHub that matters. The
// default branch of the repository is trunk.
func githubPush(ref, message string) string {
	body, _ := json.Marshal(map[string]any{
		"ref": ref, "after": commit, "deleted": false,
		"repository":  map[string]string{"default_branch": "trunk"},
		"head_commit": map[string]string{"id": commit, "message": message},
		"commits":     []map[string]string{{"id": "an older commit", "message": "older"}, {"id": commit, "message": message}},
	})
	return string(body)
}

// gitlabPush is the same for GitLab.
func gitlabPush(ref, message string) string {
	body, _ := json.Marshal(map[string]any{
		"object_kind": "push", "ref": ref, "after": commit, "checkout_sha": commit,
		"project":    map[string]string{"default_branch": "trunk"},
		"repository": map[string]string{"name": "repo"},
		"commits":    []map[string]string{{"id": "an older commit", "message": "older"}, {"id": commit, "message": message}},
	})
	return string(body)
}

func TestSignatureOfGitHub(t *testing.T) {
	// The example in the documentation of GitHub.
	const secret, body = "It's a Secret to Everybody", "Hello, World!"
	header := http.Header{"X-Hub-Signature-256": {"sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"}}
	ok := func(header http.Header, secret, body string, tokens bool) bool {
		_, ok := authentic(header, secret, []byte(body), tokens)
		return ok
	}
	for _, tokens := range []bool{false, true} {
		if signature, ok := authentic(header, secret, []byte(body), tokens); !ok || signature != header.Get("X-Hub-Signature-256") {
			t.Errorf("the signature of GitHub is refused, or it is %q", signature)
		}
		if ok(header, secret, body+"!", tokens) || ok(header, secret+"!", body, tokens) || ok(http.Header{}, secret, body, tokens) {
			t.Error("a wrong signature is accepted")
		}
	}
	// The secret itself counts only where a token can open the webhook, and
	// then the request has no signature that somebody else can send again.
	for _, name := range []string{"X-Gitlab-Token", "Authorization"} {
		header := http.Header{name: {map[string]string{"X-Gitlab-Token": secret, "Authorization": "Bearer " + secret}[name]}, "X-Hub-Signature-256": header["X-Hub-Signature-256"]}
		if signature, ok := authentic(header, secret, []byte(body), true); !ok || signature != "" {
			t.Errorf("%s with the secret: %v with the signature %q, want a caller with the secret itself", name, ok, signature)
		}
		if signature, ok := authentic(header, secret, []byte(body), false); !ok || signature == "" {
			t.Errorf("%s where only the signature counts: %v with the signature %q", name, ok, signature)
		}
		header.Del("X-Hub-Signature-256")
		if ok(header, secret, body, false) || !ok(header, secret, body, true) {
			t.Errorf("%s opens a webhook without tokens, or not one with tokens", name)
		}
	}
	// Without a secret, nothing proves a request: not a token that is not
	// there, and not a signature that everybody can make.
	for name, header := range map[string]http.Header{
		"no proof":                         {},
		"an empty bearer token":            {"Authorization": {"Bearer "}},
		"an empty token of GitLab":         {"X-Gitlab-Token": {""}},
		"the signature of an empty secret": {"X-Hub-Signature-256": {signed("", body)}},
	} {
		if ok(header, "", body, false) || ok(header, "", body, true) {
			t.Errorf("%s opens a webhook that has no secret", name)
		}
	}
}

func TestWebhookDeploys(t *testing.T) {
	s, path, secret := hooked(t)
	// A script or a CI job: the request itself asks for the deployment.
	job := s.wantDeploy(t, s.call(path, "", "Authorization", "Bearer "+secret), 1)
	if job.Note != "" {
		t.Errorf("note = %q, want none", job.Note)
	}
	// GitHub signs the body.
	body := githubPush("refs/heads/main", "Fix the bug\n\nThe details.")
	job = s.wantDeploy(t, s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body)), 2)
	if job.Note != "1234567 Fix the bug" {
		t.Errorf("note of GitHub = %q", job.Note)
	}
	// GitLab sends the secret.
	body = gitlabPush("refs/heads/main", "Fix the bug\r\n\r\nThe details.")
	job = s.wantDeploy(t, s.call(path, body, "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret), 3)
	if job.Note != "1234567 Fix the bug" {
		t.Errorf("note of GitLab = %q", job.Note)
	}
	// A body of GitHub with the token of GitLab: each way is enough.
	s.wantDeploy(t, s.call(path, githubPush("refs/heads/main", ""), "X-GitHub-Event", "push", "X-Gitlab-Token", secret), 4)
}

func TestWebhookDeploysOnlyAPushToTheBranch(t *testing.T) {
	s, path, secret := hooked(t)
	const ignored = "arx deploys only on a push to the branch of the service.\n"
	github := func(event, body string) *httptest.ResponseRecorder {
		return s.call(path, body, "X-GitHub-Event", event, "X-Hub-Signature-256", signed(secret, body))
	}
	gitlab := func(event, body string) *httptest.ResponseRecorder {
		return s.call(path, body, "X-Gitlab-Event", event, "X-Gitlab-Token", secret)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"ping":                      github("ping", `{"zen":"Keep it logically awesome.","hook_id":1}`),
		"another event":             github("issues", githubPush("refs/heads/main", "x")),
		"another branch":            github("push", githubPush("refs/heads/dev", "x")),
		"the default branch":        github("push", githubPush("refs/heads/trunk", "x")),
		"a branch that starts so":   github("push", githubPush("refs/heads/main/x", "x")),
		"a tag":                     github("push", githubPush("refs/tags/main", "x")),
		"no ref":                    github("push", `{}`),
		"a deleted branch":          github("push", `{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000","deleted":true,"head_commit":null,"commits":[],"repository":{"default_branch":"main"}}`),
		"GitLab: another branch":    gitlab("Push Hook", gitlabPush("refs/heads/dev", "x")),
		"GitLab: a tag":             gitlab("Tag Push Hook", gitlabPush("refs/tags/main", "x")),
		"GitLab: a tag as a push":   gitlab("Push Hook", gitlabPush("refs/tags/main", "x")),
		"GitLab: a deleted branch":  gitlab("Push Hook", `{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000","checkout_sha":null,"commits":[],"project":{"default_branch":"main"}}`),
		"GitLab: the event of a MR": gitlab("Merge Request Hook", gitlabPush("refs/heads/main", "x")),
	} {
		if rec.Code != http.StatusOK || rec.Body.String() != ignored {
			t.Errorf("%s = %d %q, want 200 and no deployment", name, rec.Code, rec.Body)
		}
	}
	// GitHub sends a form when the admin does not choose JSON.
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"a form":           github("push", "payload=%7B%22ref%22%3A%22refs%2Fheads%2Fmain%22%7D"),
		"a form of a ping": github("ping", "payload=%7B%22zen%22%3A%22x%22%7D"),
		"no body":          github("push", ""),
		"a list":           github("push", `[]`),
		"a wrong type":     github("push", `{"ref":["refs/heads/main"]}`),
		"GitLab: a text":   gitlab("Push Hook", `"refs/heads/main"`),
	} {
		if rec.Code != http.StatusBadRequest || rec.Body.String() != "The body is not JSON. Choose the content type application/json.\n" {
			t.Errorf("%s = %d %q, want 400", name, rec.Code, rec.Body)
		}
	}
	s.wantJobs(t, 0)

	// Without a branch, the service builds the default branch of the repository.
	if _, err := s.db.Exec("UPDATE services SET branch=''"); err != nil {
		t.Fatal(err)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"main":         github("push", githubPush("refs/heads/main", "x")),
		"GitLab: main": gitlab("Push Hook", gitlabPush("refs/heads/main", "x")),
		"no default":   github("push", `{"ref":"refs/heads/","head_commit":{"id":"1234567"}}`),
	} {
		if rec.Code != http.StatusOK || rec.Body.String() != ignored {
			t.Errorf("no branch, %s = %d %q, want 200 and no deployment", name, rec.Code, rec.Body)
		}
	}
	s.wantJobs(t, 0)
	s.wantDeploy(t, github("push", githubPush("refs/heads/trunk", "x")), 1)
	s.wantDeploy(t, gitlab("Push Hook", gitlabPush("refs/heads/trunk", "x")), 2)
}

// GitHub signs the body, not the event. Somebody who saw a delivery can
// send it again without the event: this is not the request of a script.
func TestWebhookSignatureDeploysOnlyAPush(t *testing.T) {
	s, path, secret := hooked(t)
	const ignored = "arx deploys only on a push to the branch of the service.\n"
	push := githubPush("refs/heads/main", "x")
	for name, body := range map[string]string{
		"a ping":                   `{"zen":"Keep it logically awesome.","hook_id":1}`,
		"a push to another branch": githubPush("refs/heads/dev", "x"),
		"a tag":                    githubPush("refs/tags/main", "x"),
		"a push to the branch":     push,
		"an empty object":          `{}`,
	} {
		for _, headers := range [][]string{nil, {"X-GitHub-Event", ""}, {"X-Gitlab-Event", ""}, {"Authorization", "Bearer wrong"}, {"X-Gitlab-Token", "wrong"}} {
			rec := s.call(path, body, append(headers, "X-Hub-Signature-256", signed(secret, body))...)
			if rec.Code != http.StatusOK || rec.Body.String() != ignored {
				t.Errorf("%s with a signature, without an event, with %v = %d %q, want 200 and no deployment", name, headers, rec.Code, rec.Body)
			}
		}
	}
	for name, body := range map[string]string{"no body": "", "a text": "deploy", "a form": "payload=%7B%7D"} {
		rec := s.call(path, body, "X-Hub-Signature-256", signed(secret, body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s with a signature, without an event = %d %q, want 400", name, rec.Code, rec.Body)
		}
	}
	s.wantJobs(t, 0)
	// With the event, the push to the branch deploys.
	s.wantDeploy(t, s.call(path, push, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, push)), 1)
	// A caller with the secret itself is a script, with a signature or not.
	s.wantDeploy(t, s.call(path, "deploy", "Authorization", "Bearer "+secret, "X-Hub-Signature-256", signed(secret, "deploy")), 2)
	s.wantDeploy(t, s.call(path, "deploy", "X-Gitlab-Token", secret, "X-Hub-Signature-256", signed(secret, "deploy")), 3)
	s.wantDeploy(t, s.call(path, "deploy", "X-Gitlab-Token", secret, "X-Hub-Signature-256", "sha256=wrong"), 4)
}

// The commit message comes from somebody who can push: it stays a short text.
func TestWebhookNoteIsPlainText(t *testing.T) {
	s, path, secret := hooked(t)
	push := func(body string) string {
		t.Helper()
		rec := s.call(path, body, "X-GitHub-Event", "push", "X-Gitlab-Token", secret)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("push = %d %q, want 202", rec.Code, rec.Body)
		}
		note := s.wantJobs(t, 1).Note
		if _, err := s.db.Exec("DELETE FROM jobs"); err != nil {
			t.Fatal(err)
		}
		return note
	}
	const script = `<script>alert(1)</script><img src=x onerror=alert(2)>`
	if _, err := s.jobs.Add(t.Context(), 1, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	// The waiting job takes the note. Its page and the history show it as text.
	rec := s.call(path, githubPush("refs/heads/main", script+"\nsecond line"), "X-GitHub-Event", "push", "X-Gitlab-Token", secret)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("push = %d %q, want 202", rec.Code, rec.Body)
	}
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
	if _, err := s.db.Exec("DELETE FROM jobs"); err != nil {
		t.Fatal(err)
	}

	if note := push(githubPush("refs/heads/main", "\x1b[31mFix\u202e now\u2028hidden")); note != "1234567 Fix now" {
		t.Errorf("control characters in note = %q", note)
	}

	// At most 80 characters, and never a part of one.
	if note := push(githubPush("refs/heads/main", strings.Repeat("é", 200))); note != "1234567 "+strings.Repeat("é", 72) {
		t.Errorf("long note = %q", note)
	}
	if note := push(`{"ref":"refs/heads/main","head_commit":{"id":"ééééééééé","message":"\n\nlater"}}`); note != "ééééééé" {
		t.Errorf("note without a first line = %q", note)
	}
	if note := push(`{"ref":"refs/heads/main","checkout_sha":"12345","commits":[]}`); note != "12345" {
		t.Errorf("note without commits = %q", note)
	}
}

// refused is the only answer to a request that arx does not trust.
func refused(t *testing.T, name string, rec, unknown *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusNotFound || rec.Body.String() != unknown.Body.String() || !reflect.DeepEqual(rec.Header(), unknown.Header()) {
		t.Errorf("%s = %d %q %v, want the answer for an unknown webhook: %d %q %v",
			name, rec.Code, rec.Body, rec.Header(), unknown.Code, unknown.Body, unknown.Header())
	}
}

func TestWebhookRefusesWithoutTheSecret(t *testing.T) {
	s, path, secret := hooked(t)
	// Another service, with its own secret and without a webhook later.
	if _, err := catalog.SaveService(t.Context(), s.db, catalog.Service{ProjectID: 1, Name: "Api", Kind: "image", Source: "nginx"}); err != nil {
		t.Fatal(err)
	}
	other, otherPath := s.newHook(t, 2), s.hookPath(t, 2)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	body := githubPush("refs/heads/main", "a private commit message")
	good := signed(secret, body)
	bearer := "Bearer " + secret
	unknown := s.call("/hooks/1", body, "Authorization", bearer)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown webhook = %d, want 404", unknown.Code)
	}
	for name, headers := range map[string][]string{
		"no secret":                         nil,
		"a wrong token":                     {"Authorization", "Bearer " + strings.Repeat("0", 64)},
		"an empty token":                    {"Authorization", "Bearer "},
		"only the word":                     {"Authorization", "Bearer"},
		"no word":                           {"Authorization", secret},
		"another word":                      {"Authorization", "Basic " + secret},
		"a small word":                      {"Authorization", "bearer " + secret},
		"a short token":                     {"Authorization", bearer[:len(bearer)-1]},
		"a long token":                      {"Authorization", bearer + "0"},
		"an upper case token":               {"Authorization", "Bearer " + strings.ToUpper(secret)},
		"the token of another service":      {"Authorization", "Bearer " + other},
		"the token in a wrong header":       {"X-Hub-Signature-256", secret},
		"the GitLab token of another":       {"X-Gitlab-Token", other},
		"an empty GitLab token":             {"X-Gitlab-Token", ""},
		"a GitLab token with the word":      {"X-Gitlab-Token", bearer},
		"a wrong signature":                 {"X-Hub-Signature-256", "sha256=" + strings.Repeat("0", 64)},
		"an empty signature":                {"X-Hub-Signature-256", ""},
		"a signature without a value":       {"X-Hub-Signature-256", "sha256="},
		"a signature without the algorithm": {"X-Hub-Signature-256", strings.TrimPrefix(good, "sha256=")},
		"a short signature":                 {"X-Hub-Signature-256", good[:20]},
		"an upper case signature":           {"X-Hub-Signature-256", "sha256=" + strings.ToUpper(strings.TrimPrefix(good, "sha256="))},
		"an upper case algorithm":           {"X-Hub-Signature-256", "SHA256=" + strings.TrimPrefix(good, "sha256=")},
		"the signature of another body":     {"X-Hub-Signature-256", signed(secret, body+" ")},
		"the signature of no body":          {"X-Hub-Signature-256", signed(secret, "")},
		"the signature of another service":  {"X-Hub-Signature-256", signed(other, body)},
		"a signature with an empty secret":  {"X-Hub-Signature-256", signed("", body)},
		"SHA-1 in the new header":           {"X-Hub-Signature-256", "sha1=" + sign(sha1.New, secret, body)},
		"SHA-1 in the old header":           {"X-Hub-Signature", "sha1=" + sign(sha1.New, secret, body)},
		"SHA-256 in the old header":         {"X-Hub-Signature", good},
	} {
		refused(t, name, s.call(path, body, append(headers, "X-GitHub-Event", "push")...), unknown)
	}
	// The secret is never in an address.
	for _, query := range []string{"?secret=", "?token=", "?access_token=", "?authorization=Bearer+", "?X-Gitlab-Token="} {
		refused(t, "the secret in the address", s.call(path+query+secret, body), unknown)
	}
	refused(t, "the secret in a form", s.call(path, "secret="+secret+"&token="+secret, "Content-Type", "application/x-www-form-urlencoded"), unknown)
	for _, id := range []string{"0", "-1", "abc", "1x", "9223372036854775808", strings.TrimPrefix(path, "/hooks/") + "x", "%20" + strings.TrimPrefix(path, "/hooks/")} {
		refused(t, "the webhook "+id, s.call("/hooks/"+id, body, "Authorization", bearer), unknown)
	}
	// The secret of one service does not open another one.
	refused(t, "the secret for another service", s.call(otherPath, body, "Authorization", bearer), unknown)
	if err := catalog.RemoveHook(t.Context(), s.db, 2); err != nil {
		t.Fatal(err)
	}
	refused(t, "a service without a webhook", s.call(otherPath, body, "Authorization", "Bearer "+other), unknown)
	refused(t, "a service without a webhook and no secret", s.call(otherPath, body, "Authorization", "Bearer "), unknown)

	// More than 1 MiB, also with the secret.
	big := strings.Repeat(" ", 2<<20) + body
	refused(t, "a big body", s.call(path, big, "Authorization", bearer), unknown)
	refused(t, "a big signed body", s.call(path, big, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, big)), unknown)
	refused(t, "a big body without the secret", s.call(path, big), unknown)

	// A service in deletion deploys no more.
	if _, err := s.db.Exec("UPDATE services SET state='Deleting' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	refused(t, "a service in deletion", s.call(path, body, "Authorization", bearer), unknown)
	refused(t, "a push to a service in deletion", s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", good), unknown)
	s.wantJobs(t, 0)
	if text := output.String(); text != "" {
		t.Errorf("the log has a text for a refused request:\n%s", text)
	}
}

// unread is a body that nobody must read.
type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("arx read the body of a request for an unknown webhook")
	return 0, io.EOF
}

func TestWebhookDoesNotReadTheBodyForAnUnknownService(t *testing.T) {
	s, _, secret := hooked(t)
	if err := catalog.RemoveHook(t.Context(), s.db, 1); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/hooks/1", "/hooks/abc", s.hookPath(t, 1)} {
		req := httptest.NewRequest("POST", path, unread{t})
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestWebhookAcceptsOnlyPostFromAServer(t *testing.T) {
	s, path, secret := hooked(t)
	for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE"} {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s = %d, want a redirect to /login", method, rec.Code)
		}
	}
	// A page of another site cannot use the secret in a browser: the
	// protection of the forms also stands before the webhook.
	for _, header := range [][2]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "https://evil.example"}} {
		if rec := s.call(path, "", "Authorization", "Bearer "+secret, header[0], header[1]); rec.Code != http.StatusForbidden {
			t.Errorf("a browser with %s: %s = %d, want 403", header[0], header[1], rec.Code)
		}
	}
	s.wantJobs(t, 0)
	// GitHub, GitLab and curl send none of these headers.
	s.wantDeploy(t, s.call(path, "", "Authorization", "Bearer "+secret), 1)
}

// A burst of pushes makes one deployment that waits, with the newest note.
func TestWebhookKeepsOneWaitingJob(t *testing.T) {
	s, path, secret := hooked(t)
	for i := range 20 {
		body := githubPush("refs/heads/main", "commit "+strconv.Itoa(i))
		rec := s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body))
		if rec.Code != http.StatusAccepted || rec.Body.String() != "Deployment in the queue: job 1.\n" {
			t.Fatalf("push %d = %d %q, want 202 with the job 1", i, rec.Code, rec.Body)
		}
	}
	if job := s.wantJobs(t, 1); job.Note != "1234567 commit 19" || job.State != "Queued" {
		t.Errorf("job = %+v, want the note of the last push", job)
	}
}

func TestWebhookHidesDatabaseErrors(t *testing.T) {
	s, path, secret := hooked(t)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	body := githubPush("refs/heads/main", "a private commit message")
	check := func(name string) {
		t.Helper()
		rec := s.call(path, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(secret, body), "Authorization", "Bearer "+secret)
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, rec.Code, rec.Body)
		}
	}
	// The secret is correct, and the job cannot go in the queue.
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
		t.Fatal(err)
	}
	check("with a queue that takes no job")
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	check("without the jobs")
	s.db.Close()
	check("without the database")
	if text := output.String(); strings.Count(text, "\n") != 3 || strings.Contains(text, secret) || strings.Contains(text, "private") || strings.Contains(text, "sha256=") {
		t.Errorf("the log has the secret, the body or a header, or not the three problems:\n%s", text)
	}
}

// makeHook sends the button that makes a webhook or a new secret, to arx at
// the address host. It returns the secret that the answer shows, and the page.
func (s *site) makeHook(t *testing.T, host, proto string) (secret, page string) {
	t.Helper()
	req := form("/services/1/hook")
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", proto)
	req.RemoteAddr = "127.0.0.1:5"
	req.Header.Set("X-Arx-Proxy", s.proxy.Secret)
	req.AddCookie(s.cookie)
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	// The secret is in no address, and no browser or proxy keeps the page.
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("new secret = %d %v, want 200 that nobody stores", rec.Code, rec.Header())
	}
	page = rec.Body.String()
	secrets := regexp.MustCompile(`[0-9a-f]{64}`).FindAllString(page, -1)
	if len(secrets) != 1 {
		t.Fatalf("the page shows %d secrets, want 1:\n%s", len(secrets), page)
	}
	return secrets[0], page
}

// The page of a service makes the webhook, shows its secret one time, makes
// a new secret and removes the webhook.
func TestWebhookSettings(t *testing.T) {
	s := shop(t)
	path := s.hookPath(t, 1)
	_, page := s.get("/services/1")
	wantText(t, page, `id="webhook"`, "Make a webhook", `action="/services/1/hook"`)
	if strings.Contains(page, "New secret") || strings.Contains(page, path) || strings.Contains(page, "hook/remove") {
		t.Errorf("the page has the buttons of a webhook that is not there:\n%s", page)
	}

	first, page := s.makeHook(t, "arx.example.com", "https")
	wantText(t, page, "<title>Webhook of Web · arx</title>", "Shop", `good">On`, "<code>https://arx.example.com"+path+"</code>",
		"arx does not show it again", "public", "https://", "GitHub", "application/json", "GitLab", "Secret token",
		"curl", "Authorization: Bearer", "the default branch", "before the first deployment of the service", `href="/services/1"`)
	// The service is new: its first deployment is by the admin.
	if rec := s.call(path, "", "Authorization", "Bearer "+first); rec.Code != http.StatusOK || rec.Body.String() != onlyAdmin {
		t.Errorf("the webhook of a new service = %d %q, want 200 and the reason", rec.Code, rec.Body)
	}
	s.wantJobs(t, 0)
	if err := catalog.SetState(t.Context(), s.db, 1, "Deployed"); err != nil {
		t.Fatal(err)
	}
	s.wantDeploy(t, s.call(path, "", "Authorization", "Bearer "+first), 1)

	// Later, the pages tell only that the webhook is on.
	for _, later := range []string{"/services/1", "/projects", "/", "/jobs/1"} {
		if code, page := s.get(later); code != 200 || strings.Contains(page, first) {
			t.Errorf("GET %s = %d, want 200 without the secret", later, code)
		}
	}
	_, page = s.get("/services/1")
	wantText(t, page, `good">On`, "<code>"+path+"</code>", `popovertarget="hook-new"`, `id="hook-new"`, "New secret",
		`popovertarget="hook-remove"`, `id="hook-remove"`, `action="/services/1/hook/remove"`, "<strong>Web</strong>")
	if strings.Contains(page, "Make a webhook") {
		t.Errorf("the page offers a webhook that is there:\n%s", page)
	}

	// A new secret takes the place of the old one. The page tells the branch
	// that deploys, and the address of the visitor: here, the SSH tunnel.
	if _, err := s.db.Exec("UPDATE services SET kind='git',source='https://github.com/org/repo',branch='release/1.2'"); err != nil {
		t.Fatal(err)
	}
	second, page := s.makeHook(t, "127.0.0.1:8080", "")
	wantText(t, page, "<code>http://127.0.0.1:8080"+path+"</code>", "the branch <code>release/1.2</code>")
	if second == first || strings.Contains(page, first) {
		t.Error("the new secret is the old one, or the page has the old one")
	}
	refused(t, "the old secret", s.call(path, "", "Authorization", "Bearer "+first), s.call("/hooks/1", ""))
	s.wantDeploy(t, s.call(path, "", "Authorization", "Bearer "+second), 2)

	// The address comes from the request: it stays text, with a known scheme.
	_, page = s.makeHook(t, `x"><script>alert(1)</script>`, "javascript")
	wantText(t, page, "<code>http://x&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;"+path+"</code>")
	if strings.Contains(page, "<script>alert") || strings.Contains(page, "javascript") {
		t.Errorf("the page has the script or the scheme of the request:\n%s", page)
	}

	if code, place := s.redirect(form("/services/1/hook/remove")); code != http.StatusSeeOther || place != "/services/1" {
		t.Fatalf("remove = %d %s, want a redirect to the page of the service", code, place)
	}
	_, page = s.get("/services/1")
	wantText(t, page, "Make a webhook")
	if strings.Contains(page, "New secret") {
		t.Errorf("the page has the buttons of a webhook that is not there:\n%s", page)
	}
	for _, old := range []string{first, second} {
		refused(t, "a removed webhook", s.call(path, "", "Authorization", "Bearer "+old), s.call("/hooks/1", ""))
	}
}

func TestWebhookSettingsNeedASession(t *testing.T) {
	s := shop(t)
	path := s.hookPath(t, 1)
	if err := catalog.SetState(t.Context(), s.db, 1, "Deployed"); err != nil {
		t.Fatal(err)
	}
	attack := func() {
		t.Helper()
		for _, target := range []string{"/services/1/hook", "/services/1/hook/remove"} {
			rec := request(s.db, "POST", target)
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || rec.Body.Len() != 0 {
				t.Errorf("POST %s without a session = %d %q, want a redirect to /login", target, rec.Code, rec.Body)
			}
			req := form(target)
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			if code, body := s.send(req); code != http.StatusForbidden || strings.Contains(body, "Secret") {
				t.Errorf("POST %s from another site = %d, want 403", target, code)
			}
		}
	}
	// Nobody else makes a webhook.
	attack()
	if _, page := s.get("/services/1"); !strings.Contains(page, "Make a webhook") {
		t.Errorf("the service has a webhook:\n%s", page)
	}
	// Nobody else replaces or removes its secret.
	secret := s.newHook(t, 1)
	attack()
	s.wantDeploy(t, s.call(path, "", "Authorization", "Bearer "+secret), 1)
}

func TestWebhookSettingsFailures(t *testing.T) {
	s := shop(t)
	for path, status := range map[string]int{
		"/services/2/hook": 404, "/services/0/hook": 404, "/services/abc/hook": 404, "/services/1x/hook": 404,
		"/services/2/hook/remove": 422, "/services/0/hook/remove": 404, "/services/abc/hook/remove": 404,
	} {
		if code, body := s.send(form(path)); code != status || strings.Contains(body, "Web") {
			t.Errorf("POST %s = %d, want %d", path, code, status)
		}
	}
	// With a key that others can read, arx makes no secret.
	var key string
	if err := s.db.QueryRow("SELECT file||'.key' FROM pragma_database_list WHERE name='main'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	failed := func(name, path string) {
		t.Helper()
		if code, body := s.send(form(path)); code != http.StatusInternalServerError || body != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, code, body)
		}
	}
	failed("a new secret with an open key", "/services/1/hook")
	if _, page := s.get("/services/1"); !strings.Contains(page, "Make a webhook") {
		t.Errorf("the service has a webhook:\n%s", page)
	}
	if _, err := s.db.Exec("DROP TABLE jobs; DROP TABLE services"); err != nil {
		t.Fatal(err)
	}
	failed("a new secret without the services", "/services/1/hook")
	failed("a removal without the services", "/services/1/hook/remove")
}
