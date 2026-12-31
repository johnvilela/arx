package web

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/deploy"
)

var dockerFailed = errors.New("Docker could not finish the operation. Check the source, Docker plugins and port availability before retrying.")

func registerProjects(mux *http.ServeMux, db *sql.DB, socket string) {
	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		projects, err := catalog.Projects(r.Context(), db)
		if err != nil {
			internalError(w, err)
			return
		}
		pages.ExecuteTemplate(w, "projects.html", projects)
	})
	// One administrator and one Docker host. Never race an edit or deletion
	// against a deployment or queue a duplicate click behind a long build.
	var changes sync.Mutex
	mux.HandleFunc("POST /projects", func(w http.ResponseWriter, r *http.Request) {
		if !parseForm(w, r) {
			return
		}
		if !changes.TryLock() {
			http.Error(w, "Another change is in progress. Try again shortly.", http.StatusConflict)
			return
		}
		defer changes.Unlock()
		err := changeProject(w, r, db, socket)
		switch {
		case err == nil:
			http.Redirect(w, r, "/projects", http.StatusSeeOther)
		case errors.Is(err, catalog.ErrInvalid):
			projectProblem(w, http.StatusUnprocessableEntity, err)
		case errors.Is(err, dockerFailed):
			projectProblem(w, http.StatusBadGateway, dockerFailed)
		default:
			internalError(w, errors.New("could not update the project database"))
		}
	})
}

func projectProblem(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	pages.ExecuteTemplate(w, "project-error", err.Error())
}

func changeProject(w http.ResponseWriter, r *http.Request, db *sql.DB, socket string) error {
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
			Kind: field("kind"), Source: field("source"),
			Env: field("env"), Volumes: field("volumes"), Ports: field("ports"),
		})
	case "deploy", "delete-service":
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(11 * time.Minute))
		if action == "delete-service" {
			runID, err := catalog.CleanupID(ctx, db, id)
			if err != nil {
				return err
			}
			if runID != 0 && deploy.Down(ctx, socket, runID) != nil {
				return dockerFailed
			}
			return catalog.DeleteService(ctx, db, id)
		}
		s, err := catalog.Get(ctx, db, id)
		if err != nil {
			return err
		}
		// Record the attempt before Docker can create resources. Even if arx
		// stops mid-build, removal must still clean up this Compose project.
		if err = catalog.SetState(ctx, db, id, "Deploying"); err != nil {
			return err
		}
		err = deploy.Up(ctx, socket, deploy.Spec{
			ID: s.RunID, Kind: s.Kind, Source: s.Source,
			Env: s.Env, Volumes: s.Volumes, Ports: s.Ports,
		})
		return finishDeploy(context.WithoutCancel(ctx), db, id, err)
	default:
		return catalog.ErrInvalid
	}
	return err
}

func finishDeploy(ctx context.Context, db *sql.DB, id int64, result error) error {
	state := "Deployed"
	if result != nil {
		state = "Failed"
		result = dockerFailed
	}
	return errors.Join(result, catalog.SetState(ctx, db, id, state))
}
