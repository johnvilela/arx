package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
)

func (s *site) setState(t *testing.T, state string) {
	t.Helper()
	if err := catalog.SetState(t.Context(), s.db, 1, state); err != nil {
		t.Fatal(err)
	}
}

// A button is there only when its action makes sense for the state. After
// an edit or a failed deployment, arx does not know if the containers run.
// A service in deletion takes no job.
func TestServicePageOffersTheActionsOfItsState(t *testing.T) {
	s := shop(t)
	button := regexp.MustCompile(`<button[^>]* value="([a-z]+)"`)
	for state, want := range map[string]string{
		"Draft": "deploy", "Deploying": "deploy", "Deleting": "",
		"Deployed": "deploy restart stop", "Stopped": "deploy start",
		"Changed": "deploy start restart stop", "Failed": "deploy start restart stop",
	} {
		s.setState(t, state)
		_, body := s.get("/services/1")
		_, form, found := strings.Cut(body, `action="/services/1/jobs">`)
		form, _, _ = strings.Cut(form, "</form>")
		var got []string
		for _, match := range button.FindAllStringSubmatch(form, -1) {
			got = append(got, match[1])
		}
		if found != (want != "") || strings.Join(got, " ") != want {
			t.Errorf("%s: the buttons are %q, want %q:\n%s", state, got, want, form)
		}
		// Docker has no logs of a draft.
		if logs := strings.Contains(body, `<a href="/services/1/logs">Logs</a>`); logs != (state != "Draft" && state != "Deleting") {
			t.Errorf("%s: the link to the logs is there: %v:\n%s", state, logs, form)
		}
		// The page gives the address only when the app can answer there. It
		// is the one that answers on the server: the port of the container
		// is not a part of it.
		address := strings.Contains(body, "On the server, the app listens on <code>127.0.0.1:8081</code>.")
		if address != (state == "Deployed" || state == "Changed") || strings.Contains(body, "listens") != address {
			t.Errorf("%s: the address where the app listens is there: %v:\n%s", state, address, body)
		}
	}
}

// A state blinks only when arx works on it now. The other yellow states
// wait: for the admin, or for the jobs before them.
func TestStateBlinksOnlyForWork(t *testing.T) {
	for state, class := range map[string]string{
		"Draft": "", "Stopped": "", "Canceled": "",
		"Deployed": "good", "Done": "good", "Failed": "bad",
		"Deploying": "wait", "Running": "wait",
		"Changed": "pending", "Deleting": "pending", "Queued": "pending",
	} {
		var page strings.Builder
		if err := pages.ExecuteTemplate(&page, "state", state); err != nil {
			t.Fatal(err)
		}
		if want := `<span class="state ` + class + `">` + state + `</span>`; page.String() != want {
			t.Errorf("state = %s, want %s", &page, want)
		}
	}
}

// Docker can refuse the removal of a service. The service then stays in
// deletion: its page says what to do, and only a new deletion goes on.
func TestServicePageOfADeletionThatDidNotEnd(t *testing.T) {
	s := shop(t)
	s.setState(t, "Deployed")
	remove := func() (int, string) {
		return s.send(form("/services/1/delete", "action", "delete-service", "id", "1"))
	}
	const advice = "arx could not finish the deletion. Delete the service again."
	if _, body := s.get("/services/1"); strings.Contains(body, advice) {
		t.Fatalf("the page of a deployed service talks about a deletion:\n%s", body)
	}
	fakeDocker(t, "exit 1")
	if code, _ := remove(); code != http.StatusBadGateway {
		t.Fatalf("delete = %d, want 502", code)
	}
	_, body := s.get("/services/1")
	wantText(t, body, `<span class="state pending">Deleting</span>`, `<p class="problem">`+advice+`</p>`, `name="action" value="delete-service"`)
	if strings.Contains(body, `action="/services/1/jobs"`) {
		t.Errorf("the page of a service in deletion has actions:\n%s", body)
	}
	// No edit and no job bring the service back: Docker can have a part of it.
	code, body := s.send(form("/services/1", "action", "service", "id", "1", "project", "1", "name", "Web", "kind", "image", "source", "redis"))
	wantText(t, body, "Request refused. The service is in deletion. Delete the service again.", `<a href="/services/1">Back to the service</a>`)
	if code != http.StatusUnprocessableEntity {
		t.Errorf("edit = %d, want 422", code)
	}
	if code, _ := s.send(form("/services/1/jobs", "action", "deploy")); code != http.StatusUnprocessableEntity {
		t.Errorf("deploy = %d, want 422", code)
	}
	if _, body := s.get("/services/1"); !strings.Contains(body, ">Deleting</span>") || strings.Contains(body, "redis") {
		t.Errorf("the service changed:\n%s", body)
	}

	// While a deletion runs, the page does not say that it failed.
	open := waitingDocker(t)
	done := make(chan int, 1)
	go func() {
		code, _ := remove()
		done <- code
	}()
	for end := time.Now().Add(10 * time.Second); !s.jobs.Removing(1); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no deletion runs")
		}
	}
	_, body = s.get("/services/1")
	wantText(t, body, `<span class="state wait">Deleting</span>`)
	if strings.Contains(body, advice) || strings.Contains(body, `action="/services/1/jobs"`) {
		t.Errorf("the page of a deletion that runs has the advice or actions:\n%s", body)
	}
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusSeeOther {
		t.Errorf("second delete = %d, want 303", code)
	}
	if code, _ := s.get("/services/1"); code != http.StatusNotFound {
		t.Errorf("the service is still there: %d", code)
	}
}

func TestControlAddsAJob(t *testing.T) {
	s := shop(t)
	// Docker has nothing of a draft.
	for _, action := range []string{"start", "stop", "restart"} {
		code, body := s.send(form("/services/1/jobs", "action", action))
		if code != http.StatusUnprocessableEntity {
			t.Errorf("%s of a draft = %d, want 422", action, code)
		}
		wantText(t, body, "not deployed yet")
	}
	s.setState(t, "Deployed")
	for i, action := range []string{"stop", "start", "restart"} {
		want := "/jobs/" + string(rune('1'+i))
		if code, place := s.redirect(form("/services/1/jobs", "action", action)); code != http.StatusSeeOther || place != want {
			t.Errorf("%s = %d %s, want a redirect to %s", action, code, place, want)
		}
		// A form from another site adds no job.
		req := form("/services/1/jobs", "action", action)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		if code, _ := s.send(req); code != http.StatusForbidden {
			t.Errorf("%s from another site = %d, want 403", action, code)
		}
	}
	jobs, err := runner.Jobs(t.Context(), s.db, 1)
	if err != nil || len(jobs) != 3 || jobs[0].Action != "restart" || jobs[2].Action != "stop" || jobs[2].Trigger != "manual" {
		t.Errorf("jobs = %+v, %v, want the three jobs that wait", jobs, err)
	}
	// The history names the action.
	_, body := s.get("/services/1")
	wantText(t, body, "stop 1", "start 2", "restart 3")
}

// Docker ends a start, a stop or a restart that already runs: a cancel then
// only makes the result wrong. The pages offer the cancel where it works.
func TestPagesOfferACancelOnlyWhereItWorks(t *testing.T) {
	s := shop(t)
	s.setState(t, "Deployed")
	server := httptest.NewServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	t.Cleanup(server.Close)
	for _, action := range []string{"deploy", "start", "stop", "restart"} {
		id, err := s.jobs.Add(t.Context(), 1, action, "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		job := strconv.FormatInt(id, 10)
		for _, state := range []string{"Queued", "Running", "Done"} {
			if _, err := s.db.Exec("UPDATE jobs SET state=? WHERE id=?", state, id); err != nil {
				t.Fatal(err)
			}
			if state == "Done" {
				break // The next job is the only one that did not end.
			}
			_, service := s.get("/services/1")
			// The page of a job that did not end has no end: the visitor goes away.
			res, top := s.open(t, server, "/jobs/"+job, 200, "<pre>")
			res.Body.Close()
			wantText(t, service, `<a href="/jobs/`+job+`">`+action+` `+job+`</a>`, state+`</span>`)
			wantText(t, top, `role="status">`+state+`. The output comes while the job runs.</span>`)
			want := state == "Queued" || action == "deploy"
			for name, page := range map[string]string{"service": service, "job": top} {
				if got := strings.Contains(page, `action="/jobs/`+job+`/cancel"`) && strings.Contains(page, ">Cancel</button>"); got != want {
					t.Errorf("%s %s: the page of the %s has a cancel: %v, want %v:\n%s", action, state, name, got, want, page)
				}
			}
		}
	}
}

// A service with a job that waits or runs cannot be deleted: its page shows
// such a job with the button that cancels it, without a search in the history.
func TestServicePageShowsTheJobsThatDidNotEnd(t *testing.T) {
	s := shop(t)
	// actions returns the part of the page with the actions.
	actions := func() string {
		t.Helper()
		_, body := s.get("/services/1")
		_, part, found := strings.Cut(body, `aria-labelledby="actions"`)
		part, _, _ = strings.Cut(part, "</section>")
		if !found {
			t.Fatalf("the page has no actions:\n%s", body)
		}
		return part
	}
	if part := actions(); strings.Contains(part, "/cancel") {
		t.Errorf("without a job, the actions cancel one:\n%s", part)
	}
	s.setState(t, "Deployed")
	for _, action := range []string{"deploy", "restart", "stop", "start"} {
		if _, err := s.jobs.Add(t.Context(), 1, action, "manual", ""); err != nil {
			t.Fatal(err)
		}
	}
	// The first job runs, the second one ended and the other ones wait.
	if _, err := s.db.Exec("UPDATE jobs SET state='Running' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if err := s.jobs.Cancel(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	part := actions()
	wantText(t, part, `<form class="row" method="post" action="/jobs/1/cancel">`, `<a href="/jobs/1">deploy 1</a>`, `wait">Running</span>`,
		`<form class="row" method="post" action="/jobs/3/cancel">`, `<a href="/jobs/3">stop 3</a>`, `pending">Queued</span>`)
	if strings.Contains(part, "/jobs/2") || strings.Count(part, ">Cancel</button>") != 3 {
		t.Errorf("the actions show a job that ended, or not one button for each other job:\n%s", part)
	}
	// The job that runs comes first, then the next ones in their order.
	if first, next, last := strings.Index(part, `href="/jobs/1"`), strings.Index(part, `href="/jobs/3"`), strings.Index(part, `href="/jobs/4"`); first > next || next > last || last < 0 {
		t.Errorf("the jobs are not in the order in which they run:\n%s", part)
	}
	// The button takes the job out of the queue, and the page of the service
	// then has no button for it.
	if code, place := s.redirect(form("/jobs/3/cancel")); code != http.StatusSeeOther || place != "/jobs/3" {
		t.Fatalf("cancel = %d %s, want a redirect to the job", code, place)
	}
	if part := actions(); strings.Contains(part, "/jobs/3") || !strings.Contains(part, `action="/jobs/1/cancel"`) {
		t.Errorf("after the cancel, the actions do not show only the job that runs:\n%s", part)
	}
}
