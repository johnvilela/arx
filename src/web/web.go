// Package web serves the page that manages arx.
package web

import (
	"database/sql"
	"embed"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/netip"
	"time"

	"arx/src/auth"
	"arx/src/proxy"
)

//go:embed static
var static embed.FS

var (
	loginPage = template.Must(template.ParseFS(static, "static/login.html"))
	homePage  = template.Must(template.ParseFS(static, "static/home.html"))
)

const sessionCookie = "arx_session"

// NewServer returns the HTTP server of arx, without an address. The
// dashboard is nil when arx runs without a proxy.
func NewServer(db *sql.DB, dashboard *proxy.Dashboard) *http.Server {
	sessions := auth.New(db)

	// The routes for the admin.
	private := http.NewServeMux()
	private.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		showHome(dashboard, w, r, http.StatusOK, "", "")
	})
	if dashboard != nil {
		private.HandleFunc("POST /domain", func(w http.ResponseWriter, r *http.Request) { handleDomain(dashboard, w, r) })
	}
	private.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		if err := sessions.Logout(r.Context(), token(r)); err != nil {
			internalError(w, err)
			return
		}
		setSession(w, "", -1)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})

	// The routes for everybody. All others need a session.
	mux := http.NewServeMux()
	mux.Handle("/", requireSession(sessions, private))
	mux.HandleFunc("GET /style.css", file("static/style.css"))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			log.Printf("health check: %v", err)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		loginPage.Execute(w, nil)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) { handleLogin(sessions, w, r) })

	return &http.Server{
		// CrossOriginProtection refuses the forms that other sites send (CSRF).
		Handler:           secure(http.NewCrossOriginProtection().Handler(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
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

// visitor returns the address that the limit of failed logins counts. Only
// the proxy, on this server, can name another address. One IPv6 user has at
// least a /64 network, so it counts as one address.
func visitor(r *http.Request) string {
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

func handleLogin(sessions *auth.Auth, w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}

	page := struct{ Email, Problem string }{Email: r.PostForm.Get("email")}
	token, err := sessions.Login(r.Context(), visitor(r), page.Email, r.PostForm.Get("password"))
	switch {
	case err == nil:
		setSession(w, token, int(auth.SessionTime.Seconds()))
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	case errors.Is(err, auth.ErrWrong):
		w.WriteHeader(http.StatusUnauthorized)
		page.Problem = "The email or the password is wrong."
	case errors.Is(err, auth.ErrTooMany):
		w.WriteHeader(http.StatusTooManyRequests)
		page.Problem = "Too many attempts. Try again in 15 minutes."
	default:
		internalError(w, err)
		return
	}
	loginPage.Execute(w, page)
}

func requireSession(sessions *auth.Auth, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func file(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, static, name) }
}

// internalError keeps the details in the log.
func internalError(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// secure adds the security headers to every response.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
