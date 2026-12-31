package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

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
func TestServicePageOffersTheActionsOfItsState(t *testing.T) {
	s := shop(t)
	button := regexp.MustCompile(`<button[^>]* value="([a-z]+)"`)
	for state, want := range map[string]string{
		"Draft": "deploy", "Deploying": "deploy", "Deleting": "deploy",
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
		if !found || strings.Join(got, " ") != want {
			t.Errorf("%s: the buttons are %q, want %q:\n%s", state, got, want, form)
		}
		// Docker has no logs of a draft.
		if logs := strings.Contains(form, `<a href="/services/1/logs">Logs</a>`); logs != (state != "Draft") {
			t.Errorf("%s: the link to the logs is there: %v:\n%s", state, logs, form)
		}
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
	for _, action := range []string{"deploy", "restart", "stop"} {
		if _, err := s.jobs.Add(t.Context(), 1, action, "manual", ""); err != nil {
			t.Fatal(err)
		}
	}
	// The first job runs, the second one ended and the third one waits.
	if _, err := s.db.Exec("UPDATE jobs SET state='Running' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if err := s.jobs.Cancel(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	part := actions()
	wantText(t, part, `<form class="row" method="post" action="/jobs/1/cancel">`, `<a href="/jobs/1">deploy 1</a>`, `wait">Running</span>`,
		`<form class="row" method="post" action="/jobs/3/cancel">`, `<a href="/jobs/3">stop 3</a>`, `wait">Queued</span>`)
	if strings.Contains(part, "/jobs/2") || strings.Count(part, ">Cancel</button>") != 2 {
		t.Errorf("the actions show a job that ended, or not one button for each other job:\n%s", part)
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
