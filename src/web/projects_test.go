package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
)

func projectPost(values url.Values) *http.Request {
	req := httptest.NewRequest("POST", "/projects", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func TestProjects(t *testing.T) {
	s := newSite(t, ip)
	s.socket = "/missing/docker.sock"
	for _, method := range []string{"GET", "POST"} {
		if got := request(s.db, method, "/projects"); got.Code != 303 || got.Header().Get("Location") != "/login" {
			t.Fatal("public projects")
		}
	}
	wantText(t, s.home(), `href="/projects"`)
	page := func(want ...string) {
		code, body := s.send(httptest.NewRequest("GET", "/projects", nil))
		if code != 200 || strings.Contains(body, "sensitive") {
			t.Fatal("unsafe or missing page")
		}
		wantText(t, body, want...)
	}
	post := func(status int, action, id string, extra ...string) {
		t.Helper()
		values := url.Values{"action": {action}, "id": {id}}
		for i := 0; i < len(extra); i += 2 {
			values.Set(extra[i], extra[i+1])
		}
		code, body := s.send(projectPost(values))
		if code != status || strings.Contains(body, "sensitive") {
			t.Fatalf("%s: got %d, want %d", action, code, status)
		}
	}
	page("New project")
	post(422, "project", "bad", "name", "Wrong")
	post(422, "project", "0", "name", "<script>")
	post(422, "unknown", "0")
	post(303, "project", "0", "name", "Demo")
	post(303, "project", "1", "name", "Shop")
	page("Shop", "New service")
	post(303, "service", "0", "project", "1", "name", "Web", "kind", "image", "source", "nginx", "env", "TOKEN=sensitive", "volumes", "data:/app", "ports", "8081:80")
	page("Web", "TOKEN", "data:/app", "8081:80", "Draft", ">1 service<", "Deploying", "trusted sources", "127.0.0.1:8081:80")
	post(422, "delete-project", "1")
	post(422, "deploy", "999")
	post(422, "service", "1", "project", "1", "name", "Bad", "kind", "compose", "source", "privileged: true")
	post(303, "service", "1", "project", "1", "name", "Cache", "kind", "image", "source", "redis")
	page("Cache", "redis", "TOKEN")
	post(303, "service", "0", "project", "1", "name", "Draft", "kind", "git", "source", "https://github.com/org/repo")
	post(303, "delete-service", "2")
	post(502, "deploy", "1")
	page("Failed")
	post(502, "delete-service", "1")
	page("Cache")
	post(303, "project", "0", "name", "Empty")
	post(303, "delete-project", "2")
	post(413, "project", "0", "name", strings.Repeat("x", 70000))
	req := projectPost(nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ := s.send(req); code != 403 {
		t.Fatal(code)
	}
}

func TestProjectErrors(t *testing.T) {
	s := newSite(t, ip)
	post := func(action string, code int) {
		t.Helper()
		got, _ := s.send(projectPost(url.Values{"action": {action}, "id": {"1"}, "name": {"Site"}}))
		if got != code {
			t.Fatalf("%s: %d", action, got)
		}
	}
	post("delete-service", 422)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site'); INSERT INTO services(project_id,name,kind,source,ports,volumes) VALUES (1,'Web','image','nginx','','')"); err != nil {
		t.Fatal(err)
	}
	if err := finishDeploy(t.Context(), s.db, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER prevent_change BEFORE UPDATE ON services BEGIN SELECT RAISE(ABORT,'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	post("deploy", 500)
	if _, err := s.db.Exec("DROP TABLE services; DROP TABLE projects"); err != nil {
		t.Fatal(err)
	}
	post("project", 500)
	if code, _ := s.send(httptest.NewRequest("GET", "/projects", nil)); code != 500 {
		t.Fatal(code)
	}
}

func TestProjectChangesDoNotOverlap(t *testing.T) {
	s := newSite(t, ip)
	mux := http.NewServeMux()
	registerProjects(mux, s.db, "")
	save := func() int {
		req := projectPost(url.Values{"action": {"project"}, "name": {"App"}, "id": {"0"}})
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		return res.Code
	}
	// Hold the first request on a real database connection.
	s.db.SetMaxOpenConns(1)
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := s.db.Stats().WaitCount
	result := make(chan int, 1)
	go func() { result <- save() }()
	for s.db.Stats().WaitCount == before {
		runtime.Gosched()
	}
	if got := save(); got != 409 {
		t.Fatal(got)
	}
	conn.Close()
	if got := <-result; got != 303 {
		t.Fatal(got)
	}
}

func TestServiceBranch(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	// save returns the answer to the form and the page after it.
	save := func(status int, id, kind, source, branch string) (string, string) {
		t.Helper()
		code, answer := s.send(projectPost(url.Values{"action": {"service"}, "id": {id}, "project": {"1"}, "name": {"Web"}, "kind": {kind}, "source": {source}, "branch": {branch}}))
		if code != status {
			t.Fatalf("branch %q: got %d, want %d", branch, code, status)
		}
		_, page := s.send(httptest.NewRequest("GET", "/projects", nil))
		return answer, page
	}
	const saved = `name="branch" value="release/1.2"`
	_, page := save(303, "0", "git", "https://github.com/org/repo", "release/1.2")
	wantText(t, page, saved, "https://github.com/org/repo, branch release/1.2")
	// A branch cannot add a folder or an option to the address of the build.
	answer, page := save(422, "1", "git", "https://github.com/org/repo", "main:../..")
	wantText(t, answer, "Check the deployment source and branch")
	wantText(t, page, saved)
	if strings.Contains(answer+page, "main:") {
		t.Error("the page shows the refused branch")
	}
	// Another source has no branch: the form still sends the hidden field.
	_, page = save(303, "1", "image", "nginx", "release/1.2")
	if strings.Contains(page, "release/1.2") {
		t.Errorf("an image has a branch:\n%s", page)
	}
}
