package web

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/auth"
	"arx/src/proxy"
	"arx/src/runner"
	"arx/src/storage"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

const (
	email    = "admin@example.com"
	password = "garden river lantern"
)

func send(db *sql.DB, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	NewServer(db, nil, "missing.sock", runner.New(db, "missing.sock", "missing")).Handler.ServeHTTP(rec, req)
	return rec
}

func request(db *sql.DB, method, path string) *httptest.ResponseRecorder {
	return send(db, httptest.NewRequest(method, path, nil))
}

func loginRequest(email, password string) *http.Request {
	form := url.Values{"email": {email}, "password": {password}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// login creates the admin and returns the cookie of a new session.
func login(t *testing.T, db *sql.DB) *http.Cookie {
	t.Helper()
	if err := auth.New(db).SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}
	rec := send(db, loginRequest(email, password))
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || len(cookies) != 1 {
		t.Fatalf("login = %d, %v, want a redirect to / with one cookie", rec.Code, rec.Header())
	}
	return cookies[0]
}

func TestRoutes(t *testing.T) {
	db := openDB(t)
	cookie := login(t, db)
	for _, tc := range []struct {
		method, path string
		status       int
		contentType  string
		body         string
	}{
		{"GET", "/", 200, "text/html", "Docker Engine"},
		{"GET", "/login", 200, "text/html", "Log in"},
		{"GET", "/style.css", 200, "text/css", "body"},
		{"GET", "/app.js", 200, "text/javascript", "refresh"},
		{"GET", "/logo.svg", 200, "image/svg+xml", "<svg"},
		{"GET", "/icon.svg", 200, "image/svg+xml", "<svg"},
		{"GET", "/vt323.woff2", 200, "font/woff2", "wOF2"},
		{"GET", "/healthz", 200, "text/plain", "ok"},
		{"GET", "/missing", 404, "text/plain", ""},
		{"POST", "/", 405, "text/plain", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.AddCookie(cookie)
			rec := send(db, req)
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.contentType) {
				t.Errorf("content type = %q, want %q", got, tc.contentType)
			}
			if !strings.Contains(rec.Body.String(), tc.body) {
				t.Errorf("body does not contain %q", tc.body)
			}
		})
	}
}

// The MIME files of a server can give another type to a file: the browser
// then refuses the style or the script. Go also keeps these files in memory.
func TestPublicFilesDoNotUseTheMIMETypesOfTheServer(t *testing.T) {
	db := openDB(t)
	want := map[string]string{
		".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
		".svg": "image/svg+xml", ".woff2": "font/woff2",
	}
	for _, name := range append(assets, "vt323.woff2") {
		ext := filepath.Ext(name)
		// Like a server with a wrong line in /etc/mime.types.
		mime.AddExtensionType(ext, "text/plain")
		t.Cleanup(func() { mime.AddExtensionType(ext, want[ext]) })
		// A new kind of file needs its type here and in the server.
		if got := request(db, "GET", "/"+name).Header().Get("Content-Type"); got == "" || got != want[ext] {
			t.Errorf("content type of %s = %q, want %q", name, got, want[ext])
		}
	}
}

func TestEveryPageNeedsASessionUnlessItIsPublic(t *testing.T) {
	db := openDB(t)
	for _, path := range []string{"/login", "/style.css", "/app.js", "/logo.svg", "/icon.svg", "/vt323.woff2", "/healthz"} {
		if rec := request(db, "GET", path); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
	// The webhooks have no session on purpose: the secret of a service or the
	// signature of the GitHub App opens them.
	for _, path := range []string{"/hooks/1", "/hooks/github"} {
		if rec := request(db, "POST", path); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404 for a webhook that is not there", path, rec.Code)
		}
	}
	// GitHub sends the browser back to /github/callback from another site,
	// without the session cookie: this page only sends the browser on.
	if rec := request(db, "GET", "/github/callback?code=x&state="+strings.Repeat("A", 26)); rec.Code != http.StatusOK {
		t.Errorf("GET /github/callback = %d, want 200", rec.Code)
	}
	for _, target := range []string{"GET /", "POST /", "POST /logout", "GET /missing", "DELETE /login", "GET /login/x", "POST /domain",
		"GET /github", "GET /github/connect", "GET /github/connect?code=x&state=y", "POST /github/callback", "GET /github/callback/x", "GET /github/callback/",
		"POST /github/hook", "POST /github/disconnect",
		"GET /hooks/1", "POST /hooks", "POST /hooks/", "POST /hooks/1/x", "GET /hooks/github", "POST /hooks/github/", "POST /hooks/github/x"} {
		method, path, _ := strings.Cut(target, " ")
		for _, cookie := range []string{"", sessionCookie + "=", sessionCookie + "=x"} {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Cookie", cookie)
			rec := send(db, req)
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
				t.Errorf("%s with cookie %q = %d, want a redirect to /login", target, cookie, rec.Code)
			}
		}
	}
}

func TestSessionCookieIsSafe(t *testing.T) {
	db := openDB(t)
	cookie := login(t, db)
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Errorf("cookie = %v, want HttpOnly, Secure, SameSite=Strict, Path=/ and no domain", cookie)
	}
	if cookie.MaxAge != 86400 {
		t.Errorf("max age = %d, want 24 hours", cookie.MaxAge)
	}
	// A service on a sibling name, such as app.example.com next to
	// arx.example.com, can set a cookie for example.com. A browser takes a
	// __Host- name only from the server itself, and arx reads no other name.
	if cookie.Name != "__Host-arx_session" {
		t.Errorf("cookie name = %q, want the prefix __Host-", cookie.Name)
	}
	for name, want := range map[string]int{"__Host-arx_session": http.StatusOK, "arx_session": http.StatusSeeOther} {
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: name, Value: cookie.Value})
		if rec := send(db, req); rec.Code != want {
			t.Errorf("GET / with the session in the cookie %s = %d, want %d", name, rec.Code, want)
		}
	}
}

func TestLoginShowsTheProblem(t *testing.T) {
	db := openDB(t)
	login(t, db)
	const evil = `"><script>alert(1)</script>`
	for i := range 6 {
		rec := send(db, loginRequest(evil, password))
		status, message := http.StatusUnauthorized, "The email or the password is wrong."
		if i == 5 {
			status, message = http.StatusTooManyRequests, "Too many attempts. Try again in 15 minutes."
		}
		if rec.Code != status || !strings.Contains(rec.Body.String(), message) {
			t.Errorf("attempt %d = %d, want %d and %q", i+1, rec.Code, status, message)
		}
		if strings.Contains(rec.Body.String(), "<script>") || strings.Contains(rec.Body.String(), password) {
			t.Error("the page contains the script or the password from the request")
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Error("a failed login has a cookie")
		}
	}
}

// A flood of wrong logins through the proxy, from many addresses, each one
// below its own limit: arx checks 15 passwords in one minute and refuses the
// other logins at once, with a page that tells why. The admin still logs in
// from the address of a good login, and always through the SSH tunnel. A
// visitor who claims to be on this server stays a stranger. The journal has
// a line for each password that arx checked, and only the count of the other
// logins: the flood does not fill it.
func TestLoginDuringAFlood(t *testing.T) {
	s := newSite(t, ip)
	login(t, s.db) // The address 192.0.2.1 of the admin is known now.
	events := hear(t)
	arx := NewServer(s.db, s.proxy, "missing.sock", s.jobs)
	server := arx.Handler
	// post sends a login to the loopback address, as the proxy and the SSH
	// tunnel do. The proxy sends its key and names the address of the visitor.
	post := func(password, real string, keys ...string) *httptest.ResponseRecorder {
		req := loginRequest(email, password)
		req.RemoteAddr = "127.0.0.1:5"
		req.Header["X-Arx-Proxy"] = keys
		if real != "" {
			req.Header.Set("X-Real-Ip", real)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	key := s.proxy.Secret
	if rec := post(password, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("a login through the tunnel = %d, want 303", rec.Code)
	}

	checked := 0
	for ; checked < 30; checked++ {
		rec := post("Wr0ng-password", fmt.Sprintf("198.51.100.%d", checked), key)
		body := rec.Body.String()
		if len(rec.Result().Cookies()) != 0 || strings.Contains(body, "Wr0ng-password") {
			t.Error("a login of the flood has a cookie, or the page has the password from the request")
		}
		if rec.Code == http.StatusServiceUnavailable {
			if !strings.Contains(body, "Too many logins at the moment. Try again in a minute.") || !strings.Contains(body, `action="/login"`) || rec.Header().Get("Retry-After") != "60" {
				t.Errorf("a refused login = %v %q, want Retry-After and the login page with the reason", rec.Header(), body)
			}
			break
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("login %d of the flood = %d, want 401 or 503", checked+1, rec.Code)
		}
	}
	// One of the 15 hashes of the minute was the login through the tunnel.
	if checked != 14 {
		t.Errorf("arx checked %d passwords of the flood, want 14", checked)
	}

	// The attack: the correct password, and a request that claims to be on
	// this server. Only a request without any key is the tunnel, and the
	// proxy puts its key in every request.
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"the proxy names the loopback address":         post(password, "127.0.0.1", key),
		"the proxy names the loopback address of IPv6": post(password, "::1", key),
		"the proxy names no address":                   post(password, "", key),
		"a second key next to the key of the proxy":    post(password, "127.0.0.1", key, "x"),
		"a wrong key":  post(password, "", "x"),
		"an empty key": post(password, "", ""),
	} {
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: the login = %d, want 503", name, rec.Code)
		}
	}

	if rec := post(password, "192.0.2.1", key); rec.Code != http.StatusSeeOther {
		t.Errorf("the login from the known address during the flood = %d, want 303", rec.Code)
	}
	if rec := post(password, ""); rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) != 1 {
		t.Errorf("the login through the tunnel during the flood = %d, want 303 with a session", rec.Code)
	}
	// The SSH tunnel has its name in the journal, in the place of an address.
	// The logins without a hash are 7: the last one of the flood and the 6 of
	// the attack.
	want := []string{"login from local: ok"}
	for i := range checked {
		want = append(want, fmt.Sprintf("login from 198.51.100.%d: wrong email or password, 1 of 5", i))
	}
	want = append(want, "login from 192.0.2.1: ok", "login from local: ok")
	events.want(t, want, password, "Wr0ng-password")
	const count = "refused logins, too many at the same time: 7 in the minute from "
	if got := events.end(t, arx); len(got) != len(want)+1 || !strings.HasPrefix(got[len(want)], count) {
		t.Errorf("the journal after the end has %d lines, want one more, %q:\n%s", len(got), count, strings.Join(got, "\n"))
	}
	events.want(t, events.all(), password, "Wr0ng-password")
}

func TestLoginRefusesABigForm(t *testing.T) {
	db := openDB(t)
	login(t, db)
	if rec := send(db, loginRequest(email, strings.Repeat("a", 1<<20))); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
}

func TestLoginRefusesABrokenForm(t *testing.T) {
	req := httptest.NewRequest("POST", "/login", strings.NewReader("email=%zz"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec := send(openDB(t), req); rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestRequestsFromOtherSitesAreRefused(t *testing.T) {
	db := openDB(t)
	cookie := login(t, db)
	logout := httptest.NewRequest("POST", "/logout", nil)
	logout.AddCookie(cookie)
	for _, req := range []*http.Request{loginRequest(email, password), logout} {
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		if rec := send(db, req); rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", req.URL, rec.Code)
		}
	}
}

func TestLogoutEndsTheSession(t *testing.T) {
	db := openDB(t)
	cookie := login(t, db)
	req := httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(cookie)
	rec := send(db, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("logout = %d, want a redirect to /login", rec.Code)
	}
	// A browser obeys a __Host- cookie only with Secure, Path=/ and no domain.
	if cookies := rec.Result().Cookies(); len(cookies) != 1 || cookies[0].MaxAge >= 0 || cookies[0].Name != cookie.Name || !cookies[0].Secure || cookies[0].Path != "/" || cookies[0].Domain != "" {
		t.Errorf("cookies = %v, want one that deletes the session", cookies)
	}
	req = httptest.NewRequest("GET", "/", nil)
	req.AddCookie(cookie)
	if rec := send(db, req); rec.Code != http.StatusSeeOther {
		t.Errorf("GET / with the old cookie = %d, want 303", rec.Code)
	}
}

func TestDatabaseErrorsAreHidden(t *testing.T) {
	db := openDB(t)
	cookie := login(t, db)
	// The session is valid, but the logout cannot delete it.
	if _, err := db.Exec("CREATE TRIGGER a BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'sql secret'); END"); err != nil {
		t.Fatal(err)
	}
	logout := httptest.NewRequest("POST", "/logout", nil)
	logout.AddCookie(cookie)
	check := func(req *http.Request) {
		t.Helper()
		rec := send(db, req)
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "sql") {
			t.Errorf("%s = %d %q, want 500 without details", req.URL, rec.Code, rec.Body)
		}
	}
	check(logout)
	db.Close()
	home := httptest.NewRequest("GET", "/", nil)
	home.AddCookie(cookie)
	check(home)
	check(loginRequest(email, password))
	// The login page reads if the form needs a code.
	check(httptest.NewRequest("GET", "/login", nil))
}

// A visitor that went away is no problem of arx. Without a session, anybody
// could fill the log this way.
func TestAVisitorThatWentAwayIsNotInTheLog(t *testing.T) {
	s, hook, _ := hooked(t)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	visit := func(ctx context.Context, method, path string) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil).WithContext(ctx)
		req.AddCookie(s.cookie)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		if rec.Code < 500 || strings.Contains(rec.Body.String(), "cancel") {
			t.Errorf("%s %s = %d %q, want a failure without details", method, path, rec.Code, rec.Body)
		}
	}
	visit(gone, "GET", "/")
	visit(gone, "GET", "/healthz")
	visit(gone, "POST", hook)
	visit(gone, "POST", "/hooks/1")
	if output.Len() != 0 {
		t.Errorf("the log has a visitor that went away:\n%s", &output)
	}
	// A problem of arx is in the log.
	s.db.Close()
	visit(t.Context(), "GET", "/")
	visit(t.Context(), "GET", "/healthz")
	if strings.Count(output.String(), "\n") != 2 {
		t.Errorf("the log has not the two problems of arx:\n%s", &output)
	}
}

func TestHealthFailsWithoutDatabase(t *testing.T) {
	db := openDB(t)
	db.Close()
	rec := request(db, "GET", "/healthz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "sql") {
		t.Errorf("the response shows an internal error: %q", rec.Body)
	}
}

func TestSecurityHeadersAreInEveryResponse(t *testing.T) {
	db := openDB(t)
	for _, target := range []string{"GET /", "GET /missing", "GET /login", "GET /style.css", "GET /healthz", "POST /hooks/1", "POST /login"} {
		method, path, _ := strings.Cut(target, " ")
		header := request(db, method, path).Header()
		for name, want := range map[string]string{
			"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'",
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "no-referrer",
			"Cache-Control":           "no-store",
			// A page of another origin that opens arx in a window cannot steer
			// that window later, and it cannot use a file or a page of arx.
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Resource-Policy": "same-origin",
		} {
			if got := header.Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", target, name, got, want)
			}
		}
	}
}

// A service on a sibling name, such as app.example.com next to
// arx.example.com, is the same site for a browser: its pages send the
// session cookie of the admin with what they ask, also with SameSite=Strict.
// They read no answer, but each answer is work for arx and for Docker, and a
// page that follows logs takes one of two places. From another origin, arx
// answers only a person who opens a page in a tab.
func TestPagesOfTheAdminDoNotAnswerOtherSites(t *testing.T) {
	s := shop(t)
	ask := func(path string, cookie *http.Cookie, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = domain
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		return rec
	}
	const site, mode, dest = "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest"
	for name, headers := range map[string][]string{
		"an image of a sibling name":       {site, "same-site", mode, "no-cors", dest, "image"},
		"a script of another site":         {site, "cross-site", mode, "no-cors", dest, "script"},
		"a fetch of a sibling name":        {site, "same-site", mode, "cors", dest, "empty"},
		"a fetch of another site":          {site, "cross-site", mode, "cors", dest, "empty"},
		"a frame of a sibling name":        {site, "same-site", mode, "navigate", dest, "iframe"},
		"a frame of another site":          {site, "cross-site", mode, "navigate", dest, "iframe"},
		"an object of a sibling name":      {site, "same-site", mode, "navigate", dest, "object"},
		"an embed of a sibling name":       {site, "same-site", mode, "navigate", dest, "embed"},
		"a navigation that names no place": {site, "same-site", mode, "navigate"},
		"a preload as a document":          {site, "same-site", mode, "no-cors", dest, "document"},
		"a WebSocket of Firefox":           {site, "same-site", mode, "websocket", dest, "empty"},
		// Chromium sends a WebSocket without Sec-Fetch-Site.
		"a WebSocket of Chromium":    {"Origin", "https://app.example.com", "Upgrade", "websocket"},
		"a page without an origin":   {"Origin", "null"},
		"an origin that is no URL":   {"Origin", "https://%zz"},
		"the domain on another port": {"Origin", "https://" + domain + ":8443"},
		// Chromium says "none" for a prefetch that a page of a sibling name asks for.
		"a prefetch":                    {site, "none", mode, "navigate", dest, "document", "Sec-Purpose", "prefetch"},
		"a prerender":                   {site, "none", mode, "navigate", dest, "document", "Sec-Purpose", "prefetch;prerender"},
		"a prefetch of a link":          {site, "same-site", mode, "no-cors", dest, "empty", "Sec-Purpose", "prefetch"},
		"a prefetch of arx":             {site, "same-origin", mode, "navigate", dest, "document", "Sec-Purpose", "prefetch"},
		"a site that arx does not know": {site, "other", mode, "no-cors"},
	} {
		// The same answer with and without a session: it does not tell if
		// the admin is logged in.
		for _, cookie := range []*http.Cookie{s.cookie, nil} {
			for _, path := range []string{"/", "/projects", "/services/1", "/services/1/logs", "/github"} {
				if rec := ask(path, cookie, headers...); rec.Code != http.StatusForbidden || rec.Body.String() != "Forbidden\n" {
					t.Errorf("%s asks for %s, with a session: %t = %d %.20q, want 403", name, path, cookie != nil, rec.Code, rec.Body)
				}
			}
		}
	}
	for name, headers := range map[string][]string{
		"a browser without these headers": nil,
		"a typed address":                 {site, "none", mode, "navigate", dest, "document"},
		"the browser itself":              {site, "none", mode, "no-cors", dest, "empty"},
		"a link of arx":                   {site, "same-origin", mode, "navigate", dest, "document"},
		"a script of arx":                 {site, "same-origin", mode, "cors", dest, "empty"},
		"an old browser on a page of arx": {"Origin", "https://" + domain},
		"a link of a sibling name":        {site, "same-site", mode, "navigate", dest, "document"},
		"a link of another site":          {site, "cross-site", mode, "navigate", dest, "document"},
	} {
		if rec := ask("/services/1", s.cookie, headers...); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>Web · arx</title>") {
			t.Errorf("%s = %d, want the page", name, rec.Code)
		}
		if rec := ask("/services/1", nil, headers...); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s without a session = %d, want a redirect to /login", name, rec.Code)
		}
	}
	// The public pages answer everybody: GitHub sends the browser back from
	// another site. A webhook comes from no browser, without these headers:
	// see TestWebhookAcceptsOnlyPostFromAServer.
	for path, headers := range map[string][]string{
		"/login":       {site, "cross-site", mode, "navigate", dest, "document"},
		"/style.css":   {site, "same-site", mode, "no-cors", dest, "style"},
		"/app.js":      {site, "cross-site", mode, "no-cors", dest, "script"},
		"/logo.svg":    {site, "same-site", mode, "no-cors", dest, "image"},
		"/icon.svg":    {site, "none", mode, "no-cors", dest, "image", "Sec-Purpose", "prefetch"},
		"/vt323.woff2": {site, "same-site", mode, "cors", dest, "font", "Origin", "https://app.example.com"},
		"/healthz":     {site, "cross-site", mode, "cors", dest, "empty", "Origin", "https://status.example"},
		"/github/callback?code=x&state=" + strings.Repeat("A", 26): {site, "cross-site", mode, "navigate", dest, "document"},
	} {
		if rec := ask(path, nil, headers...); rec.Code != http.StatusOK {
			t.Errorf("GET %s from another site = %d, want 200", path, rec.Code)
		}
	}
}

func TestServerLimitsSlowClients(t *testing.T) {
	db := openDB(t)
	srv := NewServer(db, nil, "missing.sock", runner.New(db, "missing.sock", "missing"))
	if srv.ReadHeaderTimeout == 0 || srv.ReadTimeout == 0 || srv.WriteTimeout == 0 || srv.IdleTimeout == 0 {
		t.Error("every timeout of the server must be set")
	}
}

func TestLoginLimitUsesTheAddressOfTheVisitor(t *testing.T) {
	// visitor takes the header from every peer on this computer: the server
	// deletes the header of a request that the proxy did not send, see below.
	for name, tc := range map[string]struct {
		peer, header, want string
	}{
		"from the proxy":                 {"127.0.0.1:5", "198.51.100.1", "198.51.100.1"},
		"from the proxy over IPv6":       {"[::1]:5", "198.51.100.1", "198.51.100.1"},
		"IPv6 counts the network":        {"127.0.0.1:5", "2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64"},
		"IPv4 in the form of IPv6":       {"127.0.0.1:5", "::ffff:198.51.100.1", "198.51.100.1"},
		"directly over IPv6":             {"[2001:db8:1:2:3:4:5:6]:5", "", "2001:db8:1:2::/64"},
		"forged from another computer":   {"192.0.2.1:5", "198.51.100.1", "192.0.2.1"},
		"forged from an IPv6 computer":   {"[2001:db8::1]:5", "198.51.100.1", "2001:db8::/64"},
		"not an address":                 {"127.0.0.1:5", "x", "127.0.0.1"},
		"a list of addresses":            {"127.0.0.1:5", "198.51.100.1, 198.51.100.2", "127.0.0.1"},
		"without the proxy, by a tunnel": {"127.0.0.1:5", "", "127.0.0.1"},
	} {
		req := httptest.NewRequest("POST", "/login", nil)
		req.RemoteAddr = tc.peer
		if tc.header != "" {
			req.Header.Set("X-Real-Ip", tc.header)
		}
		if got := visitor(req); got != tc.want {
			t.Errorf("%s: address = %s, want %s", name, got, tc.want)
		}
	}

	// A failed login counts for the address in the header only when the proxy
	// sent the request: it is on this computer, and it has the secret of the
	// routes of the dashboard. Without the secret, a service on this computer
	// could count its failures for another address, and so have no limit.
	s := newSite(t, ip)
	counted := func(dashboard *proxy.Dashboard, peer string, keys ...string) (ips string) {
		t.Helper()
		req := loginRequest(email, "wrong")
		req.RemoteAddr = peer
		req.Header["X-Arx-Proxy"] = keys
		req.Header.Set("X-Real-Ip", "198.51.100.1")
		NewServer(s.db, dashboard, "missing.sock", s.jobs).Handler.ServeHTTP(httptest.NewRecorder(), req)
		if err := s.db.QueryRow("SELECT group_concat(ip) FROM login_failures").Scan(&ips); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("DELETE FROM login_failures"); err != nil {
			t.Fatal(err)
		}
		// The server deletes a header that it does not trust: no other part
		// of arx can take it, also when visitor has its own check.
		if kept := req.Header.Get("X-Real-Ip") != ""; kept != (ips == "198.51.100.1") {
			t.Errorf("the peer %s with %d keys: the server kept the header: %t, and the failed login counts for %q", peer, len(keys), kept, ips)
		}
		return ips
	}
	const local, far = "127.0.0.1:5", "192.0.2.1:5"
	if got := counted(s.proxy, local, s.proxy.Secret); got != "198.51.100.1" {
		t.Errorf("the proxy names the visitor 198.51.100.1: the failed login counts for %q", got)
	}
	// The proxy puts its key in every request, and its visitors cannot take
	// it out. So a request to the loopback address without any key comes from
	// this server itself: the SSH tunnel. Its logins count for a name that is
	// no address: no visitor of the proxy can use them up.
	for name, got := range map[string]string{
		"a request to the loopback address without a key": counted(s.proxy, local),
		"the same request over IPv6":                      counted(s.proxy, "[::1]:5"),
		"the same request to arx without a proxy":         counted(nil, local),
	} {
		if got != auth.Local {
			t.Errorf("%s is the SSH tunnel: the failed login counts for %q, want %q", name, got, auth.Local)
		}
	}
	for name, got := range map[string]string{
		"a request with a wrong secret":        counted(s.proxy, local, "x"),
		"a request with an empty secret":       counted(s.proxy, local, ""),
		"a request with the secret two times":  counted(s.proxy, local, s.proxy.Secret, s.proxy.Secret),
		"arx without a proxy, with its secret": counted(nil, local, s.proxy.Secret),
	} {
		if got != "127.0.0.1" {
			t.Errorf("%s names another address: the failed login counts for %q, want the peer 127.0.0.1", name, got)
		}
	}
	if got := counted(s.proxy, far, s.proxy.Secret); got != "192.0.2.1" {
		t.Errorf("another computer with the secret names another address: the failed login counts for %q, want the peer 192.0.2.1", got)
	}
	if got := counted(s.proxy, far); got != "192.0.2.1" {
		t.Errorf("another computer without a key is not the SSH tunnel: the failed login counts for %q, want the peer 192.0.2.1", got)
	}
}

func TestForwardedHeadersRequireProxy(t *testing.T) {
	s := newSite(t, ip)
	for _, values := range [][]string{nil, {"fake"}, {s.proxy.Secret, s.proxy.Secret}, {s.proxy.Secret}} {
		req := loginRequest(email, "wrong")
		req.RemoteAddr = "127.0.0.1:5"
		req.Header["X-Arx-Proxy"] = values
		req.Header.Set("X-Real-Ip", "198.51.100.1")
		req.Header.Set("X-Forwarded-Proto", "https")
		s.send(req)
		if (req.Header.Get("X-Forwarded-Proto") == "https") != (len(values) == 1 && values[0] == s.proxy.Secret) || req.Header.Get("X-Arx-Proxy") != "" {
			t.Fatal("incorrect proxy trust")
		}
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM login_failures WHERE ip='198.51.100.1'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
