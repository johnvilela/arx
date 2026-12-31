package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/github"
)

// The policy of every page but the one that sends the manifest to GitHub.
const strictPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

var manifestForm = regexp.MustCompile(`<form method="post" action="([^"]*)">\s*<input type="hidden" name="manifest" value="([^"]*)">`)

// manifest reads the form of the page that goes to GitHub: its address
// without the state, the state and the manifest.
func manifest(t *testing.T, body string) (action, state string, fields map[string]any) {
	t.Helper()
	form := manifestForm.FindStringSubmatch(body)
	if form == nil {
		t.Fatalf("the page has no form for GitHub:\n%s", body)
	}
	action, state, _ = strings.Cut(html.UnescapeString(form[1]), "?state=")
	if err := json.Unmarshal([]byte(html.UnescapeString(form[2])), &fields); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return action, state, fields
}

func TestGitHubAppPageSendsAManifestToGitHub(t *testing.T) {
	s := newSite(t, ip)
	req := httptest.NewRequest("GET", "/github", nil)
	req.AddCookie(s.cookie)
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	// Only this page can send a form to GitHub.
	if got, want := rec.Header().Get("Content-Security-Policy"), strings.Replace(strictPolicy, "form-action 'self'", "form-action 'self' https://github.com", 1); rec.Code != http.StatusOK || got != want {
		t.Errorf("status = %d, policy = %q, want %q", rec.Code, got, want)
	}
	action, state, fields := manifest(t, rec.Body.String())
	if action != "https://github.com/settings/apps/new" || !regexp.MustCompile(`^[A-Z2-7]{26}$`).MatchString(state) {
		t.Errorf("the form goes to %q with the state %q", action, state)
	}
	// The App reads the code and hears each push: nothing more. Only its
	// owner can install it.
	want := map[string]any{
		"name":                "arx-" + ip,
		"url":                 "https://" + ip,
		"redirect_url":        "https://" + ip + "/github/callback",
		"public":              false,
		"default_permissions": map[string]any{"contents": "read", "metadata": "read"},
		"default_events":      []any{"push"},
		"hook_attributes":     map[string]any{"url": "https://" + ip + "/hooks/github", "active": true},
	}
	got, _ := json.Marshal(fields)
	if wanted, _ := json.Marshal(want); string(got) != string(wanted) {
		t.Errorf("manifest = %s, want %s", got, wanted)
	}
}

// gitHubPage asks for the page with the session of the admin, as the browser
// does when it has this name for arx.
func (s *site) gitHubPage(host, query string) (int, string) {
	req := httptest.NewRequest("GET", "/github"+query, nil)
	req.Host = host
	return s.send(req)
}

// GitHub sends the browser and each push to the addresses of the manifest: a
// request must not choose them. They come from the settings of arx.
func TestGitHubAppAddressesComeFromTheSettings(t *testing.T) {
	s := newSite(t, ip)
	for _, host := range []string{"evil.example", "evil.example:443", ip + ".evil.example", ""} {
		_, body := s.gitHubPage(host, "")
		if _, _, fields := manifest(t, body); fields["redirect_url"] != "https://"+ip+"/github/callback" || fields["url"] != "https://"+ip ||
			fields["hook_attributes"].(map[string]any)["url"] != "https://"+ip+"/hooks/github" || strings.Contains(body, "evil") {
			t.Errorf("host %q changed the manifest: %v", host, fields)
		}
	}
	// The browser comes back to the address that the admin uses, when it is
	// one of arx: the session is there. The address for the pushes is always
	// the IP address, because it does not change with the domain.
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	_, body := s.gitHubPage(domain, "")
	if _, _, fields := manifest(t, body); fields["redirect_url"] != "https://"+domain+"/github/callback" || fields["hook_attributes"].(map[string]any)["url"] != "https://"+ip+"/hooks/github" {
		t.Errorf("with the domain: %v", fields)
	}
	_, body = s.gitHubPage("evil.example", "")
	if _, _, fields := manifest(t, body); fields["redirect_url"] != "https://"+ip+"/github/callback" {
		t.Errorf("another host with a domain: %v", fields)
	}

	// Without a public IP address, the domain is the address. The name of an
	// App has 34 characters at most: here the cut is before a dot.
	s = newSite(t, "")
	if err := s.proxy.SetDomain(t.Context(), "a-very-long-name-for-a-server.example.com"); err != nil {
		t.Fatal(err)
	}
	_, body = s.gitHubPage("evil.example", "")
	_, _, fields := manifest(t, body)
	if fields["redirect_url"] != "https://a-very-long-name-for-a-server.example.com/github/callback" || fields["name"] != "arx-a-very-long-name-for-a-server" ||
		fields["hook_attributes"].(map[string]any)["url"] != "https://a-very-long-name-for-a-server.example.com/hooks/github" {
		t.Errorf("with only a domain: %v", fields)
	}
}

// GitHub must reach arx with HTTPS. Without such an address in the settings,
// the page sends nothing to GitHub and says what to do first.
func TestGitHubAppNeedsAnHTTPSAddress(t *testing.T) {
	s := newSite(t, "")
	for _, proxy := range []bool{true, false} {
		if !proxy {
			s.proxy = nil
		}
		status, body := s.gitHubPage("evil.example", "")
		if status != http.StatusOK || strings.Contains(body, "manifest") || strings.Contains(body, "<form method=\"post\" action=\"https://") || strings.Contains(body, "evil") {
			t.Errorf("proxy %t: status = %d, the page has a form for GitHub:\n%s", proxy, status, body)
		}
		wantText(t, body, "arx has no public HTTPS address", `<a href="/">`)
	}
}

// A private App can read only the repositories of its owner: for the
// repositories of an organization, the organization must own the App.
func TestGitHubAppForAnOrganization(t *testing.T) {
	s := newSite(t, ip)
	_, body := s.gitHubPage(ip, "")
	wantText(t, body, `<form action="/github">`, `name="org"`)
	_, body = s.gitHubPage(ip, "?org=Acme-Corp")
	if action, _, _ := manifest(t, body); action != "https://github.com/organizations/Acme-Corp/settings/apps/new" {
		t.Errorf("the form goes to %q", action)
	}
	wantText(t, body, `value="Acme-Corp"`)
	// The name becomes a part of an address of GitHub.
	for _, name := range []string{"a/b", "..", "a%2Fb", "a b", "a?b", "a#b", "-a", "a.b", strings.Repeat("a", 40), `"><script>`} {
		status, body := s.gitHubPage(ip, "?org="+url.QueryEscape(name))
		action, _, _ := manifest(t, body)
		if status != http.StatusUnprocessableEntity || action != "https://github.com/settings/apps/new" || strings.Contains(body, "<script>") {
			t.Errorf("organization %q: status = %d, the form goes to %q", name, status, action)
		}
		wantText(t, body, "This is not the name of an organization of GitHub.")
	}
}

var appKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
})

// gitHubAPI is a fake of the API of GitHub. It changes the code "good-code"
// to an App one time, as GitHub does, and keeps what arx sent.
type gitHubAPI struct {
	sync.Mutex
	app        map[string]any // What GitHub answers for the code.
	conversion int            // The status of that answer.
	used       bool
	status     int      // Of the answer to a new webhook address.
	asked      []string // The method, the path and the body of each request.
}

func fakeAPI(t *testing.T) *gitHubAPI {
	t.Helper()
	api := &gitHubAPI{status: http.StatusOK, conversion: http.StatusCreated, app: map[string]any{
		"id": 42, "slug": "arx-test", "owner": map[string]string{"login": "octocat"}, "pem": appKey(), "webhook_secret": "the-hook-secret",
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.Lock()
		defer api.Unlock()
		body, _ := io.ReadAll(r.Body)
		api.asked = append(api.asked, r.Method+" "+r.URL.Path+" "+string(body))
		switch r.Method + " " + r.URL.Path {
		case "POST /app-manifests/good-code/conversions":
			if api.used {
				http.NotFound(w, r)
				return
			}
			api.used = true
			w.WriteHeader(api.conversion)
			json.NewEncoder(w).Encode(api.app)
		case "PATCH /app/hook/config":
			w.WriteHeader(api.status)
			io.WriteString(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	old := github.API
	github.API = server.URL
	t.Cleanup(func() {
		github.API = old
		server.Close()
	})
	return api
}

// browser is one server of arx, as in production: it keeps the connection
// that the admin started. get sends a request with the cookies that a
// browser would send.
type browser struct {
	arx http.Handler
}

func (s *site) browser() browser { return browser{NewServer(s.db, s.proxy, s.socket, s.jobs).Handler} }

func (b browser) get(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	b.arx.ServeHTTP(rec, req)
	return rec
}

// post sends a form without fields, from a page of arx or from another site.
func (b browser) post(target, site string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", target, nil)
	req.Header.Set("Sec-Fetch-Site", site)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	b.arx.ServeHTTP(rec, req)
	return rec
}

// start opens the page of the App and returns the state that goes to GitHub.
func (b browser) start(t *testing.T, cookie *http.Cookie) string {
	t.Helper()
	_, state, _ := manifest(t, b.get("/github", cookie).Body.String())
	return state
}

// storedApp is what arx keeps of the App of the fake GitHub, without the
// secrets.
const storedApp = "github-app=42 github-hook-url=https://" + ip + "/hooks/github github-org= github-owner=octocat github-slug=arx-test"

// wantApp checks what arx keeps of the App: the settings in plain text and
// the two secrets, or nothing.
func (s *site) wantApp(t *testing.T, settings string, key, hook string) {
	t.Helper()
	rows, err := s.db.Query("SELECT name || '=' || value FROM settings WHERE name LIKE 'github-%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var setting string
		if err := rows.Scan(&setting); err != nil {
			t.Fatal(err)
		}
		got = append(got, setting)
	}
	if strings.Join(got, " ") != settings {
		t.Errorf("settings = %q, want %q", strings.Join(got, " "), settings)
	}
	for name, want := range map[string]string{"github-key": key, "github-hook": hook} {
		if got, err := catalog.Secret(t.Context(), s.db, name); got != want || err != nil {
			t.Errorf("secret %s = %q, %v, want %q", name, got, err, want)
		}
	}
}

func TestConnectAGitHubApp(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)

	// GitHub sends the browser back from another site: the browser does not
	// send the session cookie. This page is public on purpose. It keeps
	// nothing and asks GitHub nothing: it only sends the browser on, now
	// from arx itself, so the cookie comes with the next request.
	rec := b.get("/github/callback?code=good-code&state=" + state)
	next := "/github/connect?code=good-code&amp;state=" + state
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != strictPolicy {
		t.Fatalf("callback = %d with the policy %q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
	wantText(t, rec.Body.String(), `<meta http-equiv="refresh" content="0; url=`+next+`">`, `<a href="`+next+`">`)
	s.wantApp(t, "", "", "")
	if len(api.asked) != 0 {
		t.Fatalf("arx asked GitHub without a session: %v", api.asked)
	}

	rec = b.get("/github/connect?code=good-code&state="+state, s.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("connect = %d to %q:\n%s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	// The key and the webhook secret are encrypted. GitHub gets the address
	// for the pushes again, with the JSON form that arx reads.
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	if want := []string{"POST /app-manifests/good-code/conversions ", `PATCH /app/hook/config {"content_type":"json","url":"https://` + ip + `/hooks/github"}`}; !slices.Equal(api.asked, want) {
		t.Errorf("arx asked GitHub %q, want %q", api.asked, want)
	}
	var plain int
	if err := s.db.QueryRow("SELECT count(*) FROM secrets WHERE instr(value, 'PRIVATE KEY') OR instr(value, 'the-hook-secret')").Scan(&plain); err != nil || plain != 0 {
		t.Errorf("%d secrets are in plain text, %v", plain, err)
	}
}

// otherSession returns the cookie of a second session of the admin.
func (s *site) otherSession(t *testing.T) *http.Cookie {
	t.Helper()
	token := rand.Text()
	hash := sha256.Sum256([]byte(token))
	if _, err := s.db.Exec("INSERT INTO sessions(token,expires_at) VALUES (?,unixepoch()+3600)", hash[:]); err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: sessionCookie, Value: token}
}

// Another site can send the browser of the admin to the address that ends a
// connection, with the code of an App of the attacker: arx would then take
// the pushes that the attacker signs. Only the state of the connection that
// this session started ends it, one time.
func TestGitHubAppConnectionNeedsItsState(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	refused := func(name string, rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status || len(api.asked) != 0 {
			t.Errorf("%s: status = %d, want %d, arx asked GitHub %v:\n%s", name, rec.Code, status, api.asked, rec.Body)
		}
		s.wantApp(t, "", "", "")
	}
	b := s.browser()
	refused("no connection started", b.get("/github/connect?code=good-code&state=", s.cookie), http.StatusForbidden)
	state := b.start(t, s.cookie)
	other := strings.Repeat("A", 26)
	for name, query := range map[string]string{
		"no state": "code=good-code", "empty state": "code=good-code&state=", "another state": "code=good-code&state=" + other,
		"a part of the state": "code=good-code&state=" + state[:25], "two states": "code=good-code&state=" + other + "&state=" + state,
	} {
		refused(name, b.get("/github/connect?"+query, s.cookie), http.StatusForbidden)
	}
	refused("the state of another session", b.get("/github/connect?code=good-code&state="+state, s.otherSession(t)), http.StatusForbidden)
	refused("no session", b.get("/github/connect?code=good-code&state="+state), http.StatusSeeOther)
	refused("a session that ended", b.get("/github/connect?code=good-code&state="+state, &http.Cookie{Name: sessionCookie, Value: "x"}), http.StatusSeeOther)
	// The code becomes a part of an address of GitHub.
	for _, code := range []string{"", "a/b", "..", "../../user", "a%2Fb", "a?b", "a%00b", strings.Repeat("a", 101)} {
		b := s.browser()
		refused("code "+code, b.get("/github/connect?code="+url.QueryEscape(code)+"&state="+b.start(t, s.cookie), s.cookie), http.StatusBadRequest)
	}

	// A refusal does not end the connection of the admin: the state works
	// one time, then never again.
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("connect after the refusals = %d:\n%s", rec.Code, rec.Body)
	}
	asked := len(api.asked)
	for _, code := range []string{"good-code", "another-code"} {
		if rec := b.get("/github/connect?code="+code+"&state="+state, s.cookie); rec.Code != http.StatusForbidden || len(api.asked) != asked {
			t.Errorf("second use with %s: status = %d, arx asked GitHub %v", code, rec.Code, api.asked[asked:])
		}
		s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	}
}

// A state that waits for a long time can leak: it ends after one hour.
func TestGitHubAppConnectionEnds(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	connectionTime = 0
	t.Cleanup(func() { connectionTime = time.Hour })
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusForbidden || len(api.asked) != 0 {
		t.Errorf("old connection: status = %d, arx asked GitHub %v", rec.Code, api.asked)
	}
	s.wantApp(t, "", "", "")
	wantText(t, b.get("/github/connect?code=good-code&state="+state, s.cookie).Body.String(), "older than one hour", `<a href="/github">Start the connection again</a>`)
}

// The public page puts the code and the state in an address of arx: it
// takes only the texts that GitHub and arx make.
func TestGitHubCallbackTakesOnlyACodeAndAState(t *testing.T) {
	s := newSite(t, ip)
	state := strings.Repeat("A", 26)
	for _, query := range []string{
		"", "code=good-code", "state=" + state, "code=a/b&state=" + state, "code=..&state=" + state, "code=%22%3E%3Cscript%3E&state=" + state,
		"code=good-code&state=x", "code=good-code&state=" + state + "%26x=1", "code=good-code&state=" + url.QueryEscape(`"><script>`),
	} {
		rec := s.browser().get("/github/callback?" + query)
		if rec.Code != http.StatusBadRequest || rec.Body.String() != "Bad Request\n" {
			t.Errorf("callback?%s = %d %q, want 400 without the input", query, rec.Code, rec.Body)
		}
	}
}

// capture returns what arx writes to its log during the test.
func capture(t *testing.T) *strings.Builder {
	t.Helper()
	var text strings.Builder
	log.SetOutput(&text)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &text
}

// GitHub made an App, but arx cannot use what GitHub answers: arx keeps
// nothing of it, and the page says what to do.
func TestGitHubAppThatArxCannotUse(t *testing.T) {
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	notRSA, _ := x509.MarshalPKCS8PrivateKey(other)
	for name, tc := range map[string]struct {
		change func(api *gitHubAPI)
		status int
		text   string
	}{
		"a used code": {func(api *gitHubAPI) { api.used = true }, http.StatusUnprocessableEntity, "GitHub no longer accepts this code."},
		"a failure":   {func(api *gitHubAPI) { api.conversion = http.StatusInternalServerError }, http.StatusBadGateway, "GitHub did not answer as arx expects."},
		"no key":      {func(api *gitHubAPI) { api.app["pem"] = "" }, http.StatusBadGateway, "GitHub did not answer as arx expects."},
		"another key": {func(api *gitHubAPI) {
			api.app["pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: notRSA}))
		}, http.StatusBadGateway, "GitHub did not answer as arx expects."},
		"no App number": {func(api *gitHubAPI) { api.app["id"] = 0 }, http.StatusBadGateway, "GitHub did not answer as arx expects."},
		// Without the secret, arx cannot tell a push of GitHub from a false one.
		"no webhook secret": {func(api *gitHubAPI) { api.app["webhook_secret"] = nil }, http.StatusBadGateway, "GitHub made the App without a webhook secret."},
	} {
		api := fakeAPI(t)
		tc.change(api)
		logged := capture(t)
		s := newSite(t, ip)
		b := s.browser()
		rec := b.get("/github/connect?code=good-code&state="+b.start(t, s.cookie), s.cookie)
		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d", name, rec.Code, tc.status)
		}
		wantText(t, rec.Body.String(), tc.text, `<a href="/github">Start the connection again</a>`)
		// The admin deletes the App that arx does not use.
		if link := `<a href="https://github.com/settings/apps/arx-test">`; strings.Contains(rec.Body.String(), link) != (name == "no webhook secret") {
			t.Errorf("%s: the link to the App is there or not, against the rule:\n%s", name, rec.Body)
		}
		s.wantApp(t, "", "", "")
		if len(api.asked) != 1 || strings.Contains(rec.Body.String()+logged.String(), "PRIVATE KEY") || strings.Contains(rec.Body.String()+logged.String(), "the-hook-secret") {
			t.Errorf("%s: arx asked GitHub %v, or a secret is in the page or the log:\n%s", name, api.asked, logged)
		}
	}
}

// The App is of no use when arx keeps only a part of it.
func TestGitHubAppIsKeptAsAWholeOrNotAtAll(t *testing.T) {
	for _, breakIt := range []string{
		"DROP TABLE secrets",
		"CREATE TRIGGER broken BEFORE INSERT ON secrets WHEN NEW.name='github-hook' BEGIN SELECT RAISE(ABORT,'broken'); END",
		"CREATE TRIGGER broken BEFORE INSERT ON settings WHEN NEW.name='github-app' BEGIN SELECT RAISE(ABORT,'broken'); END",
	} {
		api := fakeAPI(t)
		capture(t)
		s := newSite(t, ip)
		b := s.browser()
		state := b.start(t, s.cookie)
		if _, err := s.db.Exec(breakIt); err != nil {
			t.Fatal(err)
		}
		if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s: connect = %d %q, want 500 without details", breakIt, rec.Code, rec.Body)
		}
		if _, err := s.db.Exec("DROP TRIGGER IF EXISTS broken; CREATE TABLE IF NOT EXISTS secrets (name TEXT PRIMARY KEY, value BLOB NOT NULL) STRICT, WITHOUT ROWID"); err != nil {
			t.Fatal(err)
		}
		s.wantApp(t, "", "", "")
		if len(api.asked) != 1 {
			t.Errorf("%s: arx asked GitHub %v, want only the code", breakIt, api.asked)
		}
	}
}

// GitHub has the address of the manifest when it does not take the new one:
// arx keeps the App and the home page tells that the address is not sure.
func TestGitHubAppWithoutANewWebhookAddress(t *testing.T) {
	api := fakeAPI(t)
	api.status = http.StatusInternalServerError
	capture(t)
	s := newSite(t, ip)
	b := s.browser()
	if rec := b.get("/github/connect?code=good-code&state="+b.start(t, s.cookie), s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("connect = %d:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, "github-app=42 github-org= github-owner=octocat github-slug=arx-test", appKey(), "the-hook-secret")

	// The domain went away during the connection: arx has no address to send.
	api = fakeAPI(t)
	s = newSite(t, "")
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	b = s.browser()
	state := b.start(t, s.cookie)
	if err := s.proxy.SetDomain(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther || len(api.asked) != 1 {
		t.Fatalf("connect = %d, arx asked GitHub %v:\n%s", rec.Code, api.asked, rec.Body)
	}
	s.wantApp(t, "github-app=42 github-org= github-owner=octocat github-slug=arx-test", appKey(), "the-hook-secret")
}

// connectApp ends a connection to the App of the fake GitHub.
func (b browser) connectApp(t *testing.T, cookie *http.Cookie) {
	t.Helper()
	if rec := b.get("/github/connect?code=good-code&state="+b.start(t, cookie), cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("connect = %d:\n%s", rec.Code, rec.Body)
	}
}

// The wider policy is a risk: only the page with the form for GitHub has it.
func TestOnlyTheGitHubAppFormGoesToAnotherSite(t *testing.T) {
	fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	check := func(method, target string) {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		req.AddCookie(s.cookie)
		rec := httptest.NewRecorder()
		b.arx.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Security-Policy"); got != strictPolicy {
			t.Errorf("%s %s = %d with the policy %q", method, target, rec.Code, got)
		}
	}
	for _, target := range []string{
		"GET /", "GET /login", "GET /projects", "GET /services/1", "GET /services/1/logs", "GET /jobs/1", "GET /healthz", "GET /style.css", "GET /missing",
		"GET /github/x", "POST /github", "POST /github/hook", "POST /github/disconnect", "POST /hooks/github",
		"GET /github/callback", "GET /github/callback?code=good-code&state=" + state,
		"GET /github/connect", "GET /github/connect?code=good-code&state=x", "GET /github/connect?code=good-code&state=" + state,
	} {
		method, path, _ := strings.Cut(target, " ")
		check(method, path)
	}
	// The page has no form for GitHub when arx is connected.
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	check("GET", "/github")
	// Or when arx has no address for GitHub.
	other := newSite(t, "")
	b, s.cookie = other.browser(), other.cookie
	check("GET", "/github")
	check("POST", "/logout")
}

// A second App would take the place of the first one in the middle of its
// work: the admin disconnects the first one before.
func TestGitHubAppIsConnectedOneTime(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	// The admin started a connection in another tab before.
	old := s.browser()
	state := old.start(t, s.cookie)
	b.connectApp(t, s.cookie)

	rec := b.get("/github", s.cookie)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "manifest") {
		t.Errorf("status = %d, the page has a form for GitHub:\n%s", rec.Code, rec.Body)
	}
	wantText(t, rec.Body.String(), "arx is connected to the GitHub App <strong>arx-test</strong>", `<a href="/">`)

	asked := len(api.asked)
	rec = old.get("/github/connect?code=another-code&state="+state, s.cookie)
	if rec.Code != http.StatusConflict || len(api.asked) != asked {
		t.Errorf("a second connection = %d, arx asked GitHub %v", rec.Code, api.asked[asked:])
	}
	wantText(t, rec.Body.String(), "arx is connected to the GitHub App <strong>arx-test</strong>")
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

func TestGitHubAppHidesDatabaseErrors(t *testing.T) {
	api := fakeAPI(t)
	logged := capture(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	if _, err := s.db.Exec("DROP TABLE settings"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/github", "/github/connect?code=good-code&state=" + state} {
		if rec := b.get(target, s.cookie); rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", target, rec.Code, rec.Body)
		}
	}
	if len(api.asked) != 0 || !strings.Contains(logged.String(), "no such table") {
		t.Errorf("arx asked GitHub %v, log:\n%s", api.asked, logged)
	}
}

// The settings of an App of an organization are at another address of
// GitHub: arx keeps that the admin chose an organization.
func TestConnectAGitHubAppOfAnOrganization(t *testing.T) {
	api := fakeAPI(t)
	api.app["owner"] = map[string]string{"login": "Acme-Corp"}
	s := newSite(t, ip)
	b := s.browser()
	_, state, _ := manifest(t, b.get("/github?org=acme-corp", s.cookie).Body.String())
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("connect = %d:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, "github-app=42 github-hook-url=https://"+ip+"/hooks/github github-org=acme-corp github-owner=Acme-Corp github-slug=arx-test", appKey(), "the-hook-secret")

	// The link to an App that arx does not use goes to the organization.
	api = fakeAPI(t)
	api.app["owner"], api.app["webhook_secret"] = map[string]string{"login": "Acme-Corp"}, ""
	s = newSite(t, ip)
	b = s.browser()
	_, state, _ = manifest(t, b.get("/github?org=acme-corp", s.cookie).Body.String())
	wantText(t, b.get("/github/connect?code=good-code&state="+state, s.cookie).Body.String(), `<a href="https://github.com/organizations/Acme-Corp/settings/apps/arx-test">`)
	s.wantApp(t, "", "", "")
}
