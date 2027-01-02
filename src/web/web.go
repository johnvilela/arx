// Package web serves the page that manages arx.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"arx/src/auth"
	"arx/src/catalog"
	"arx/src/docker"
	"arx/src/proxy"
	"arx/src/runner"
)

//go:embed static
var static embed.FS

var (
	pages = template.Must(template.New("").Funcs(template.FuncMap{
		"newService": func(id int64) catalog.Service { return catalog.Service{ProjectID: id, Memory: defaultMemory} },
		"version":    func() string { return version },
		// The port of the server in a mapping such as 8081:80.
		"hostPort": func(ports string) string { port, _, _ := strings.Cut(ports, ":"); return port },
		// A cancel works for a job that waits and for a deployment that
		// runs. Docker ends a start, a stop or a restart that already runs.
		"cancelable": func(job runner.Job) bool {
			return job.State == "Queued" || job.State == "Running" && job.Action == "deploy"
		},
	}).ParseFS(static, "static/*.html"))
	loginPage = pages.Lookup("login.html")
	homePage  = pages.Lookup("home.html")
)

// The public files, without the font: its content never changes.
var assets = []string{"style.css", "app.js", "logo.svg", "icon.svg"}

// The types of the public files. Without them, Go reads the MIME files of the
// server at the first file and keeps them in memory: 576 kB on a desktop.
var types = map[string]string{
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".svg": "image/svg+xml", ".woff2": "font/woff2",
}

// version changes when one of the assets changes. It is in their links, so
// browsers can keep them forever.
var version = func() string {
	hash := sha256.New()
	for _, name := range assets {
		content, _ := static.ReadFile("static/" + name)
		hash.Write(content)
	}
	return hex.EncodeToString(hash.Sum(nil)[:6])
}()

// A service on a sibling name, such as app.example.com next to
// arx.example.com, can set a cookie for example.com. A browser takes a cookie
// with this prefix only from the server itself, with Secure, Path=/ and no
// domain: see setSession.
const sessionCookie = "__Host-arx_session"

// Server is the HTTP server of arx, with its journal.
type Server struct {
	*http.Server
	record *journal
}

// Shutdown stops the server, then writes the counts of the journal that
// wait. The process ends after Shutdown: what another goroutine writes can
// come too late, on a server with one CPU always.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.Server.Shutdown(ctx)
	s.record.end()
	return err
}

// NewServer returns the HTTP server of arx, without an address. The
// dashboard is nil when arx runs without a proxy. The socket is the one of
// Docker Engine. The jobs run the changes that the admin asks for.
func NewServer(db *sql.DB, dashboard *proxy.Dashboard, socket string, jobs *runner.Runner) *Server {
	record := new(journal)
	sessions := auth.New(db)
	sessions.Note = record.print

	// The routes for the admin.
	private := http.NewServeMux()
	monitor := &docker.Monitor{Socket: socket}
	registerProjects(private, db, jobs, monitor, record)
	registerJobs(private, db, jobs, monitor)
	registerHooks(private, db, record)
	// The pages that follow logs end when the server stops.
	stopping, stop := context.WithCancel(context.Background())
	registerLogs(private, db, socket, stopping)
	private.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		showHome(db, dashboard, socket, w, r, http.StatusOK, homeData{})
	})
	if dashboard != nil {
		private.HandleFunc("POST /domain", func(w http.ResponseWriter, r *http.Request) { handleDomain(db, dashboard, socket, record, w, r) })
	}
	private.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		if err := sessions.Logout(r.Context(), token(r)); err != nil {
			internalError(w, err)
			return
		}
		record.print("logout from %s", visitor(r))
		setSession(w, "", -1)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})

	// The routes for everybody. All others need a session.
	mux := http.NewServeMux()
	mux.Handle("/", requireSession(sessions, private))
	registerGitHub(private, mux, db, dashboard, socket, record)
	for _, name := range assets {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			serveFile(w, r, name, r.FormValue("v") == version)
		})
	}
	mux.HandleFunc("GET /vt323.woff2", func(w http.ResponseWriter, r *http.Request) { serveFile(w, r, "vt323.woff2", true) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			if !gone(err) {
				log.Printf("health check: %v", err)
			}
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		showLogin(sessions, w, r, http.StatusOK, "")
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) { handleLogin(sessions, record, w, r) })
	hooks := newHooks(db, jobs, record)
	mux.HandleFunc("POST /hooks/{id}", hooks.limit(hooks.service))
	mux.HandleFunc("POST /hooks/github", hooks.limit(hooks.app))

	server := &http.Server{
		// CrossOriginProtection refuses the forms that other sites send (CSRF).
		Handler: secure(http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peer, _ := netip.ParseAddrPort(r.RemoteAddr)
			keys := r.Header.Values("X-Arx-Proxy")
			r.Header.Del("X-Arx-Proxy")
			if dashboard == nil || !peer.Addr().IsLoopback() || len(keys) != 1 || subtle.ConstantTimeCompare([]byte(keys[0]), []byte(dashboard.Secret)) != 1 {
				r.Header.Del("X-Forwarded-Proto")
				r.Header.Del("X-Real-Ip")
			}
			// The proxy puts its key in every request, and its visitors cannot
			// take it out. So a request to the loopback address without any
			// key comes from this server itself: the SSH tunnel.
			if peer.Addr().IsLoopback() && len(keys) == 0 {
				r = r.WithContext(context.WithValue(r.Context(), tunnel{}, true))
			}
			mux.ServeHTTP(w, r)
		}))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	server.RegisterOnShutdown(stop)
	return &Server{server, record}
}

// parseForm reads a small form. When it returns false, the visitor already
// has the answer.
func parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	err := r.ParseForm()
	if err != nil {
		status := http.StatusBadRequest
		if _, big := errors.AsType[*http.MaxBytesError](err); big {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, http.StatusText(status), status)
	}
	return err == nil
}

// tunnel marks a request that came to the loopback address without the
// proxy: see NewServer.
type tunnel struct{}

// visitor returns the address that the limits of the logins count, and that
// the journal has. Only the proxy, on this server, can name another address.
// One IPv6 user has at least a /64 network, so it counts as one address. The
// SSH tunnel has a name that is no address: no header gives it to a visitor
// of the proxy.
func visitor(r *http.Request) string {
	if r.Context().Value(tunnel{}) != nil {
		return auth.Local
	}
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	ip := peer.Addr().Unmap()
	if real, err := netip.ParseAddr(r.Header.Get("X-Real-Ip")); err == nil && ip.IsLoopback() {
		ip = real.Unmap()
	}
	if ip.Is4() {
		return ip.String()
	}
	network, _ := ip.Prefix(64)
	return network.String()
}

func handleLogin(sessions *auth.Auth, record *journal, w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}

	form := r.PostForm.Get
	token, err := sessions.Login(r.Context(), visitor(r), form("email"), form("password"), form("code"))
	switch {
	case err == nil:
		setSession(w, token, int(auth.SessionTime.Seconds()))
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case errors.Is(err, auth.ErrWrong):
		showLogin(sessions, w, r, http.StatusUnauthorized, "The email or the password is wrong.")
	case errors.Is(err, auth.ErrTooMany):
		record.count("refused logins from blocked addresses")
		showLogin(sessions, w, r, http.StatusTooManyRequests, "Too many attempts. Try again in 15 minutes.")
	case errors.Is(err, auth.ErrClosed):
		// Only the admin gets this answer: the password and the code were
		// correct.
		showLogin(sessions, w, r, http.StatusForbidden, "Too many wrong codes in 24 hours: arx accepts no code now. If they were not yours, somebody knows your password. Set a new password on the server: it opens the login at once.")
	case errors.Is(err, auth.ErrBusy):
		// Not 429: the limit is the one of the server, for all addresses.
		record.count("refused logins, too many at the same time")
		w.Header().Set("Retry-After", "60")
		showLogin(sessions, w, r, http.StatusServiceUnavailable, "Too many logins at the moment. Try again in a minute.")
	default:
		internalError(w, err)
	}
}

// showLogin sends the login page. Its form asks for a code only when the
// second factor is on.
func showLogin(sessions *auth.Auth, w http.ResponseWriter, r *http.Request, status int, problem string) {
	code, err := sessions.HasSecondFactor(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	// One text for a wrong password and for a wrong code: a stranger must not
	// learn which one was wrong.
	if code && status == http.StatusUnauthorized {
		problem = "The email, the password or the code is wrong."
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	loginPage.Execute(w, struct {
		Email, Problem string
		Code           bool
	}{r.PostForm.Get("email"), problem, code})
}

// stranger tells that a request for a page of the admin gets no answer, with
// or without a session. A service on a sibling name, such as app.example.com
// next to arx.example.com, is the same site for a browser: its pages send
// the session cookie with what they ask, also with SameSite=Strict. They
// read no answer, but each answer is work for arx and for Docker. From
// another origin, arx answers only a person who opens a page in a tab: a
// link, or the way back from GitHub. A request without these headers comes
// from no browser, or from an old one.
func stranger(r *http.Request) bool {
	header := r.Header.Get
	site, origin := header("Sec-Fetch-Site"), header("Origin")
	// Chromium sends a WebSocket without Sec-Fetch-Site, but with Origin.
	from, err := url.Parse(origin)
	own := site == "same-origin" || site == "none" || site == "" && (origin == "" || err == nil && from.Host == r.Host)
	tab := header("Sec-Fetch-Mode") == "navigate" && header("Sec-Fetch-Dest") == "document"
	// Nobody asked for a prefetch, and Chromium says "none" for its site,
	// also when a page of a sibling name makes it.
	return header("Sec-Purpose") != "" || !own && !tab
}

func requireSession(sessions *auth.Auth, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Before the session: the answer does not tell if the admin has one.
		if stranger(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		valid, err := sessions.Valid(r.Context(), token(r))
		if err != nil {
			internalError(w, err)
			return
		}
		if !valid {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// token returns the token of the session cookie, or an empty text.
func token(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// setSession saves the token in the browser. Browsers send a Secure cookie
// over HTTPS and to localhost, and never over plain HTTP to another server.
func setSession(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// serveFile sends a public file. Browsers can keep it only when its link
// changes with its content.
func serveFile(w http.ResponseWriter, r *http.Request, name string, keep bool) {
	if keep {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	w.Header().Set("Content-Type", types[path.Ext(name)])
	http.ServeFileFS(w, r, static, "static/"+name)
}

// gone tells that the visitor went away before the answer. This is no
// problem of arx: without a session, anybody could fill the log this way.
func gone(err error) bool { return errors.Is(err, context.Canceled) }

// internalError keeps the details in the log.
func internalError(w http.ResponseWriter, err error) {
	if !gone(err) {
		log.Print(err)
	}
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// secure adds the security headers to every response.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		// A page of another origin that opens arx in a window cannot steer
		// that window later, and it cannot use a file or a page of arx.
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
