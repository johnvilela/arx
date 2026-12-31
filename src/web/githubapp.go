package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/github"
	"arx/src/proxy"
)

// gitHub is the address of the pages of GitHub. A test has its own.
var gitHub = "https://github.com"

// connectionTime is how long the admin has to confirm the App on GitHub. The
// tests make it short.
var connectionTime = time.Hour

// connection is the one connection to GitHub that the admin started and that
// GitHub did not end. A visit of the page starts a new one.
type connection struct {
	mu      sync.Mutex
	state   string   // What GitHub sends back with the code. Empty: no connection.
	session [32]byte // The digest of the session that started it.
	org     string   // The organization that owns the App, or empty for a user.
	started time.Time
}

// start returns a new state for the session.
func (c *connection) start(session, org string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state, c.session, c.org, c.started = rand.Text(), sha256.Sum256([]byte(session)), org, time.Now()
	return c.state
}

// end tells if state is the one of the connection that this session started,
// and returns its organization. It is true one time: another site can send
// the browser of the admin here with the code of another App, but it does
// not know the state.
func (c *connection) end(session, state string) (org string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest := sha256.Sum256([]byte(session))
	same := subtle.ConstantTimeCompare([]byte(state), []byte(c.state)) & subtle.ConstantTimeCompare(digest[:], c.session[:])
	if c.state == "" || same != 1 || time.Since(c.started) >= connectionTime {
		return "", false
	}
	c.state = ""
	return c.org, true
}

// The code and the state go into an address: they have only these letters.
var (
	manifestCode    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
	connectionState = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

// The name of an organization becomes a part of an address of GitHub.
var organization = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)

// gitHubPage is what the page of the connection shows.
type gitHubPage struct {
	Action, Manifest string // The form that goes to GitHub.
	// The input, the organization that owns the App, the problem of the input.
	Org, Owner, Problem string
	Trouble             string // Why the connection did not end.
	Delete              string // The address of an App that arx does not use.
	App                 string // The name of the App that arx is connected to.
}

// connectedApp returns a page with the name of the App that arx is connected
// to, when there is one.
func connectedApp(ctx context.Context, db *sql.DB) (page gitHubPage, err error) {
	err = db.QueryRowContext(ctx, "SELECT coalesce((SELECT value FROM settings WHERE name = 'github-slug'), '')").Scan(&page.App)
	return page, err
}

// appSettings returns the address of the settings of an App on GitHub. An
// organization has them at another place.
func appSettings(owner, slug, org string) string {
	if org != "" {
		return gitHub + "/organizations/" + owner + "/settings/apps/" + slug
	}
	return gitHub + "/settings/apps/" + slug
}

// forgetApp removes all that arx keeps of the App.
func forgetApp(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "DELETE FROM settings WHERE name LIKE 'github-%'")
	return errors.Join(err, catalog.SetSecret(ctx, db, "github-key", ""), catalog.SetSecret(ctx, db, "github-hook", ""))
}

// setHookURL tells GitHub to send the pushes to host, and keeps the address.
func setHookURL(ctx context.Context, db *sql.DB, app int64, key, host string) error {
	address := "https://" + host + "/hooks/github"
	err := github.SetHookURL(ctx, app, key, address)
	if err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO settings (name, value) VALUES ('github-hook-url', ?)
			ON CONFLICT (name) DO UPDATE SET value = excluded.value`, address)
	}
	return err
}

// publicHosts returns the names of arx that have HTTPS, from its settings:
// the IP address first, because it does not change with the domain.
func publicHosts(ctx context.Context, dashboard *proxy.Dashboard) (hosts []string, err error) {
	if dashboard == nil {
		return nil, nil
	}
	domain, err := dashboard.Domain(ctx)
	for _, host := range []string{dashboard.IP, domain} {
		if host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts, err
}

// registerGitHub adds the pages that connect arx to a GitHub App.
func registerGitHub(private, public *http.ServeMux, db *sql.DB, dashboard *proxy.Dashboard) {
	pending := new(connection)
	// GitHub sends the browser back here from another site, so the browser
	// does not send the session cookie. This page is public: it keeps nothing
	// and asks nothing. It sends the browser on from arx itself: the cookie
	// comes with that request.
	public.HandleFunc("GET /github/callback", func(w http.ResponseWriter, r *http.Request) {
		code, state := r.FormValue("code"), r.FormValue("state")
		if !manifestCode.MatchString(code) || !connectionState.MatchString(state) {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		pages.ExecuteTemplate(w, "github-back.html", struct{ Code, State string }{code, state})
	})
	private.HandleFunc("GET /github/connect", func(w http.ResponseWriter, r *http.Request) {
		code := r.FormValue("code")
		if !manifestCode.MatchString(code) {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		org, ok := pending.end(token(r), r.FormValue("state"))
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			pages.ExecuteTemplate(w, "github.html", gitHubPage{Trouble: "This connection did not start in this session of your browser, or it is older than one hour."})
			return
		}
		page, err := connectedApp(r.Context(), db)
		if err != nil {
			internalError(w, err)
			return
		}
		if page.App != "" {
			// A second App would take the place of the first one.
			w.WriteHeader(http.StatusConflict)
			pages.ExecuteTemplate(w, "github.html", page)
			return
		}
		app, err := github.Convert(r.Context(), code)
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, github.ErrRefused):
			status, page.Trouble = http.StatusUnprocessableEntity, "GitHub no longer accepts this code."
		case err != nil:
			log.Print(err) // A fixed text, without the code and the key: see github.Convert.
			page.Trouble = "GitHub did not answer as arx expects. When GitHub has a new App, delete it there: arx does not use it."
		case app.HookSecret == "":
			// arx could not tell a push of GitHub from a false one.
			page.Trouble = "GitHub made the App without a webhook secret. Delete it on GitHub: arx does not use it."
			page.Delete = appSettings(app.Owner, app.Slug, org)
		}
		if page.Trouble != "" {
			w.WriteHeader(status)
			pages.ExecuteTemplate(w, "github.html", page)
			return
		}
		// A closed browser must not stop the change in the middle.
		ctx := context.WithoutCancel(r.Context())
		err = catalog.SetSecret(ctx, db, "github-key", app.Key)
		if err == nil {
			err = catalog.SetSecret(ctx, db, "github-hook", app.HookSecret)
		}
		if err == nil {
			_, err = db.ExecContext(ctx, "INSERT INTO settings (name, value) VALUES ('github-app', ?), ('github-slug', ?), ('github-owner', ?), ('github-org', ?)",
				strconv.FormatInt(app.ID, 10), app.Slug, app.Owner, org)
		}
		if err != nil {
			// The App is of no use when arx keeps only a part of it.
			internalError(w, errors.Join(err, forgetApp(ctx, db)))
			return
		}
		// GitHub has the address of the manifest. arx sends it again: this also
		// asks for the JSON form of the events, the one that arx reads.
		if hosts, _ := publicHosts(ctx, dashboard); len(hosts) > 0 {
			if err := setHookURL(ctx, db, app.ID, app.Key, hosts[0]); err != nil {
				log.Print(err) // A fixed text: see github.SetHookURL.
			}
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	private.HandleFunc("GET /github", func(w http.ResponseWriter, r *http.Request) {
		page, err := connectedApp(r.Context(), db)
		var hosts []string
		if err == nil && page.App == "" {
			hosts, err = publicHosts(r.Context(), dashboard)
		}
		if err != nil {
			internalError(w, err)
			return
		}
		page.Org = r.FormValue("org")
		status, place := http.StatusOK, "/settings/apps/new"
		if organization.MatchString(page.Org) {
			page.Owner, place = page.Org, "/organizations/"+page.Org+place
		} else if page.Org != "" {
			status, page.Problem = http.StatusUnprocessableEntity, "This is not the name of an organization of GitHub."
		}
		// GitHub must reach arx with HTTPS, at an address of the settings: a
		// request cannot choose where GitHub sends the key of the App.
		if len(hosts) > 0 {
			// GitHub sends each push to the first address. It sends the browser
			// back to the address that the admin uses now, when it is one of
			// arx: the session is there.
			back := hosts[0]
			if slices.Contains(hosts, r.Host) {
				back = r.Host
			}
			// These types always have a JSON form.
			manifest, _ := json.Marshal(map[string]any{
				"name": strings.TrimRight(fmt.Sprintf("%.34s", "arx-"+hosts[0]), ".-"), "url": "https://" + hosts[0], "redirect_url": "https://" + back + "/github/callback", "public": false,
				// The App reads the code and hears each push: nothing more.
				"default_permissions": map[string]string{"contents": "read", "metadata": "read"},
				"default_events":      []string{"push"},
				"hook_attributes":     map[string]any{"url": "https://" + hosts[0] + "/hooks/github", "active": true},
			})
			page.Action, page.Manifest = gitHub+place+"?state="+pending.start(token(r), page.Owner), string(manifest)
			// Only the page with this form sends something to GitHub.
			policy := w.Header().Get("Content-Security-Policy")
			w.Header().Set("Content-Security-Policy", strings.Replace(policy, "form-action 'self'", "form-action 'self' "+gitHub, 1))
		}
		w.WriteHeader(status)
		pages.ExecuteTemplate(w, "github.html", page)
	})
}
