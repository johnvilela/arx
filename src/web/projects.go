package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/docker"
	"arx/src/proxy"
	"arx/src/runner"
)

const defaultMemory = "256"

func registerProjects(mux *http.ServeMux, db *sql.DB, jobs *runner.Runner, monitor *docker.Monitor, record *journal) {
	show := func(w http.ResponseWriter, r *http.Request) {
		projects, err := catalog.Projects(r.Context(), db)
		if err != nil {
			internalError(w, err)
			return
		}
		if r.URL.Path == "/storage" {
			saved := make(map[string]bool)
			for _, p := range projects {
				for _, s := range p.Services {
					for line := range strings.SplitSeq(s.Volumes, "\n") {
						name, _, _ := strings.Cut(line, ":")
						saved[fmt.Sprintf("arx-s%d_%s", s.RunID, name)] = true
					}
				}
			}
			unused, err := docker.UnusedVolumes(r.Context(), monitor.Socket, saved)
			pages.ExecuteTemplate(w, "storage.html", struct {
				Unused map[string]int64
				Failed bool
			}{unused, err != nil})
			return
		}
		pages.ExecuteTemplate(w, "projects.html", struct {
			Projects   []catalog.Project
			Containers snapshot
		}{projects, monitor.List(r.Context(), 0)})
	}
	mux.HandleFunc("GET /projects", show)
	mux.HandleFunc("GET /storage", show)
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
		service, err := changeProject(w, r, db, jobs, record)
		if err != nil {
			changeFailed(w, r, db, err)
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
	// On the page of a service, each address makes one change, and only to
	// its own service: the ID of the form must be the ID of the address. A
	// refusal then knows the way back to the page.
	own := func(action string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, ok := pathID(w, r)
			if !ok || !parseForm(w, r) {
				return
			}
			if r.PostForm.Get("action") != action || r.PostForm.Get("id") != strconv.FormatInt(id, 10) {
				changeFailed(w, r, db, catalog.ErrRefused)
				return
			}
			change(w, r)
		}
	}
	// The form of the settings has no address: the browser sends it to the
	// address of the page.
	mux.HandleFunc("POST /services/{id}", own("service"))
	mux.HandleFunc("POST /services/{id}/delete", own("delete-service"))
}

// changeFailed tells why arx refused a change. The address of a request
// about one service or one job has its ID: the page then shows the way back
// to it. The way never comes from a header or a field, which can name
// another site.
func changeFailed(w http.ResponseWriter, r *http.Request, db *sql.DB, err error) {
	code := http.StatusUnprocessableEntity
	switch {
	case errors.Is(err, catalog.ErrInvalid):
	case errors.Is(err, runner.ErrDocker):
		code = http.StatusBadGateway
	default:
		// The log needs the reason. An error that comes here is of SQLite or
		// of a file of arx: it has no value of the form and no secret. An
		// error with one must be a refusal, which only the page shows.
		internalError(w, fmt.Errorf("could not update the project database: %w", err))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	back := struct {
		Reason       string
		Service, Job int64
	}{Reason: err.Error()}
	// {id} is the ID of a job in the addresses of the jobs, else of a service.
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if strings.HasPrefix(r.URL.Path, "/jobs/") {
		back.Job = id
	} else {
		// Only to a service that is there: after its deletion, the way would
		// end at "not found". Without an answer, the list is the safe way.
		db.QueryRowContext(r.Context(), "SELECT id FROM services WHERE id=?", id).Scan(&back.Service)
	}
	pages.ExecuteTemplate(w, "project-error", back)
}

// changeProject makes the change of a form. It returns the ID of the service
// that it saved, or 0. The journal gets a deletion, with the names: nobody
// knows them after it.
func changeProject(w http.ResponseWriter, r *http.Request, db *sql.DB, jobs *runner.Runner, record *journal) (saved int64, err error) {
	ctx := r.Context()
	field := r.PostForm.Get
	id, err := strconv.ParseInt(field("id"), 10, 64)
	if err != nil || id < 0 {
		return 0, catalog.ErrRefused
	}
	action := field("action")
	switch action {
	case "project":
		_, err = catalog.SaveProject(ctx, db, catalog.Project{ID: id, Name: field("name")})
	case "delete-project":
		var name string
		db.QueryRowContext(ctx, "SELECT name FROM projects WHERE id=?", id).Scan(&name)
		if err = jobs.RemoveProject(ctx, id); err == nil {
			record.print("%s deleted the project %q", visitor(r), name)
		}
	case "service":
		memory := field("memory")
		if id == 0 && !r.PostForm.Has("memory") && field("kind") != "compose" {
			memory = defaultMemory
		}
		if err := jobs.CheckPort(field("ports")); err != nil {
			return 0, err
		}
		domain := strings.ToLower(strings.TrimSpace(field("domain")))
		if domain != "" {
			if jobs.Proxy == nil {
				return 0, fmt.Errorf("%w. A public domain needs the arx proxy.", catalog.ErrInvalid)
			}
			if err := proxy.CheckDomain(domain); err != nil {
				return 0, fmt.Errorf("%w. %s", catalog.ErrInvalid, err)
			}
			// A service keeps its domain without a new answer of the DNS
			// servers: its record can go away, and they take up to 5 seconds.
			// Without the row, such as for a new service, arx asks them.
			var old string
			db.QueryRowContext(ctx, "SELECT domain FROM services WHERE id=?", id).Scan(&old)
			if domain != old {
				if _, problem := lookUp(ctx, domain, jobs.Proxy.IP); problem != "" {
					return 0, fmt.Errorf("%w. %s", catalog.ErrInvalid, problem)
				}
			}
		}
		project, _ := strconv.ParseInt(field("project"), 10, 64)
		// The routes of the proxy change in the transaction of the save.
		saved, err = jobs.Proxy.Save(ctx, func(routes func(*sql.Tx) error) (int64, error) {
			return catalog.SaveService(ctx, db, catalog.Service{
				HealthPath: field("health_path"), Domain: domain, ID: id, ProjectID: project, Name: field("name"),
				Kind: field("kind"), Source: field("source"), Branch: field("branch"),
				Env: field("env"), Volumes: field("volumes"), Ports: field("ports"),
				CPUs: field("cpus"), Memory: memory,
				OnPush: r.PostForm.Has("on_push"), // A box without a mark sends nothing.
			}, routes)
		})
		// The settings say what runs on the server: the journal has who
		// saved them, and never a value of them.
		if err == nil {
			verb := "changed"
			if id == 0 {
				verb = "added"
			}
			record.print("%s %s %s", visitor(r), verb, named(ctx, db, saved))
		}
	case "delete-service":
		// Docker can need more time than other answers have.
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		service := named(ctx, db, id)
		if err = jobs.Remove(ctx, id); err == nil {
			record.print("%s deleted %s", visitor(r), service)
		}
	default:
		return 0, catalog.ErrRefused
	}
	return saved, err
}

// named returns a service with its project, for a line of the journal.
func named(ctx context.Context, db *sql.DB, id int64) string {
	var name, project string
	db.QueryRowContext(ctx, "SELECT s.name,p.name FROM services s JOIN projects p ON p.id=s.project_id WHERE s.id=?", id).Scan(&name, &project)
	return fmt.Sprintf("the service %q of the project %q", name, project)
}
