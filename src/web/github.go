package web

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strings"

	"arx/src/catalog"
	"arx/src/github"
	"arx/src/proxy"
)

// githubLogin returns an empty text when arx has no token of GitHub. The
// token is the secret "github": the pages never read it.
func githubLogin(ctx context.Context, db *sql.DB) (login string, err error) {
	err = db.QueryRowContext(ctx, "SELECT coalesce((SELECT value FROM settings WHERE name = 'github'), '')").Scan(&login)
	return login, err
}

// handleGitHub keeps a token that GitHub accepts. An empty token removes it.
func handleGitHub(db *sql.DB, dashboard *proxy.Dashboard, socket string, w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	token, login := strings.TrimSpace(r.PostForm.Get("token")), ""
	if token != "" {
		var err error
		if login, err = github.User(r.Context(), token); err != nil {
			problem := "GitHub refused the token. Copy it again, and check that it is not expired."
			if !errors.Is(err, github.ErrRefused) {
				log.Print(err) // Never the token: see github.User.
				problem = "GitHub did not answer. Try again in a minute."
			}
			showHome(db, dashboard, socket, w, r, http.StatusUnprocessableEntity, homeData{TokenProblem: problem})
			return
		}
	}
	// A closed browser must not stop the change in the middle.
	ctx := context.WithoutCancel(r.Context())
	err := catalog.SetSecret(ctx, db, "github", token)
	if err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO settings (name, value) VALUES ('github', ?)
			ON CONFLICT (name) DO UPDATE SET value = excluded.value`, login)
		if err != nil {
			// The page cannot remove a token that it does not show.
			err = errors.Join(err, catalog.SetSecret(ctx, db, "github", ""))
		}
	}
	if err != nil {
		internalError(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
