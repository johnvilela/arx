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
	// change makes the change that a parsed form asks for.
	change := func(w http.ResponseWriter, r *http.Request) {
		if !changes.TryLock() {
			http.Error(w, "Another change is in progress. Try again shortly.", http.StatusConflict)
			return
		}
		defer changes.Unlock()
		service, err := changeProject(w, r, db, jobs)
		if err != nil {
			changeFailed(w, err)
			return
		}
		// After the save of a service, its page has the next step. The other
		// changes are on the list.
		next := "/projects"
		if service > 0 {
			next = "/services/" + strconv.FormatInt(service, 10)
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
	mux.HandleFunc("POST /projects", func(w http.ResponseWriter, r *http.Request) {
		if parseForm(w, r) {
			change(w, r)
		}
	})
	// The form of the settings has no address: on the page of a service, the
	// browser sends it there. This address changes only the settings of its
	// own service: the ID of the form must be the ID of the address.
	mux.HandleFunc("POST /services/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok || !parseForm(w, r) {
			return
		}
		if r.PostForm.Get("action") != "service" || r.PostForm.Get("id") != strconv.FormatInt(id, 10) {
			changeFailed(w, catalog.ErrInvalid)
			return
		}
		change(w, r)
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

// changeProject makes the change of a form. It returns the ID of the service
// that it saved, or 0.
func changeProject(w http.ResponseWriter, r *http.Request, db *sql.DB, jobs *runner.Runner) (saved int64, err error) {
	ctx := r.Context()
	field := r.PostForm.Get
	id, err := strconv.ParseInt(field("id"), 10, 64)
	if err != nil || id < 0 {
		return 0, catalog.ErrInvalid
	}
	action := field("action")
	switch action {
	case "project":
		_, err = catalog.SaveProject(ctx, db, catalog.Project{ID: id, Name: field("name")})
	case "delete-project":
		err = catalog.DeleteProject(ctx, db, id)
	case "service":
		if err := jobs.CheckPort(field("ports")); err != nil {
			return 0, err
		}
		project, _ := strconv.ParseInt(field("project"), 10, 64)
		saved, err = catalog.SaveService(ctx, db, catalog.Service{
			ID: id, ProjectID: project, Name: field("name"),
			Kind: field("kind"), Source: field("source"), Branch: field("branch"),
			Env: field("env"), Volumes: field("volumes"), Ports: field("ports"),
			CPUs: field("cpus"), Memory: field("memory"),
			OnPush: r.PostForm.Has("on_push"), // A box without a mark sends nothing.
		})
	case "delete-service":
		// Docker can need more time than other answers have.
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		err = jobs.Remove(ctx, id)
	default:
		return 0, catalog.ErrInvalid
	}
	return saved, err
}
