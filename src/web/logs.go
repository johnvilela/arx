package web

import (
	"context"
	"database/sql"
	"net/http"

	"arx/src/deploy"
)

// logsPage is what the page with the logs of a service shows.
type logsPage struct {
	servicePage
	End string // Why the page has no logs, or no more logs.
}

// registerLogs adds the page with the logs of the containers of a service.
// The followers end when the context stopping ends.
func registerLogs(mux *http.ServeMux, db *sql.DB, socket string, stopping context.Context) {
	// Each follower is two processes of Docker, about 64 MB together.
	// shortcut: a process for each page. Read the logs from the socket of
	// Docker when more pages must follow at the same time.
	followers := make(chan struct{}, 2)
	mux.HandleFunc("GET /services/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var page logsPage
		var err error
		if page.servicePage, err = findService(r.Context(), db, id); err != nil {
			missing(w, r, err)
			return
		}
		answer := http.NewResponseController(w)
		w = live{w, answer}
		select {
		case followers <- struct{}{}:
			defer func() { <-followers }()
		default:
			page.End = "Two pages already follow logs. Close one of them, then open this page again."
			w.WriteHeader(http.StatusTooManyRequests)
			pages.ExecuteTemplate(w, "logs-top", page)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(stopping, cancel)()
		pages.ExecuteTemplate(w, "logs-top", page)
		answer.Flush()
		empty := true
		err = deploy.Logs(ctx, socket, page.Service.RunID, &pageText{w: w, flush: func() error {
			empty = false
			return answer.Flush()
		}})
		switch {
		case ctx.Err() != nil:
			return // The visitor went away or arx stops: Docker did not fail.
		case err != nil:
			page.End = "Docker could not read the logs. Check that Docker runs."
		case empty:
			page.End = "There are no logs. The service has no containers, or they stopped without a line."
		default:
			page.End = "The containers stopped."
		}
		pages.ExecuteTemplate(w, "logs-end", page)
	})
}
