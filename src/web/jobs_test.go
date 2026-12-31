package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
)

// shop is a site with the project Shop and its service Web, which has a
// variable with the value "sensitive".
func shop(t *testing.T) *site {
	t.Helper()
	s := newSite(t, ip)
	project, err := catalog.SaveProject(t.Context(), s.db, catalog.Project{Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.SaveService(t.Context(), s.db, catalog.Service{
		ProjectID: project, Name: "Web", Kind: "image", Source: "nginx", Env: "TOKEN=sensitive", Volumes: "data:/app", Ports: "8081:80",
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeDocker puts a fake Docker CLI first in PATH: a shell script.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+`if [ "$3" = network ]; then exit 0; fi
if [ "$3" = container ]; then echo running 0 2025-01-01T00:00:00Z none; exit 0; fi
`+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// work starts the worker of the jobs until the end of the test.
func (s *site) work(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.jobs.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func (s *site) get(path string) (int, string) {
	return s.send(httptest.NewRequest("GET", path, nil))
}

func TestServicePage(t *testing.T) {
	s := shop(t)
	code, body := s.get("/services/1")
	if code != 200 || strings.Contains(body, "sensitive") {
		t.Fatalf("status = %d, want 200 without the value of a variable:\n%s", code, body)
	}
	wantText(t, body, "<title>Web · arx</title>", "Shop", "Draft", "nginx",
		`action="/services/1/jobs"`, `name="action" value="deploy"`, "No jobs yet",
		"Saved keys: TOKEN", "data:/app", `value="8081:80"`, `name="action" value="service"`,
		// The settings form sends the ID of its service to this address.
		"<form class=\"editor\" method=\"post\">\n  <input type=\"hidden\" name=\"id\" value=\"1\">",
		`action="/services/1/delete"`, `name="action" value="delete-service"`,
		// arx cannot remove what other sites keep.
		"A webhook on GitHub or GitLab that calls this service stays there: remove it there.")
	for _, path := range []string{"/services/2", "/services/0", "/services/-1", "/services/abc", "/services/1x", "/services/1/x", "/services/"} {
		if code, body := s.get(path); code != http.StatusNotFound || strings.Contains(body, "Web") {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
}

// The pages of the admin have one header. Its link goes to the projects, or
// from the projects to the server: a small screen has room for one.
func TestPagesHaveOneHeader(t *testing.T) {
	s := shop(t)
	s.socket = dockerSocket(t)
	if _, err := s.jobs.Add(t.Context(), 1, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
	header := func(path string) string {
		t.Helper()
		code, body := s.get(path)
		_, rest, _ := strings.Cut(body, "<header>")
		header, _, found := strings.Cut(rest, "</header>")
		if code != 200 || !found {
			t.Fatalf("GET %s = %d without a header:\n%s", path, code, body)
		}
		return header
	}
	const projects, server = `<a href="/projects">Projects</a>`, `<a href="/">Server</a>`
	home := header("/")
	wantText(t, home, projects, `action="/logout"`)
	for path, want := range map[string]string{
		"/projects":   strings.Replace(home, projects, server, 1),
		"/services/1": home,
		"/jobs/1":     home,
	} {
		if got := header(path); got != want {
			t.Errorf("the header of %s is %q, want %q", path, got, want)
		}
	}
}

func TestServicePageShowsTheHistory(t *testing.T) {
	s := shop(t)
	ctx := t.Context()
	first, err := s.jobs.Add(ctx, 1, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE jobs SET state='Done',queued_at=1798690500,started_at=1798690510,finished_at=1798690575; UPDATE services SET state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	// The note comes from another site.
	second, err := s.jobs.Add(ctx, 1, "deploy", "webhook", `abc1234 <script>alert(1)</script>`)
	if err != nil || second != first+1 {
		t.Fatal(second, err)
	}
	_, body := s.get("/services/1")
	wantText(t, body, `href="/jobs/1"`, `href="/jobs/2"`, "deploy 1", `good">Done`, "manual", "2026-12-31 04:15 UTC, 1m5s",
		"deploy 2", `pending">Queued`, "webhook: abc1234 &lt;script&gt;")
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "No jobs yet") {
		t.Errorf("the page has the script of the note, or no history:\n%s", body)
	}
	// The newest job is the first.
	if strings.Index(body, "deploy 2") > strings.Index(body, "deploy 1") {
		t.Error("the oldest job is the first")
	}
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.get("/services/1"); code != http.StatusInternalServerError {
		t.Errorf("without the jobs = %d, want 500", code)
	}
}

// redirect sends a request and returns the status and the place of the answer.
func (s *site) redirect(req *http.Request) (int, string) {
	req.AddCookie(s.cookie)
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Header().Get("Location")
}

func form(path string, fields ...string) *http.Request {
	values := url.Values{}
	for i := 0; i < len(fields); i += 2 {
		values.Set(fields[i], fields[i+1])
	}
	req := httptest.NewRequest("POST", path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func TestDeployAddsAJob(t *testing.T) {
	s := shop(t)
	// A second click gives the same job.
	for range 2 {
		if code, place := s.redirect(form("/services/1/jobs", "action", "deploy")); code != http.StatusSeeOther || place != "/jobs/1" {
			t.Fatalf("deploy = %d %s, want a redirect to /jobs/1", code, place)
		}
	}
	jobs, err := runner.Jobs(t.Context(), s.db, 1)
	if err != nil || len(jobs) != 1 || jobs[0].Action != "deploy" || jobs[0].Trigger != "manual" || jobs[0].State != "Queued" {
		t.Errorf("jobs = %+v, %v, want one deployment that waits", jobs, err)
	}
	// A draft takes only a deployment: with a deployed service, the list of
	// the actions is all that refuses an unknown one.
	if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, action string
		status       int
	}{
		{"/services/1/jobs", "", 422},
		{"/services/1/jobs", "down", 422},
		{"/services/1/jobs", "deploy --force", 422},
		{"/services/2/jobs", "deploy", 422},
		{"/services/0/jobs", "deploy", 404},
		{"/services/abc/jobs", "deploy", 404},
		{"/services/1;2/jobs", "deploy", 404},
	} {
		if code, body := s.send(form(tc.path, "action", tc.action)); code != tc.status || strings.Contains(body, "--force") {
			t.Errorf("POST %s with %q = %d, want %d without the refused text", tc.path, tc.action, code, tc.status)
		}
	}
	big := form("/services/1/jobs", "action", strings.Repeat("x", 70000))
	if code, _ := s.send(big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("big form = %d, want 413", code)
	}
	if jobs, err := runner.Jobs(t.Context(), s.db, 1); err != nil || len(jobs) != 1 {
		t.Errorf("jobs = %+v, %v, want only the first", jobs, err)
	}
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	if code, body := s.send(form("/services/1/jobs", "action", "deploy")); code != http.StatusInternalServerError || strings.Contains(body, "jobs") {
		t.Errorf("without the jobs = %d %q, want 500 without details", code, body)
	}
}

// The routes of the services and of the jobs need a session, and a form
// from another site does nothing.
func TestJobsNeedASession(t *testing.T) {
	s := shop(t)
	if _, err := s.jobs.Add(t.Context(), 1, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"GET /services/1", "POST /services/1", "POST /services/1/delete", "POST /services/1/jobs", "GET /jobs/1", "POST /jobs/1/cancel"} {
		method, path, _ := strings.Cut(target, " ")
		rec := request(s.db, method, path)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || strings.Contains(rec.Body.String(), "Web") {
			t.Errorf("%s without a session = %d, want a redirect to /login", target, rec.Code)
		}
		if method == "POST" {
			req := form(path, "action", "deploy")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			if code, _ := s.send(req); code != http.StatusForbidden {
				t.Errorf("%s from another site = %d, want 403", target, code)
			}
		}
	}
	if job, err := runner.Get(t.Context(), s.db, 1); err != nil || job.State != "Queued" {
		t.Errorf("job = %+v, %v, want the job that still waits", job, err)
	}
}

// deploy adds a deployment of the service Web and returns the path of its page.
func (s *site) deploy(t *testing.T) string {
	t.Helper()
	code, place := s.redirect(form("/services/1/jobs", "action", "deploy"))
	if code != http.StatusSeeOther || !strings.HasPrefix(place, "/jobs/") {
		t.Fatalf("deploy = %d %s, want a redirect to the job", code, place)
	}
	return place
}

// The output of Docker comes from the Dockerfile and the app of somebody
// else: it must stay text.
func TestJobPageShowsTheOutputAsText(t *testing.T) {
	s := shop(t)
	fakeDocker(t, `printf '<script>alert(1)</script>\n'
		printf '</pre><img src=x onerror=alert(2)> a & b "c"\n'
		printf 'one\ttwo\n'
		printf 'nul\000bell\007back\010del\177end\n'
		printf '\r\033[Kclean line\n'
		printf '\033[1;31mred\033[0m and \033[38;5;200mpink\033[m\n'
		printf 'title\033]0;x\007 and other\033c sequences\033(B\n'
		printf 'cut \033[3'; sleep 0.05; printf '1mlater\033'; sleep 0.05; printf '[0m.\n'`)
	s.work(t)
	code, body := s.get(s.deploy(t))
	if code != 200 || strings.Contains(body, "sensitive") {
		t.Fatalf("status = %d, want 200 without the value of a variable:\n%s", code, body)
	}
	wantText(t, body, "<title>deploy of Web · arx</title>", "Shop", "Job 1", "manual", " UTC",
		"<pre>&lt;script&gt;alert(1)&lt;/script&gt;\n",
		"&lt;/pre&gt;&lt;img src=x onerror=alert(2)&gt; a &amp; b &#34;c&#34;\n",
		"one\ttwo\n", "nulbellbackdelend\n", "\nclean line\n", "\nred and pink\n", "\ntitle and other sequences\n", "\ncut later.\n</pre>",
		`good">Done`, `href="/services/1"`)
	if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Errorf("the page has no end:\n%s", body)
	}
	for _, bad := range []string{"<script>alert", "<img src=x", "\x1b", "\x00", "\a", "\b", "\x7f", "\r", "[K", "[1;31m", "[0m", "[m", "31m", "0;x"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page has %q:\n%q", bad, body)
		}
	}
	// A job that ended has nothing to cancel.
	wantText(t, body, `action="/jobs/1/cancel"`)
	if _, again := s.get("/jobs/1"); strings.Contains(again, "/cancel") || !strings.Contains(again, "clean line") {
		t.Errorf("the page of the job that ended has a button to cancel, or no output:\n%s", again)
	}
	for _, path := range []string{"/jobs/2", "/jobs/0", "/jobs/-1", "/jobs/abc", "/jobs/1x", "/jobs/1/x", "/jobs/"} {
		if code, body := s.get(path); code != http.StatusNotFound || strings.Contains(body, "Web") {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	if code, body := s.get("/jobs/1"); code != http.StatusInternalServerError || strings.Contains(body, "jobs") {
		t.Errorf("without the jobs = %d %q, want 500 without details", code, body)
	}
}

// The file of a job from before arx cleaned the output, or one that somebody
// changed, has the sequences of a terminal: the page takes them out.
func TestJobPageCleansAnOutputFile(t *testing.T) {
	s := shop(t)
	page := s.deploy(t)
	if _, err := s.db.Exec("UPDATE jobs SET state='Done'"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.logs, "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := "\x1b[1;31mred\x1b[0m \x1b]0;x\a<b>\r\b\u009b2J\u202eend\xff\n"
	if err := os.WriteFile(filepath.Join(s.logs, "1", "1.log"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	_, body := s.get(page)
	wantText(t, body, "<pre>red &lt;b&gt;2Jend\n</pre>")
}

// waitingDocker is a fake Docker that says "started" and then waits for the
// file that it returns.
func waitingDocker(t *testing.T) string {
	t.Helper()
	open := filepath.Join(t.TempDir(), "open")
	fakeDocker(t, `echo started; while [ ! -e `+open+` ] && kill -0 $PPID 2>/dev/null; do sleep 0.01; done; echo finished`)
	return open
}

// A test program that dies by the time limit of the tests stops nothing. A
// fake Docker that waits must end without it, or it takes the processor of
// the computer until somebody stops it.
func TestWaitingDockerEndsWithoutItsTest(t *testing.T) {
	waitingDocker(t)
	// The shell starts Docker, waits for its first line and goes away, like
	// a test program that dies while Docker waits.
	said := filepath.Join(t.TempDir(), "said")
	out, err := exec.Command("sh", "-c", `docker > "$0" 2>&1 & echo $!; until [ -s "$0" ]; do sleep 0.01; done`, said).Output()
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid < 1 {
		t.Fatalf("start: %q, %v", out, err)
	}
	for end := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the fake Docker waits without its test")
		}
	}
}

// visit opens the page of a job like a browser, on a server where the time
// for an answer is over before the answer starts. It reads the page until
// the first output of Docker.
func (s *site) visit(t *testing.T, path string) (*httptest.Server, *http.Response, string) {
	t.Helper()
	server := httptest.NewUnstartedServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	server.Config.WriteTimeout = time.Nanosecond
	server.Start()
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.cookie)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	top := ""
	for buffer := make([]byte, 4096); !strings.Contains(top, "started\n"); {
		n, err := res.Body.Read(buffer)
		top += string(buffer[:n])
		if err != nil {
			t.Fatalf("the page ended before the output: %v\n%s", err, top)
		}
	}
	return server, res, top
}

func TestJobPageShowsTheOutputWhileTheJobRuns(t *testing.T) {
	s := shop(t)
	open := waitingDocker(t)
	s.work(t)
	_, res, top := s.visit(t, s.deploy(t))
	// The job still runs: the visitor sees the output and can cancel.
	if job, err := runner.Get(t.Context(), s.db, 1); err != nil || job.State != "Running" {
		t.Fatalf("job = %+v, %v, want a running job", job, err)
	}
	wantText(t, top, `<form class="row live" method="post" action="/jobs/1/cancel">`, "<pre>started\n")
	if strings.Contains(top, "Result") {
		t.Errorf("the page has a result before the end:\n%s", top)
	}
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, string(rest), "finished\n</pre>", `good">Done`, "</html>")
}

func TestJobPageStopsWhenTheVisitorGoesAway(t *testing.T) {
	s := shop(t)
	waitingDocker(t)
	s.work(t)
	server, res, _ := s.visit(t, s.deploy(t))
	res.Body.Close()
	// The server closes only after the end of all its answers.
	closed := make(chan struct{})
	go func() {
		server.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the page continues without a visitor")
	}
	if job, err := runner.Get(t.Context(), s.db, 1); err != nil || job.State != "Running" {
		t.Errorf("job = %+v, %v, want the job that runs without a visitor", job, err)
	}
}

func TestCancelStopsAJob(t *testing.T) {
	s := shop(t)
	waitingDocker(t)
	s.work(t)
	page := s.deploy(t)
	s.visit(t, page)
	if code, place := s.redirect(form(page + "/cancel")); code != http.StatusSeeOther || place != page {
		t.Fatalf("cancel = %d %s, want a redirect to %s", code, place, page)
	}
	// The page ends with the job.
	_, body := s.get(page)
	wantText(t, body, "<pre>started\n", `">Canceled`)
	// A job that ended stays as it is, and a job that does not exist is not found.
	if code, place := s.redirect(form(page + "/cancel")); code != http.StatusSeeOther || place != page {
		t.Errorf("second cancel = %d %s, want a redirect to %s", code, place, page)
	}
	if job, err := runner.Get(t.Context(), s.db, 1); err != nil || job.State != "Canceled" {
		t.Errorf("job = %+v, %v, want a canceled job", job, err)
	}
	if code, place := s.redirect(form("/jobs/9/cancel")); code != http.StatusSeeOther || place != "/jobs/9" {
		t.Errorf("cancel of an unknown job = %d %s, want a redirect to the page that is not found", code, place)
	}
	for _, path := range []string{"/jobs/0/cancel", "/jobs/abc/cancel", "/jobs/-1/cancel", "/jobs/1x/cancel"} {
		if code, _ := s.send(form(path)); code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, code)
		}
	}
	if _, err := s.db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	if code, body := s.send(form("/jobs/9/cancel")); code != http.StatusInternalServerError || strings.Contains(body, "jobs") {
		t.Errorf("without the jobs = %d %q, want 500 without details", code, body)
	}
}

// The runner refuses the cancel of a stop that runs. The visitor gets the
// reason and the way back to the job, not an error of the server.
func TestCancelShowsTheRefusalOfTheRunner(t *testing.T) {
	s := shop(t)
	open := waitingDocker(t)
	// The job gets another number than its service: the way back is to the job.
	if _, err := s.db.Exec("UPDATE services SET state='Deployed'; INSERT INTO jobs(id,service_id,action,trigger,note,state,queued_at) VALUES (4,1,'deploy','manual','','Done',1)"); err != nil {
		t.Fatal(err)
	}
	s.work(t)
	code, page := s.redirect(form("/services/1/jobs", "action", "stop"))
	if code != http.StatusSeeOther || page != "/jobs/5" {
		t.Fatalf("stop = %d %s, want a redirect to /jobs/5", code, page)
	}
	s.visit(t, page)
	// The way back comes from the address only: a field or a header can
	// name another site.
	cancel := form(page+"/cancel", "back", "//evil.example/jobs/5")
	cancel.Header.Set("Referer", "https://evil.example/jobs/5")
	code, body := s.send(cancel)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("cancel of a stop that runs = %d, want 422:\n%s", code, body)
	}
	wantText(t, body, "Request refused. A start, a stop or a restart that runs cannot be canceled", `<a href="/jobs/5">Back to the job</a>`, `<a href="/projects">Back to projects</a>`)
	if strings.Contains(body, "/services/") || strings.Contains(body, "evil") {
		t.Errorf("the way back names a service with the number of the job, or another site:\n%s", body)
	}
	// The stop goes on to its end.
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, body := s.get(page); !strings.Contains(body, `good">Done`) {
		t.Errorf("the job did not end well:\n%s", body)
	}
	if service, err := catalog.Get(t.Context(), s.db, 1); err != nil || service.State != "Stopped" {
		t.Errorf("state = %s, %v, want Stopped", service.State, err)
	}
}

// No worker tells the page of a job that waits: the cancel must do it.
func TestCancelEndsThePageOfAJobThatWaits(t *testing.T) {
	s := shop(t)
	page := s.deploy(t)
	// A job has no output before it starts. This line tells the test that
	// the page read the job and now waits for news of it.
	if err := os.MkdirAll(filepath.Join(s.logs, "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.logs, "1", "1.log"), []byte("started\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, res, top := s.visit(t, page)
	wantText(t, top, "Queued. The output comes while the job runs.")
	if code, place := s.redirect(form(page + "/cancel")); code != http.StatusSeeOther || place != page {
		t.Fatalf("cancel = %d %s, want a redirect to %s", code, place, page)
	}
	rest := make(chan string, 1)
	go func() {
		text, _ := io.ReadAll(res.Body)
		rest <- string(text)
	}()
	select {
	case text := <-rest:
		wantText(t, text, `">Canceled`, "</html>")
	case <-time.After(10 * time.Second):
		t.Fatal("the page of the canceled job continues")
	}
}

// The form of the settings has no address: the browser sends it to the page
// that shows it.
func TestServicePageSavesTheSettings(t *testing.T) {
	s := shop(t)
	save := form("/services/1", "action", "service", "id", "1", "project", "1", "name", "Cache", "kind", "image", "source", "redis")
	if code, place := s.redirect(save); code != http.StatusSeeOther || place != "/services/1" {
		t.Fatalf("save = %d %s, want a redirect to the page of the service", code, place)
	}
	_, body := s.get("/services/1")
	wantText(t, body, "<title>Cache · arx</title>", "redis", "Saved keys: TOKEN")
	if code, body := s.send(form("/services/1", "action", "service", "id", "1", "project", "1", "name", "Cache", "kind", "image", "source", "--privileged")); code != http.StatusUnprocessableEntity {
		t.Errorf("bad source = %d, want 422:\n%s", code, body)
	}
	// The answer never sends the browser to another site.
	for _, path := range []string{"/services/abc", "/services/0", "/services//evil.example", "/services/%2F%2Fevil.example"} {
		if code, place := s.redirect(form(path, "action", "service", "id", "1", "project", "1", "name", "Moved", "kind", "image", "source", "redis")); code == http.StatusSeeOther || strings.HasPrefix(place, "//") {
			t.Errorf("POST %s = %d %s, want no change and no other site", path, code, place)
		}
	}
	if _, body := s.get("/services/1"); strings.Contains(body, "Moved") {
		t.Error("a request to a path that is not a service changed the service")
	}
}

// The next step after the save of a new service is on its page: the
// deployment. The other changes of the list stay on the list.
func TestNewServiceGoesToItsPage(t *testing.T) {
	s := shop(t)
	create := form("/projects", "action", "service", "id", "0", "project", "1", "name", "Api", "kind", "image", "source", "redis")
	if code, place := s.redirect(create); code != http.StatusSeeOther || place != "/services/2" {
		t.Errorf("new service = %d %s, want a redirect to /services/2", code, place)
	}
	if _, body := s.get("/services/2"); !strings.Contains(body, "<title>Api · arx</title>") {
		t.Errorf("the page is not the one of the new service:\n%s", body)
	}
	if code, place := s.redirect(form("/projects", "action", "project", "id", "1", "name", "Store")); code != http.StatusSeeOther || place != "/projects" {
		t.Errorf("new name of a project = %d %s, want a redirect to /projects", code, place)
	}
}

// The page of a service changes only the settings of that service: a form
// with another ID or another action does nothing there.
func TestServicePageChangesOnlyItsService(t *testing.T) {
	s := shop(t)
	ctx := t.Context()
	if id, err := catalog.SaveService(ctx, s.db, catalog.Service{ProjectID: 1, Name: "Api", Kind: "image", Source: "redis"}); err != nil || id != 2 {
		t.Fatal(id, err)
	}
	// A project without services: arx can delete it.
	if id, err := catalog.SaveProject(ctx, s.db, catalog.Project{Name: "Spare"}); err != nil || id != 2 {
		t.Fatal(id, err)
	}
	before, err := catalog.Projects(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	// Each form has its own name: no form fails only from the name of another.
	names := 0
	settings := func(id string) []string {
		names++
		return []string{"action", "service", "id", id, "project", "1", "name", "Moved" + strconv.Itoa(names), "kind", "image", "source", "redis"}
	}
	for name, req := range map[string]*http.Request{
		"the ID of another service":       form("/services/1", settings("2")...),
		"the ID of a new service":         form("/services/1", settings("0")...),
		"an ID that is not the same text": form("/services/1", settings("+1")...),
		"two IDs":                         form("/services/1?id=1", settings("2")...),
		"no ID":                           form("/services/1", settings("")...),
		"a service that does not exist":   form("/services/9", settings("1")...),
		"the deletion of the service":     form("/services/1", "action", "delete-service", "id", "1"),
		"the deletion with another ID":    form("/services/1/delete", "action", "delete-service", "id", "2"),
		"the deletion without an ID":      form("/services/1/delete", "action", "delete-service"),
		"the settings as a deletion":      form("/services/1/delete", settings("1")...),
		"a project as a deletion":         form("/services/2/delete", "action", "delete-project", "id", "2"),
		"the deletion of another one":     form("/services/1", "action", "delete-service", "id", "2"),
		"the deletion of a project":       form("/services/2", "action", "delete-project", "id", "2"),
		"the new name of a project":       form("/services/1", "action", "project", "id", "1", "name", "Moved"),
		"a new project":                   form("/services/1", "action", "project", "id", "0", "name", "Moved"),
		"no action":                       form("/services/1", "id", "1", "name", "Moved"),
	} {
		if code, body := s.send(req); code != http.StatusUnprocessableEntity || !strings.Contains(body, "Request refused") {
			t.Errorf("%s = %d, want 422 with a refusal:\n%s", name, code, body)
		}
	}
	after, err := catalog.Projects(ctx, s.db)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("projects = %+v, %v, want no change from %+v", after, err, before)
	}
}

// A refusal shows the way back to the page of the service, when the address
// of the request has one. The way never comes from the request in another
// form: a header or a field can name another site.
func TestRefusalShowsTheWayBack(t *testing.T) {
	s := shop(t)
	const service, list = `<a href="/services/1">Back to the service</a>`, `<a href="/projects">Back to projects</a>`
	for name, req := range map[string]*http.Request{
		"an unknown action":     form("/services/1/jobs", "action", "down"),
		"a form of another one": form("/services/1", "action", "service", "id", "2"),
		"an ID with a sign":     form("/services/+1/jobs", "action", "down"),
	} {
		code, body := s.send(req)
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, service) || !strings.Contains(body, list) {
			t.Errorf("%s = %d, want 422 with the way back to the service and to the list:\n%s", name, code, body)
		}
	}
	// The list has no service in its address.
	evil := form("/projects?id=1&back=https://evil.example", "action", "delete-project", "id", "1", "back", "//evil.example/services/1")
	evil.Header.Set("Referer", "https://evil.example/services/1")
	code, body := s.send(evil)
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, list) || strings.Contains(body, "/services/") || strings.Contains(body, "evil") {
		t.Errorf("refusal on the list = %d, want 422 with the way back to the list only:\n%s", code, body)
	}
}

// A second click on Delete, or a click on a page that stayed open: the
// service is not there, and a way back to it would end at "not found".
func TestRefusalShowsNoWayBackToAServiceThatIsNotThere(t *testing.T) {
	s := shop(t)
	const list = `<a href="/projects">Back to projects</a>`
	clicks := func() map[string]*http.Request {
		return map[string]*http.Request{
			"a deletion":     form("/services/1/delete", "action", "delete-service", "id", "1"),
			"a deployment":   form("/services/1/jobs", "action", "deploy"),
			"a save":         form("/services/1", "action", "service", "id", "1", "project", "1", "name", "Web", "kind", "image", "source", "nginx"),
			"a webhook less": form("/services/1/hook/remove"),
		}
	}
	if code, place := s.redirect(clicks()["a deletion"]); code != http.StatusSeeOther || place != "/projects" {
		t.Fatalf("delete = %d %s, want a redirect to /projects", code, place)
	}
	for name, req := range clicks() {
		code, body := s.send(req)
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, "ervice not found") || !strings.Contains(body, list) || strings.Contains(body, "/services/") {
			t.Errorf("%s = %d, want 422 with the way back to the list only:\n%s", name, code, body)
		}
	}
	// arx cannot tell that the service is there: the list is the safe way.
	if _, err := s.db.Exec("DROP TABLE services"); err != nil {
		t.Fatal(err)
	}
	code, body := s.send(form("/services/1", "action", "service", "id", "2"))
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, list) || strings.Contains(body, "/services/") {
		t.Errorf("without the table = %d, want 422 with the way back to the list only:\n%s", code, body)
	}
}

func TestDeleteServiceWaitsForItsJobs(t *testing.T) {
	s := shop(t)
	fakeDocker(t, "echo ran")
	page := s.deploy(t)
	remove := form("/services/1/delete", "action", "delete-service", "id", "1")
	code, body := s.send(remove)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("delete with a job that waits = %d, want 422", code)
	}
	// The jobs to cancel are on the page of the service.
	wantText(t, body, "Request refused. The service has a job that waits or runs. Cancel its jobs first.",
		`<a href="/services/1">Back to the service</a>`, `<a href="/projects">Back to projects</a>`)
	if strings.Contains(body, "Invalid settings") {
		t.Errorf("the refusal blames the settings:\n%s", body)
	}
	if code, _ := s.get("/services/1"); code != 200 {
		t.Fatalf("the service is gone: %d", code)
	}
	// After the job, the service goes with its history and the output.
	s.work(t)
	s.get(page)
	logs, err := filepath.Glob(filepath.Join(s.logs, "*", "*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("output files = %v, %v, want one", logs, err)
	}
	remove = form("/services/1/delete", "action", "delete-service", "id", "1")
	if code, place := s.redirect(remove); code != http.StatusSeeOther || place != "/projects" {
		t.Fatalf("delete = %d %s, want a redirect to /projects", code, place)
	}
	for _, path := range []string{"/services/1", page} {
		if code, _ := s.get(path); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	if _, err := os.Stat(logs[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the output is still there: %v", err)
	}
}
