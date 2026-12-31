package web

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"html/template"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"arx/src/catalog"
	"arx/src/docker"
	"arx/src/runner"
)

// servicePage is what the page of a service shows.
type servicePage struct {
	Slug              string
	ReferencesChanged bool
	Project           catalog.Project
	Service           catalog.Service // Without the values of its variables.
	Jobs              []runner.Job    // The history, from the newest job.
	// The job that runs, then the jobs that wait in the order in which
	// they run.
	Queue []runner.Job
	// A deletion of the service runs now. Without one, a service in the
	// state Deleting is what a deletion left when Docker refused.
	Removing   bool
	Containers snapshot
}

func registerJobs(mux *http.ServeMux, db *sql.DB, jobs *runner.Runner, monitor *docker.Monitor) {
	mux.HandleFunc("GET /services/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		page, err := findService(r.Context(), db, id)
		if err == nil {
			page.Jobs, err = runner.Jobs(r.Context(), db, id)
		}
		if err != nil {
			missing(w, r, err)
			return
		}
		for _, job := range slices.Backward(page.Jobs) {
			if !job.Ended() {
				page.Queue = append(page.Queue, job)
			}
		}
		page.Removing = jobs.Removing(id)
		page.Slug = catalog.Slug(page.Service.Name)
		page.ReferencesChanged = catalog.ReferencesChanged(r.Context(), db, id)
		if hasContainers(page.Service.State) {
			page.Containers = monitor.List(r.Context(), page.Service.RunID)
		}
		pages.ExecuteTemplate(w, "service.html", page)
	})
	mux.HandleFunc("POST /services/{id}/jobs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok || !parseForm(w, r) {
			return
		}
		job, err := jobs.Add(r.Context(), id, r.PostForm.Get("action"), "manual", "")
		if err != nil {
			changeFailed(w, r, db, err)
			return
		}
		http.Redirect(w, r, "/jobs/"+strconv.FormatInt(job, 10), http.StatusSeeOther)
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		job, err := runner.Get(r.Context(), db, id)
		var page struct {
			servicePage
			Job runner.Job
		}
		if err == nil {
			page.Job = job
			page.servicePage, err = findService(r.Context(), db, job.ServiceID)
		}
		if err != nil {
			missing(w, r, err)
			return
		}
		// A job can run for longer than the time of the other answers. Each
		// part goes to the browser when it comes: this needs no script.
		answer := http.NewResponseController(w)
		w = live{w, answer}
		pages.ExecuteTemplate(w, "job-top", page)
		answer.Flush()
		job, err = jobs.Follow(r.Context(), id, &pageText{w: w, flush: answer.Flush})
		if err != nil {
			return // The visitor went away, or the next request shows the problem.
		}
		pages.ExecuteTemplate(w, "job-end", job)
	})
	mux.HandleFunc("POST /jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		switch err := jobs.Cancel(r.Context(), id); {
		case errors.Is(err, catalog.ErrInvalid):
			changeFailed(w, r, db, err) // The runner cancels no start, stop or restart that runs.
		case err != nil:
			internalError(w, err)
		default:
			// The page of the job shows the result, also when the job ended before.
			http.Redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		}
	})
}

// patience is the time that a visitor has to take each part of a page that
// stays open.
var patience = 30 * time.Second

// live is the answer of a page that stays open. It has no time for the whole
// answer: each part has its own. After a part that the visitor did not take,
// the server closes the connection and ends the context of the request.
type live struct {
	http.ResponseWriter
	answer *http.ResponseController
}

func (l live) Write(p []byte) (int, error) {
	l.answer.SetWriteDeadline(time.Now().Add(patience))
	return l.ResponseWriter.Write(p)
}

// pageText writes the output of Docker as the text of a page: without what
// a terminal obeys, and with the HTML escaped.
type pageText struct {
	w     io.Writer
	flush func() error
	plain runner.Plain
}

func (t *pageText) Write(p []byte) (int, error) {
	// One write: a page that stays open gives each write its own time.
	var safe bytes.Buffer
	template.HTMLEscape(&safe, t.plain.Text(p))
	t.w.Write(safe.Bytes())
	t.flush()
	return len(p), nil
}

// pathID returns the ID in the path. When it returns false, the visitor
// already has the answer.
func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
	}
	return id, err == nil && id > 0
}

// missing answers a request for a row that is not there, or that the
// database could not give.
func missing(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	internalError(w, err)
}

// findService returns a service with its project, or sql.ErrNoRows.
// shortcut: it reads the list of all projects, add a query when a server has
// hundreds of services.
func findService(ctx context.Context, db *sql.DB, id int64) (servicePage, error) {
	projects, err := catalog.Projects(ctx, db)
	for _, project := range projects {
		for _, service := range project.Services {
			if service.ID == id {
				return servicePage{Project: project, Service: service}, nil
			}
		}
	}
	return servicePage{}, cmp.Or(err, sql.ErrNoRows)
}
