package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

// during sends a request like call does, and calls admin while the request
// is open: arx has the first part of the body then, and waits for the rest.
func (s *site) during(t *testing.T, admin func(), path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	open, send := io.Pipe()
	req, rec := httptest.NewRequest("POST", path, open), httptest.NewRecorder()
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	}()
	// The write returns when arx has this part.
	if _, err := send.Write([]byte(body[:1])); err != nil {
		t.Fatal(err)
	}
	admin()
	if _, err := send.Write([]byte(body[1:])); err != nil {
		t.Fatal(err)
	}
	send.Close()
	<-done
	return rec
}

// A caller can keep its request open: arx waits some seconds for the body.
// The admin stops the service in that time. The request must not add a
// deployment behind the stop: it would start the service again.
func TestWebhookOpenDuringAStopDeploysNothing(t *testing.T) {
	body := appPush("org/app", "refs/heads/main", "open")
	for name, request := range map[string]func(t *testing.T, s *site) (path string, headers []string){
		"a push to the App": func(t *testing.T, s *site) (string, []string) {
			return "/hooks/github", []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body)}
		},
		"a push to the webhook": func(t *testing.T, s *site) (string, []string) {
			return s.hookPath(t, 1), []string{"X-GitHub-Event", "push", "X-Hub-Signature-256", signed(s.newHook(t, 1), body)}
		},
		"a script": func(t *testing.T, s *site) (string, []string) {
			return s.hookPath(t, 1), []string{"Authorization", "Bearer " + s.newHook(t, 1)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := connected(t)
			path, headers := request(t, s)
			var stop int64
			rec := s.during(t, func() {
				// The admin stops the service, and the stop ends.
				var err error
				if stop, err = s.jobs.Add(t.Context(), 1, "stop", "manual", ""); err == nil {
					_, err = s.db.Exec("UPDATE jobs SET state='Done'; UPDATE services SET state='Stopped'")
				}
				if err != nil {
					t.Fatal(err)
				}
			}, path, body, headers...)
			if rec.Code != http.StatusOK || rec.Body.String() != onlyAdmin {
				t.Errorf("the request that was open during the stop = %d %q, want 200 and the reason", rec.Code, rec.Body)
			}
			if job := s.wantJobs(t, 1); job.ID != stop {
				t.Errorf("the newest job = %+v, want only the stop", job)
			}
		})
	}
}

// Two webhook requests and a stop of the admin come at the same time. Each
// request deploys before the stop or not at all: no deployment is behind
// the stop in the queue.
func TestWebhooksAndAStopAtTheSameTime(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	for round := range 30 {
		if _, err := s.db.Exec("DELETE FROM jobs"); err != nil {
			t.Fatal(err)
		}
		var answers [2]*httptest.ResponseRecorder
		var stop int64
		var stopErr error
		var group sync.WaitGroup
		group.Go(func() {
			answers[0] = s.event("push", appPush("org/app", "refs/heads/main", strconv.Itoa(round)))
		})
		group.Go(func() { answers[1] = s.call(path, "", "Authorization", "Bearer "+secret) })
		group.Go(func() { stop, stopErr = s.jobs.Add(t.Context(), 1, "stop", "manual", "") })
		group.Wait()
		if stopErr != nil {
			t.Fatal(stopErr)
		}
		// Both requests ask for the same deployment: one job at most.
		var deployments, behind int
		if err := s.db.QueryRow("SELECT count(*),count(*) FILTER (WHERE id>?) FROM jobs WHERE trigger='webhook'", stop).Scan(&deployments, &behind); err != nil {
			t.Fatal(err)
		}
		accepted := 0
		for _, rec := range answers {
			switch {
			case rec.Code == http.StatusAccepted:
				accepted++
			case rec.Code != http.StatusOK || rec.Body.String() != onlyAdmin:
				t.Errorf("round %d: a request = %d %q, want 202, or 200 and the reason", round, rec.Code, rec.Body)
			}
		}
		if behind != 0 || deployments > 1 || (deployments == 1) != (accepted > 0) {
			t.Errorf("round %d: %d deployments, %d behind the stop, %d requests with 202: want no deployment behind the stop, and one when a request got 202",
				round, deployments, behind, accepted)
		}
	}
}
