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
	"arx/src/storage"
)

// gitHub is the address of the pages of GitHub. A test has its own.
var gitHub = "https://github.com"

// connectionTime is how long the admin has to confirm the App on GitHub. The
// tests make it short.
var connectionTime = time.Hour

// connection is the one connection to GitHub that the admin started and that
// GitHub did not end.
type connection struct {
	mu      sync.Mutex
	state   string   // What GitHub sends back with the code. Empty: no connection.
	session [32]byte // The digest of the session that started it.
	org     string   // The organization that owns the App, or empty for a user.
	started time.Time
	turn    int // The number of the connection: a new state has a new one.
	// The digest of the only code that a state that waits again takes. Nil
	// before the first use: arx does not know the code that GitHub makes.
	code []byte
}

// start returns the state for the session. The one that waits stays when the
// same session opens the page again for the same owner, for example in a
// second tab after the click that makes the App on GitHub. Its hour is from
// its first start. A state that waits again does not stay: it takes only the
// code that it had, and the admin who starts again makes a new App.
func (c *connection) start(session, org string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest := sha256.Sum256([]byte(session))
	if c.state == "" || c.code != nil || subtle.ConstantTimeCompare(digest[:], c.session[:]) != 1 || org != c.org || time.Since(c.started) >= connectionTime {
		c.state, c.session, c.org, c.started, c.code = rand.Text(), digest, org, time.Now(), nil
		c.turn++
	}
	return c.state
}

// end tells if state is the one of the connection that this session started,
// and returns its organization and its number. It is true one time: another
// site can send the browser of the admin here with the code of another App,
// but it does not know the state. A state that waits again is in the history
// of the browser: it takes only the code that it had.
func (c *connection) end(session, state, code string) (org string, turn int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest, proof := sha256.Sum256([]byte(session)), sha256.Sum256([]byte(code))
	same := subtle.ConstantTimeCompare([]byte(state), []byte(c.state)) & subtle.ConstantTimeCompare(digest[:], c.session[:])
	if c.code != nil {
		same &= subtle.ConstantTimeCompare(proof[:], c.code)
	}
	if c.state == "" || same != 1 || time.Since(c.started) >= connectionTime {
		return "", 0, false
	}
	c.state, c.code = "", nil
	return c.org, c.turn, true
}

// again makes the state that ended the connection with this number wait
// again, for the same session, the same code and in the same hour: GitHub
// gave no answer, and it keeps the App for the code. A newer connection
// stays.
func (c *connection) again(state, code string, turn int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.turn == turn {
		proof := sha256.Sum256([]byte(code))
		c.state, c.code = state, proof[:]
	}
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
	Again               bool   // The same page can end it: the connection waits again.
	Delete              string // The address of an App that arx does not use.
	App                 string // The name of the App that arx is connected to.
	Gone                string // The name of the App that arx was connected to.
	Open                string // Where this page works, when the admin uses another address.
}

// gitHubApp is what arx keeps of its App, without the secrets.
type gitHubApp struct {
	ID          int64
	Slug, Owner string
	Org         string // The organization that the admin chose as the owner, or empty.
	Hook        string // The address that GitHub has for the pushes. Empty: GitHub did not confirm it.
}

// readApp returns nil when arx is not connected to an App.
func readApp(ctx context.Context, db *sql.DB) (*gitHubApp, error) {
	var app gitHubApp
	err := db.QueryRowContext(ctx, `SELECT coalesce(max(CAST(value AS INTEGER)) FILTER (WHERE name = 'github-app'), 0),
		coalesce(max(value) FILTER (WHERE name = 'github-slug'), ''), coalesce(max(value) FILTER (WHERE name = 'github-owner'), ''),
		coalesce(max(value) FILTER (WHERE name = 'github-org'), ''), coalesce(max(value) FILTER (WHERE name = 'github-hook-url'), '')
		FROM settings`).Scan(&app.ID, &app.Slug, &app.Owner, &app.Org, &app.Hook)
	if err != nil || app.ID == 0 {
		return nil, err
	}
	return &app, nil
}

// hookAddress returns where GitHub sends the pushes when arx is at host.
func hookAddress(host string) string { return "https://" + host + "/hooks/github" }

// appSettings returns the address of the settings of an App on GitHub. An
// organization has them at another place.
func appSettings(owner, slug, org string) string {
	if org != "" {
		return gitHub + "/organizations/" + owner + "/settings/apps/" + slug
	}
	return gitHub + "/settings/apps/" + slug
}

// forgetApp removes all that arx keeps of the App. The secrets go first:
// without them, arx refuses the pushes and gets no token.
func forgetApp(ctx context.Context, db *sql.DB) error {
	err := errors.Join(catalog.SetSecret(ctx, db, "github-hook", ""), catalog.SetSecret(ctx, db, "github-key", ""))
	if err == nil {
		_, err = db.ExecContext(ctx, "DELETE FROM settings WHERE name LIKE 'github-%'")
	}
	// The old pages of the WAL file still have the sealed secrets. Also after
	// a failure: a part of them can be gone.
	storage.EmptyWAL(ctx, db)
	return err
}

// keepHookURL keeps the address that GitHub has for the pushes.
func keepHookURL(ctx context.Context, db *sql.DB, address string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO settings (name, value) VALUES ('github-hook-url', ?)
		ON CONFLICT (name) DO UPDATE SET value = excluded.value`, address)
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
func registerGitHub(private, public *http.ServeMux, db *sql.DB, dashboard *proxy.Dashboard, socket string, record *journal) {
	pending := new(connection)
	// One connection at a time takes its App, from the check for an App to
	// the end of the storage: two at the same time each keep a part of their
	// App, and arx then forgets both. It is a channel and not a mutex: a
	// request that waits can end. One arx has the database: see storage.Lock.
	taking := make(chan struct{}, 1)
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
		state := r.FormValue("state")
		org, turn, ok := pending.end(token(r), state, code)
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			pages.ExecuteTemplate(w, "github.html", gitHubPage{Trouble: "arx did not start this connection in this session of your browser, or it is older than one hour."})
			return
		}
		select {
		case taking <- struct{}{}:
		default:
			// Another connection asks GitHub, for 10 seconds at most. This one
			// ends when its browser leaves, and its state waits again.
			select {
			case taking <- struct{}{}:
			case <-r.Context().Done():
				pending.again(state, code, turn)
				return
			}
		}
		defer func() { <-taking }()
		// The admin can close the browser now: GitHub made the App, and it
		// gives the key one time.
		ctx := context.WithoutCancel(r.Context())
		old, err := readApp(ctx, db)
		if err != nil {
			internalError(w, err)
			return
		}
		if old != nil {
			// A page that opened while arx waited for GitHub has a state that
			// is still good. The key of a second App would take the place of
			// the first one, and arx would then keep none of the two.
			w.WriteHeader(http.StatusConflict)
			pages.ExecuteTemplate(w, "github.html", gitHubPage{App: old.Slug})
			return
		}
		app, err := github.Convert(ctx, code)
		page, status := gitHubPage{}, http.StatusBadGateway
		switch {
		case errors.Is(err, github.ErrRefused):
			status, page.Trouble = http.StatusUnprocessableEntity, "GitHub no longer accepts this code."
		case err != nil:
			log.Printf("connect the GitHub App: %v", err) // A fixed text, without the code and the key: see github.Convert.
			page.Trouble, page.Again = "GitHub did not answer as arx expects.", true
			pending.again(state, code, turn)
		case app.HookSecret == "":
			// arx could not tell a push of GitHub from a false one.
			page.Trouble = "GitHub made the App without a webhook secret. Delete the App on GitHub: arx does not use it."
			page.Delete = appSettings(app.Owner, app.Slug, org)
		}
		if page.Trouble != "" {
			w.WriteHeader(status)
			pages.ExecuteTemplate(w, "github.html", page)
			return
		}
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
		// The names are from GitHub. The journal never has the code, the key
		// or the secret.
		record.print("%s connected the GitHub App %q of %q", visitor(r), app.Slug, app.Owner)
		// GitHub has the address of the manifest. arx sends it again: this also
		// asks for the JSON form of the events, the one that arx reads. When it
		// fails, the home page tells it.
		if hosts, _ := publicHosts(ctx, dashboard); len(hosts) > 0 {
			address := hookAddress(hosts[0])
			err := github.SetHookURL(ctx, app.ID, app.Key, address)
			if err == nil {
				err = keepHookURL(ctx, db, address)
			}
			if err != nil {
				log.Print(err) // A fixed text of GitHub, or of the database.
			}
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	private.HandleFunc("POST /github/hook", func(w http.ResponseWriter, r *http.Request) {
		app, err := readApp(r.Context(), db)
		var hosts []string
		var key string
		if err == nil && app != nil {
			hosts, err = publicHosts(r.Context(), dashboard)
		}
		if err == nil && len(hosts) > 0 {
			key, err = catalog.Secret(r.Context(), db, "github-key")
		}
		if err != nil {
			internalError(w, err)
			return
		}
		if app == nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if len(hosts) == 0 {
			showHome(db, dashboard, socket, w, r, http.StatusUnprocessableEntity, homeData{HookProblem: "arx has no public HTTPS address. Add a domain first."})
			return
		}
		address := hookAddress(hosts[0])
		if err := github.SetHookURL(r.Context(), app.ID, key, address); err != nil {
			problem := "GitHub refused the key of the App. When the App is not on GitHub now, disconnect it here."
			if !errors.Is(err, github.ErrRefused) {
				log.Print(err) // A fixed text, without the key: see github.SetHookURL.
				problem = "GitHub did not answer as arx expects. Try again in a minute."
			}
			showHome(db, dashboard, socket, w, r, http.StatusBadGateway, homeData{HookProblem: problem})
			return
		}
		// GitHub has the address now: a closed browser must not lose it.
		if err := keepHookURL(context.WithoutCancel(r.Context()), db, address); err != nil {
			internalError(w, err)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	private.HandleFunc("POST /github/disconnect", func(w http.ResponseWriter, r *http.Request) {
		// A closed browser must not stop the change in the middle.
		ctx := context.WithoutCancel(r.Context())
		app, err := readApp(ctx, db)
		if err == nil {
			// Also when arx has only a part of an App.
			err = forgetApp(ctx, db)
		}
		if err != nil {
			internalError(w, err)
			return
		}
		if app == nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		record.print("%s disconnected the GitHub App %q", visitor(r), app.Slug)
		pages.ExecuteTemplate(w, "github.html", gitHubPage{Gone: app.Slug, Delete: appSettings(app.Owner, app.Slug, app.Org)})
	})
	private.HandleFunc("GET /github", func(w http.ResponseWriter, r *http.Request) {
		app, err := readApp(r.Context(), db)
		var hosts []string
		if err == nil && app == nil {
			hosts, err = publicHosts(r.Context(), dashboard)
		}
		if err != nil {
			internalError(w, err)
			return
		}
		page := gitHubPage{Org: r.FormValue("org")}
		if app != nil {
			page.App = app.Slug
		}
		status, place := http.StatusOK, "/settings/apps/new"
		if organization.MatchString(page.Org) {
			page.Owner, place = page.Org, "/organizations/"+page.Org+place
		} else if page.Org != "" {
			status, page.Problem = http.StatusUnprocessableEntity, "This is not the name of an organization of GitHub."
		}
		// GitHub must reach arx with HTTPS, at an address of the settings: a
		// request cannot choose where GitHub sends the key of the App. GitHub
		// sends each push to the first address. It sends the browser back to
		// the address that the admin uses now: the session is only there.
		if len(hosts) > 0 && !slices.Contains(hosts, r.Host) {
			page.Open = "https://" + hosts[0] + "/github"
		} else if len(hosts) > 0 {
			// These types always have a JSON form.
			manifest, _ := json.Marshal(map[string]any{
				"name": strings.TrimRight(fmt.Sprintf("%.34s", "arx-"+hosts[0]), ".-"), "url": "https://" + hosts[0], "redirect_url": "https://" + r.Host + "/github/callback", "public": false,
				// The App reads the code and hears each push: nothing more.
				"default_permissions": map[string]string{"contents": "read", "metadata": "read"},
				"default_events":      []string{"push"},
				"hook_attributes":     map[string]any{"url": hookAddress(hosts[0]), "active": true},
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
