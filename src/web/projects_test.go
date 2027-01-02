package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"arx/src/catalog"
	"arx/src/docker"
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
	page := func(want ...string) string {
		t.Helper()
		code, body := s.send(httptest.NewRequest("GET", "/projects", nil))
		if code != 200 || strings.Contains(body, "sensitive") {
			t.Fatal("unsafe or missing page")
		}
		wantText(t, body, want...)
		return body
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
	page("Shop", "New service", `name="memory" value="256"`)
	post(303, "service", "0", "project", "1", "name", "Web", "kind", "image", "source", "nginx", "env", "TOKEN=sensitive", "volumes", "data:/app", "ports", "8081:80")
	// The list has a link to the page of the service, which has its settings.
	list := page(`<a href="/services/1">Web</a>`, "nginx", "Draft", "max 256 MB", ">1 service<", "trusted sources", "<code>127.0.0.1:8081</code>")
	for _, moved := range []string{"TOKEN", "data:/app", `value="deploy"`, "delete-service"} {
		if strings.Contains(list, moved) {
			t.Errorf("the list has %q of the service page", moved)
		}
	}
	post(422, "delete-project", "1")
	// A deployment is a job now.
	post(422, "deploy", "1")
	post(422, "service", "1", "project", "1", "name", "Bad", "kind", "compose", "source", "privileged: true")
	post(303, "service", "1", "project", "1", "name", "Cache", "kind", "image", "source", "redis")
	page("Cache", "redis")
	post(303, "service", "0", "project", "1", "name", "Draft", "kind", "git", "source", "https://github.com/org/repo")
	post(303, "delete-service", "2")
	if _, err := s.db.Exec("UPDATE services SET state='Failed'"); err != nil {
		t.Fatal(err)
	}
	page("Failed")
	// Docker does not answer: the service stays, for the next try.
	post(502, "delete-service", "1")
	page("Cache", "Deleting")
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
	if _, err := s.db.Exec("CREATE TRIGGER prevent_change BEFORE UPDATE ON services BEGIN SELECT RAISE(ABORT,'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	post("delete-service", 500)
	if _, err := s.db.Exec("DROP TABLE services; DROP TABLE projects"); err != nil {
		t.Fatal(err)
	}
	post("project", 500)
	if code, _ := s.send(httptest.NewRequest("GET", "/projects", nil)); code != 500 {
		t.Fatal(code)
	}
}

// The log of arx has the reason of a change that the database refused. It
// has nothing that the admin typed, and nothing of a refusal: the page shows
// a refusal.
func TestFailedChangeLogsTheReasonWithoutTheForm(t *testing.T) {
	s := shop(t)
	s.jobs.Port = 8080
	if _, err := s.db.Exec(`CREATE TRIGGER full_services BEFORE UPDATE ON services BEGIN SELECT RAISE(ABORT,'the disk is full'); END;
		CREATE TRIGGER full_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT,'the disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	save := func(ports string) *http.Request {
		return form("/services/1", "action", "service", "id", "1", "project", "1", "name", "Private", "kind", "image",
			"source", "ghcr.io/private/image:1", "env", "TOKEN=typed", "volumes", "private:/app", "ports", ports)
	}
	said := capture(t)
	for name, req := range map[string]*http.Request{
		"a Deploy click": form("/services/1/jobs", "action", "deploy"),
		"a save":         save("8082:80"),
		"a deletion":     form("/services/1/delete", "action", "delete-service", "id", "1"),
	} {
		said.Reset()
		if code, body := s.send(req); code != http.StatusInternalServerError || body != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, code, body)
		}
		got := said.String()
		if !strings.Contains(got, "could not update the project database: constraint failed: the disk is full") {
			t.Errorf("%s: the log = %q, want the reason", name, got)
		}
		for _, typed := range []string{"Private", "ghcr.io", "TOKEN", "typed", "private:/app", "8082"} {
			if strings.Contains(got, typed) {
				t.Errorf("%s: the log has %q of the form: %q", name, typed, got)
			}
		}
	}
	// The text of this refusal has a value of the form.
	said.Reset()
	if code, body := s.send(save("8080:80")); code != http.StatusUnprocessableEntity || !strings.Contains(body, "The port 8080 is the port of arx itself") || said.Len() != 0 {
		t.Errorf("a refusal = %d, want 422 with the reason on the page and nothing in the log: %q", code, said)
	}
	// A visitor that went away in the middle of a change is no problem of arx.
	answer := httptest.NewRecorder()
	changeFailed(answer, form("/services/1/jobs"), s.db, fmt.Errorf("the save: %w", context.Canceled))
	if answer.Code != http.StatusInternalServerError || said.Len() != 0 {
		t.Errorf("a visitor that went away = %d, want 500 and nothing in the log: %q", answer.Code, said)
	}
}

func TestProjectChangesDoNotOverlap(t *testing.T) {
	s := newSite(t, ip)
	mux := http.NewServeMux()
	registerProjects(mux, s.db, s.jobs, &docker.Monitor{Socket: s.socket}, new(journal))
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

// saveService sends the form of a service of the first project. It returns
// the answer and the list of projects after it.
func saveService(t *testing.T, s *site, status int, id string, fields ...string) (string, string) {
	t.Helper()
	values := url.Values{"action": {"service"}, "id": {id}, "project": {"1"}, "name": {"Web"}, "kind": {"image"}, "source": {"nginx"}}
	for i := 0; i < len(fields); i += 2 {
		values.Set(fields[i], fields[i+1])
	}
	code, answer := s.send(projectPost(values))
	if code != status {
		t.Fatalf("%v: got %d, want %d", fields, code, status)
	}
	_, list := s.send(httptest.NewRequest("GET", "/projects", nil))
	return answer, list
}

func TestServiceBranch(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	const kind, source = "git", "https://github.com/org/repo"
	_, list := saveService(t, s, 303, "0", "kind", kind, "source", source, "branch", "release/1.2")
	wantText(t, list, source+", branch release/1.2")
	// A branch cannot add a folder or an option to the address of the build.
	answer, list := saveService(t, s, 422, "1", "kind", kind, "source", source, "branch", "main:../..")
	wantText(t, answer, "Check the deployment source and branch")
	wantText(t, list, source+", branch release/1.2")
	if strings.Contains(answer+list, "main:") {
		t.Error("the page shows the refused branch")
	}
	// Another source has no branch: the form still sends the hidden field.
	_, list = saveService(t, s, 303, "1", "branch", "release/1.2")
	if strings.Contains(list, "release/1.2") {
		t.Errorf("an image has a branch:\n%s", list)
	}
}

// After a restart of the server, a container on the port of arx listens
// there before arx, and the proxy sends it the password of the admin.
func TestServiceRefusesThePortOfArx(t *testing.T) {
	s := newSite(t, ip)
	s.jobs.Port = 8080
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	_, list := saveService(t, s, 303, "0", "ports", "8081:80")
	wantText(t, list, "<code>127.0.0.1:8081</code>")
	for _, ports := range []string{"8080:80", " 8080:80 ", "8080:8080", "08080:80", "+8080:80", "8080 :80"} {
		answer, list := saveService(t, s, 422, "1", "ports", ports)
		wantText(t, answer, "The port 8080 is the port of arx itself")
		wantText(t, list, "<code>127.0.0.1:8081</code>")
	}
	// The setting takes no address, and no port of the proxy.
	for _, ports := range []string{"0.0.0.0:8080:80", "127.0.0.1:8080:80", "[::]:8080:80", ":8080:80", "80:80", "443:443"} {
		answer, list := saveService(t, s, 422, "1", "ports", ports)
		wantText(t, answer, "Check variables, volumes, ports and limits")
		wantText(t, list, "<code>127.0.0.1:8081</code>")
	}
	// The form on the page of the service has another address.
	form := url.Values{"action": {"service"}, "id": {"1"}, "project": {"1"}, "name": {"Web"}, "kind": {"image"}, "source": {"nginx"}, "ports": {"8080:80"}}
	req := httptest.NewRequest("POST", "/services/1", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if code, answer := s.send(req); code != 422 || !strings.Contains(answer, "The port 8080 is the port of arx itself") {
		t.Errorf("the page of the service: %d, want 422 with the reason:\n%s", code, answer)
	}
}

func TestServiceLimits(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	_, list := saveService(t, s, 303, "0", "cpus", "0.5", "memory", "256")
	wantText(t, list, "max 0.5 CPU", "max 256 MB")
	for _, bad := range [][2]string{{"cpus", "1e3"}, {"cpus", "-1"}, {"cpus", "0"}, {"memory", "5"}, {"memory", "64m"}, {"memory", "-64"}} {
		answer, list := saveService(t, s, 422, "1", bad[0], bad[1])
		wantText(t, answer, "Check variables, volumes, ports and limits")
		wantText(t, list, "max 0.5 CPU", "max 256 MB")
	}
	// Blank fields remove the limits.
	_, list = saveService(t, s, 303, "1")
	if strings.Contains(list, "max 0.5 CPU") || strings.Contains(list, "max 256 MB") {
		t.Errorf("the limits are still there:\n%s", list)
	}
}

// The form is the same on every page that has it.
func TestServiceFormShowsTheSavedSettings(t *testing.T) {
	var form strings.Builder
	if err := pages.ExecuteTemplate(&form, "service", catalog.Service{Kind: "git", Branch: "release/1.2", CPUs: "0.5", Memory: "256"}); err != nil {
		t.Fatal(err)
	}
	wantText(t, form.String(), `name="branch" value="release/1.2"`, `name="cpus" value="0.5"`, `name="memory" value="256"`,
		// A save with another port or domain withdraws the route at once.
		"<p>Optional. Point DNS to this server and set the local TCP port above. Deploy to enable HTTPS. A save with another port or another domain takes the domain offline until the next deployment.</p>",
		"<p>Optional. During deployment, arx waits up to 30 seconds for HTTP 2xx on the local TCP port.</p>")
}
