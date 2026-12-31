package web

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
)

func registerProjects(mux *http.ServeMux, db *sql.DB, jobs *runner.Runner) {
	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		projects, err := catalog.Projects(r.Context(), db)
		if err != nil {
			internalError(w, err)
			return
		}
		pages.ExecuteTemplate(w, "projects.html", projects)
	})
	// One administrator and one Docker host. Never race an edit against a
	// deletion.
	var changes sync.Mutex
	change := func(w http.ResponseWriter, r *http.Request) {
		if !parseForm(w, r) {
			return
		}
		if !changes.TryLock() {
			http.Error(w, "Another change is in progress. Try again shortly.", http.StatusConflict)
			return
		}
		defer changes.Unlock()
		if err := changeProject(w, r, db, jobs); err != nil {
			changeFailed(w, err)
			return
		}
		// Back to the page of the form.
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
	}
	mux.HandleFunc("POST /projects", change)
	// The form of the settings has no address: on the page of a service, the
	// browser sends it there.
	mux.HandleFunc("POST /services/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := pathID(w, r); ok {
			change(w, r)
		}
	})
}

// changeFailed tells why arx refused a change.
func changeFailed(w http.ResponseWriter, err error) {
	code := http.StatusUnprocessableEntity
	switch {
	case errors.Is(err, catalog.ErrInvalid):
	case errors.Is(err, runner.ErrDocker):
		code = http.StatusBadGateway
	default:
		internalError(w, errors.New("could not update the project database"))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	pages.ExecuteTemplate(w, "project-error", err.Error())
}

func changeProject(w http.ResponseWriter, r *http.Request, db *sql.DB, jobs *runner.Runner) error {
	ctx := r.Context()
	field := r.PostForm.Get
	id, err := strconv.ParseInt(field("id"), 10, 64)
	if err != nil || id < 0 {
		return catalog.ErrInvalid
	}
	action := field("action")
	switch action {
	case "project":
		_, err = catalog.SaveProject(ctx, db, catalog.Project{ID: id, Name: field("name")})
	case "delete-project":
		err = catalog.DeleteProject(ctx, db, id)
	case "service":
		project, _ := strconv.ParseInt(field("project"), 10, 64)
		_, err = catalog.SaveService(ctx, db, catalog.Service{
			ID: id, ProjectID: project, Name: field("name"),
			Kind: field("kind"), Source: field("source"), Branch: field("branch"),
			Env: field("env"), Volumes: field("volumes"), Ports: field("ports"),
			CPUs: field("cpus"), Memory: field("memory"),
		})
	case "delete-service":
		// Docker can need more time than other answers have.
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		err = jobs.Remove(ctx, id)
	default:
		return catalog.ErrInvalid
	}
	return err
}
