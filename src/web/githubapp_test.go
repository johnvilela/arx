package web

import (
	"bytes"
	"cmp"
	"context"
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
	req.Host = ip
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
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	// The browser comes back to the address that the admin uses: the session
	// is there. The address for the pushes is always the IP address, because
	// it does not change with the domain.
	for _, host := range []string{ip, domain} {
		_, body := s.gitHubPage(host, "")
		if _, _, fields := manifest(t, body); fields["redirect_url"] != "https://"+host+"/github/callback" || fields["url"] != "https://"+ip ||
			fields["hook_attributes"].(map[string]any)["url"] != "https://"+ip+"/hooks/github" {
			t.Errorf("host %q: %v", host, fields)
		}
	}
	// With another name, GitHub would send the browser to a place without
	// the session, or to a place that is not arx: the page sends nothing.
	for _, host := range []string{"evil.example", "evil.example:443", ip + ".evil.example", ip + ":8443", "127.0.0.1:8080", "localhost", ""} {
		req := httptest.NewRequest("GET", "/github", nil)
		req.Host = host
		req.AddCookie(s.cookie)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != strictPolicy || strings.Contains(body, "manifest") || strings.Contains(body, "evil") || strings.Contains(body, "8080") {
			t.Errorf("host %q: status = %d, the page has a form for GitHub or the name of the request:\n%s", host, rec.Code, body)
		}
		wantText(t, body, `Open this page at <a href="https://`+ip+`/github">https://`+ip+`/github</a>`)
	}

	// Without a public IP address, the domain is the address. The name of an
	// App has 34 characters at most: here the cut is before a dot.
	s = newSite(t, "")
	long := "a-very-long-name-for-a-server.example.com"
	if err := s.proxy.SetDomain(t.Context(), long); err != nil {
		t.Fatal(err)
	}
	_, body := s.gitHubPage(long, "")
	_, _, fields := manifest(t, body)
	if fields["redirect_url"] != "https://"+long+"/github/callback" || fields["name"] != "arx-a-very-long-name-for-a-server" ||
		fields["hook_attributes"].(map[string]any)["url"] != "https://"+long+"/hooks/github" {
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
// to an App one time, as GitHub does, and keeps what arx sent. The code
// "other-code" is for the App of another person.
type gitHubAPI struct {
	sync.Mutex
	app        map[string]any // What GitHub answers for the code.
	conversion int            // The status of that answer.
	used       bool
	status     int      // Of the answer to a new webhook address.
	asked      []string // The method, the path and the body of each request.
	// The conversion of "good-code" takes one value when it arrives, and it
	// answers when it gets a second one or when the channel closes. Nil: it
	// answers at once.
	hold chan struct{}
}

func fakeAPI(t *testing.T) *gitHubAPI {
	t.Helper()
	api := &gitHubAPI{status: http.StatusOK, conversion: http.StatusCreated, app: map[string]any{
		"id": 42, "slug": "arx-test", "owner": map[string]string{"login": "octocat"}, "pem": appKey(), "webhook_secret": "the-hook-secret",
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.Lock()
		body, _ := io.ReadAll(r.Body)
		api.asked = append(api.asked, r.Method+" "+r.URL.Path+" "+string(body))
		hold := api.hold
		api.Unlock()
		if hold != nil && r.URL.Path == "/app-manifests/good-code/conversions" {
			<-hold
			<-hold
		}
		api.Lock()
		defer api.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "POST /app-manifests/good-code/conversions":
			if api.used {
				http.NotFound(w, r)
				return
			}
			// A failure of GitHub does not use the code.
			api.used = api.conversion == http.StatusCreated
			w.WriteHeader(api.conversion)
			json.NewEncoder(w).Encode(api.app)
		case "POST /app-manifests/other-code/conversions":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": 43, "slug": "other-app", "owner": map[string]string{"login": "mallory"}, "pem": appKey(), "webhook_secret": "the-secret-of-mallory"})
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
	arx  http.Handler
	site *site
}

func (s *site) browser() browser {
	return browser{NewServer(s.db, s.proxy, s.socket, s.jobs).Handler, s}
}

// host returns the name that the admin uses for arx: its first public one.
func (b browser) host() string {
	if b.site.proxy == nil {
		return "example.com"
	}
	domain, _ := b.site.proxy.Domain(context.Background())
	return cmp.Or(b.site.proxy.IP, domain, "example.com")
}

func (b browser) get(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	req.Host = b.host()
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
	for _, query := range []string{"code=good-code&state=" + state, "code=another-code&state=" + state, "code=another-code&state=", "code=another-code"} {
		if rec := b.get("/github/connect?"+query, s.cookie); rec.Code != http.StatusForbidden || len(api.asked) != asked {
			t.Errorf("second use with %s: status = %d, arx asked GitHub %v", query, rec.Code, api.asked[asked:])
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
	wantText(t, b.get("/github/connect?code=good-code&state="+state, s.cookie).Body.String(), "older than one hour", "If GitHub made an App, delete it on GitHub: arx does not use it.", `<a href="/github">Start the connection again</a>`)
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
		// The admin deletes the App that arx does not use: arx gives the link
		// when it knows the App. After an answer that arx cannot read, the
		// admin tries again first.
		hint := "If GitHub made an App, delete it on GitHub: arx does not use it."
		switch {
		case name == "no webhook secret":
			hint = `<a href="https://github.com/settings/apps/arx-test">`
		case tc.text == "GitHub did not answer as arx expects.":
			hint = "If it fails again, delete the App on GitHub."
		}
		wantText(t, rec.Body.String(), hint)
		s.wantApp(t, "", "", "")
		// The code opens the key for one hour: it is a secret too.
		if told := rec.Body.String() + logged.String(); len(api.asked) != 1 || strings.Contains(told, "PRIVATE KEY") || strings.Contains(told, "the-hook-secret") || strings.Contains(told, "good-code") {
			t.Errorf("%s: arx asked GitHub %v, or a secret is in the page or the log:\n%s", name, api.asked, logged)
		}
		// The log line says what arx did, not only what GitHub answered.
		if tc.text == "GitHub did not answer as arx expects." && !strings.Contains(logged.String(), "connect the GitHub App: ") {
			t.Errorf("%s: the log does not say what failed:\n%s", name, logged)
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
		logged := capture(t)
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
		if told := logged.String(); len(api.asked) != 1 || strings.Contains(told, "PRIVATE KEY") || strings.Contains(told, "the-hook-secret") || strings.Contains(told, "good-code") || strings.Contains(told, state) {
			t.Errorf("%s: arx asked GitHub %v, want only the code, or a secret is in the log:\n%s", breakIt, api.asked, told)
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
	api.hold = make(chan struct{})
	s := newSite(t, ip)
	b := s.browser()
	target := "/github/connect?code=good-code&state=" + b.start(t, s.cookie)
	first := make(chan int)
	go func() { first <- b.get(target, s.cookie).Code }()
	api.hold <- struct{}{} // arx waits for GitHub now.
	// The admin opens the page in another tab: arx has no App yet, so the
	// page has the form, with a new state.
	state := b.start(t, s.cookie)
	close(api.hold)
	if code := <-first; code != http.StatusSeeOther {
		t.Fatalf("the first connection = %d, want 303", code)
	}

	rec := b.get("/github", s.cookie)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "manifest") {
		t.Errorf("status = %d, the page has a form for GitHub:\n%s", rec.Code, rec.Body)
	}
	wantText(t, rec.Body.String(), "arx is connected to the GitHub App <strong>arx-test</strong>", `<a href="/">`)

	// The form of the other tab makes a second App on GitHub. Its key would
	// take the place of the first one, and arx would then lose the two.
	asked := len(api.asked)
	rec = b.get("/github/connect?code=another-code&state="+state, s.cookie)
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
	if len(api.asked) != 0 || !strings.Contains(logged.String(), "no such table") || strings.Contains(logged.String(), "good-code") || strings.Contains(logged.String(), state) {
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

func TestHomeShowsTheGitHubApp(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	body := b.get("/", s.cookie).Body.String()
	wantText(t, body, `<a href="/github">Connect a GitHub App</a>`)
	for _, text := range []string{"token", `action="/github`, "Disconnect"} {
		if strings.Contains(body, text) {
			t.Errorf("the home page without an App has %q", text)
		}
	}

	b.connectApp(t, s.cookie)
	asked := len(api.asked)
	body = b.get("/", s.cookie).Body.String()
	wantText(t, body, "<strong>arx-test</strong>", "<strong>octocat</strong>",
		`<a href="https://github.com/apps/arx-test/installations/new">Choose the repositories on GitHub</a>`,
		"GitHub sends each push to <strong>https://"+ip+"/hooks/github</strong>",
		`popovertarget="disconnect"`, `<form class="row" method="post" action="/github/disconnect">`)
	if strings.Contains(body, `<a href="/github">`) || strings.Contains(body, "PRIVATE KEY") || strings.Contains(body, "the-hook-secret") || strings.Contains(body, `<p class="problem">`) {
		t.Errorf("the home page with an App has the link to connect, a secret or a problem:\n%s", body)
	}
	// GitHub has the right address: a click would change nothing.
	if strings.Contains(body, "/github/hook") {
		t.Errorf("the home page asks to send an address that GitHub has:\n%s", body)
	}
	// A domain does not change the address for GitHub of a server with a
	// public IP address.
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	if body = b.get("/", s.cookie).Body.String(); !strings.Contains(body, "GitHub sends each push to <strong>https://"+ip+"/hooks/github</strong>.") || strings.Contains(body, `<p class="problem">GitHub`) {
		t.Errorf("with a domain, the home page has a problem with the address:\n%s", body)
	}
	// The page is fast and works without GitHub.
	if len(api.asked) != asked {
		t.Errorf("the home page asked GitHub %v", api.asked[asked:])
	}
}

// noHook is the stored App when GitHub did not confirm the address.
const noHook = "github-app=42 github-org= github-owner=octocat github-slug=arx-test"

func TestSendTheWebhookAddressToGitHubAgain(t *testing.T) {
	api := fakeAPI(t)
	api.status = http.StatusInternalServerError
	logged := capture(t)
	s := newSite(t, ip)
	b := s.browser()
	b.connectApp(t, s.cookie)
	// GitHub did not take the address during the connection.
	wantText(t, b.get("/", s.cookie).Body.String(), `<p class="problem">GitHub did not confirm the address for the pushes: <strong>https://`+ip+`/hooks/github</strong>`, `<form method="post" action="/github/hook">`)

	for status, text := range map[int]string{
		http.StatusInternalServerError: "GitHub did not answer as arx expects. Try again in a minute.",
		http.StatusUnauthorized:        "GitHub refused the key of the App.",
	} {
		api.status = status
		rec := b.post("/github/hook", "same-origin", s.cookie)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("GitHub answers %d: status = %d, want 502", status, rec.Code)
		}
		wantText(t, rec.Body.String(), `<p class="problem" role="alert">`+text, "Docker Engine")
		s.wantApp(t, noHook, appKey(), "the-hook-secret")
	}
	if strings.Contains(logged.String(), "PRIVATE KEY") {
		t.Errorf("the key is in the log:\n%s", logged)
	}

	api.status = http.StatusOK
	if rec := b.post("/github/hook", "same-origin", s.cookie); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Errorf("status = %d to %q:\n%s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	if last, want := api.asked[len(api.asked)-1], `PATCH /app/hook/config {"content_type":"json","url":"https://`+ip+`/hooks/github"}`; last != want {
		t.Errorf("arx asked GitHub %q, want %q", last, want)
	}
	body := b.get("/", s.cookie).Body.String()
	wantText(t, body, "GitHub sends each push to <strong>https://"+ip+"/hooks/github</strong>")
	if strings.Contains(body, "/github/hook") {
		t.Errorf("the home page still asks to send the address that GitHub took:\n%s", body)
	}
	// An old page can still send the form: the answer tells the problem.
	api.status = http.StatusInternalServerError
	rec := b.post("/github/hook", "same-origin", s.cookie)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("the form of an old page: status = %d, want 502", rec.Code)
	}
	wantText(t, rec.Body.String(), `<p class="problem" role="alert">GitHub did not answer as arx expects. Try again in a minute.`)
}

// The address of arx for GitHub changes with the domain when the server has
// no public IP address: the page tells it, and the button sends the new one.
func TestGitHubAppFollowsTheAddressOfArx(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, "")
	setDomain := func(name string) {
		t.Helper()
		if err := s.proxy.SetDomain(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	setDomain(domain)
	b := s.browser()
	b.connectApp(t, s.cookie)
	setDomain("new.example.com")
	wantText(t, b.get("/", s.cookie).Body.String(), `<p class="problem">GitHub sends each push to <strong>https://`+domain+`/hooks/github</strong>, but arx is at <strong>https://new.example.com/hooks/github</strong> now.`,
		`<form method="post" action="/github/hook">`)
	if rec := b.post("/github/hook", "same-origin", s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d:\n%s", rec.Code, rec.Body)
	}
	if last, want := api.asked[len(api.asked)-1], `PATCH /app/hook/config {"content_type":"json","url":"https://new.example.com/hooks/github"}`; last != want {
		t.Errorf("arx asked GitHub %q, want %q", last, want)
	}
	stored := "github-app=42 github-hook-url=https://new.example.com/hooks/github github-org= github-owner=octocat github-slug=arx-test"
	s.wantApp(t, stored, appKey(), "the-hook-secret")

	// Without an HTTPS address, arx has nothing to send.
	setDomain("")
	asked := len(api.asked)
	body := b.get("/", s.cookie).Body.String()
	wantText(t, body, `<p class="problem">arx has no public HTTPS address: GitHub cannot tell arx about a push.`)
	// A click would only give an error.
	if strings.Contains(body, "/github/hook") {
		t.Errorf("the home page asks to send an address that arx does not have:\n%s", body)
	}
	rec := b.post("/github/hook", "same-origin", s.cookie)
	if rec.Code != http.StatusUnprocessableEntity || len(api.asked) != asked {
		t.Errorf("status = %d, arx asked GitHub %v", rec.Code, api.asked[asked:])
	}
	wantText(t, rec.Body.String(), `<p class="problem" role="alert">arx has no public HTTPS address. Add a domain first.`)
	if strings.Contains(rec.Body.String(), `action="/github/hook"`) {
		t.Errorf("the answer asks to send an address that arx does not have:\n%s", rec.Body)
	}
	s.wantApp(t, stored, appKey(), "the-hook-secret")
}

func TestDisconnectTheGitHubApp(t *testing.T) {
	for owner, link := range map[string]string{
		"":          `<a href="https://github.com/settings/apps/arx-test">`,
		"Acme-Corp": `<a href="https://github.com/organizations/Acme-Corp/settings/apps/arx-test">`,
	} {
		api := fakeAPI(t)
		s := newSite(t, ip)
		b := s.browser()
		query := ""
		if owner != "" {
			api.app["owner"], query = map[string]string{"login": owner}, "?org="+owner
		}
		_, state, _ := manifest(t, b.get("/github"+query, s.cookie).Body.String())
		if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther {
			t.Fatalf("connect = %d:\n%s", rec.Code, rec.Body)
		}
		asked := len(api.asked)
		rec := b.post("/github/disconnect", "same-origin", s.cookie)
		if rec.Code != http.StatusOK || len(api.asked) != asked {
			t.Errorf("owner %q: status = %d, arx asked GitHub %v", owner, rec.Code, api.asked[asked:])
		}
		// The key works on GitHub until the admin deletes the App there.
		wantText(t, rec.Body.String(), "arx deleted its copy of the key of the App <strong>arx-test</strong>", "delete the App on GitHub", link, `<a href="/github">`)
		s.wantApp(t, "", "", "")
		body := b.get("/", s.cookie).Body.String()
		wantText(t, body, `<a href="/github">Connect a GitHub App</a>`)
		if strings.Contains(body, "arx-test") {
			t.Errorf("the home page shows the old App:\n%s", body)
		}
		// A second time changes nothing.
		if rec := b.post("/github/disconnect", "same-origin", s.cookie); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("owner %q: a second time = %d to %q", owner, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// Another site cannot change the App of arx, and an address in a link or in
// the history of the browser changes nothing.
// The key and the webhook secret of the App are sealed in the database.
// After a disconnect, the sealed bytes are in no file of the database: not
// in a free part of arx.db, and not in an old page of the WAL file.
func TestDisconnectLeavesNoSecretOfTheAppInTheDatabaseFiles(t *testing.T) {
	fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	b.connectApp(t, s.cookie)
	var path string
	if err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	// The start and the end of each sealed secret: SQLite keeps a long value
	// in more than one page.
	rows, err := s.db.Query(`SELECT substr(value, 1, 32) FROM secrets WHERE name LIKE 'github-%'
		UNION ALL SELECT substr(value, -32) FROM secrets WHERE name LIKE 'github-%'`)
	if err != nil {
		t.Fatal(err)
	}
	var parts [][]byte
	for rows.Next() {
		var part []byte
		if err := rows.Scan(&part); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, part)
	}
	if err := rows.Close(); err != nil || len(parts) != 4 {
		t.Fatalf("the parts of the sealed secrets: %d, %v, want 4", len(parts), err)
	}
	// found counts the parts that the files of the database have.
	found := func() (count int) {
		t.Helper()
		files, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		wal, _ := os.ReadFile(path + "-wal") // Without changes, SQLite has no such file.
		for _, part := range parts {
			if bytes.Contains(files, part) || bytes.Contains(wal, part) {
				count++
			}
		}
		return count
	}
	if got := found(); got != 4 {
		t.Fatalf("before the disconnect, the files have %d of the 4 parts: the test does not find a sealed secret", got)
	}
	if rec := b.post("/github/disconnect", "same-origin", s.cookie); rec.Code != http.StatusOK {
		t.Fatalf("disconnect = %d:\n%s", rec.Code, rec.Body)
	}
	if got := found(); got != 0 {
		t.Errorf("after the disconnect, the files of the database still have %d of the 4 parts of the sealed secrets", got)
	}
}

func TestGitHubAppFormsAreProtected(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	// Nothing to do without an App.
	for _, target := range []string{"/github/hook", "/github/disconnect"} {
		if rec := b.post(target, "same-origin", s.cookie); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || len(api.asked) != 0 {
			t.Errorf("POST %s without an App = %d, arx asked GitHub %v", target, rec.Code, api.asked)
		}
	}
	b.connectApp(t, s.cookie)
	asked := len(api.asked)
	for _, target := range []string{"/github/hook", "/github/disconnect"} {
		if rec := b.post(target, "cross-site", s.cookie); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from another site = %d, want 403", target, rec.Code)
		}
		if rec := b.post(target, "same-origin"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("POST %s without a session = %d, want a redirect to /login", target, rec.Code)
		}
		if rec := b.get(target, s.cookie); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d, want 405", target, rec.Code)
		}
	}
	// The old address of the token is gone.
	if rec := b.post("/github", "same-origin", s.cookie); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /github = %d, want 405", rec.Code)
	}
	if len(api.asked) != asked {
		t.Errorf("arx asked GitHub %v", api.asked[asked:])
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

// The admin closes the browser on the way back from GitHub, or during the
// disconnection: arx ends what it started. GitHub made the App already.
func TestGitHubAppChangeFinishesWithoutTheBrowser(t *testing.T) {
	fakeAPI(t)
	s := newSite(t, ip)
	// Without the check of the session: a closed browser ends that too.
	arx := http.NewServeMux()
	registerGitHub(arx, http.NewServeMux(), s.db, s.proxy, s.socket, new(journal))
	state := browser{arx, s}.start(t, s.cookie)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	send := func(method, target string) {
		req := httptest.NewRequest(method, target, nil).WithContext(gone)
		req.AddCookie(s.cookie)
		arx.ServeHTTP(httptest.NewRecorder(), req)
	}
	send("GET", "/github/connect?code=good-code&state="+state)
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	send("POST", "/github/disconnect")
	s.wantApp(t, "", "", "")
}

// roundTrip makes a transport of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// GitHub took the new address: arx keeps it, also when the browser goes away
// at the moment of the answer of GitHub.
func TestGitHubAppKeepsTheAddressThatGitHubTook(t *testing.T) {
	api := fakeAPI(t)
	api.status = http.StatusInternalServerError
	capture(t)
	s := newSite(t, ip)
	// Without the check of the session: a closed browser ends that too.
	arx := http.NewServeMux()
	registerGitHub(arx, http.NewServeMux(), s.db, s.proxy, s.socket, new(journal))
	browser{arx, s}.connectApp(t, s.cookie)
	s.wantApp(t, noHook, appKey(), "the-hook-secret")
	api.status = http.StatusOK

	here, leave := context.WithCancel(t.Context())
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		leave()
		return resp, err
	})
	rec := httptest.NewRecorder()
	arx.ServeHTTP(rec, httptest.NewRequest("POST", "/github/hook", nil).WithContext(here))
	if rec.Code != http.StatusSeeOther || here.Err() == nil {
		t.Errorf("status = %d, the browser left: %t, want 303 after it left:\n%s", rec.Code, here.Err() != nil, rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

func TestGitHubAppFormsHideTheirErrors(t *testing.T) {
	api := fakeAPI(t)
	capture(t)
	s := newSite(t, ip)
	b := s.browser()
	b.connectApp(t, s.cookie)
	asked := len(api.asked)
	hidden := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
			t.Errorf("%s = %d %q, want 500 without details", name, rec.Code, rec.Body)
		}
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	// GitHub has the address, but arx cannot keep it.
	exec("CREATE TRIGGER broken BEFORE UPDATE ON settings WHEN NEW.name='github-hook-url' BEGIN SELECT RAISE(ABORT,'broken'); END")
	hidden("the address that arx cannot keep", b.post("/github/hook", "same-origin", s.cookie))
	if len(api.asked) != asked+1 {
		t.Errorf("arx asked GitHub %v, want the new address", api.asked[asked:])
	}
	// arx cannot open the key of the App.
	var key string
	if err := s.db.QueryRow("SELECT file || '.key' FROM pragma_database_list WHERE name = 'main'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(key, key+".away"); err != nil {
		t.Fatal(err)
	}
	hidden("the key that arx cannot open", b.post("/github/hook", "same-origin", s.cookie))
	if err := os.Rename(key+".away", key); err != nil {
		t.Fatal(err)
	}
	// arx cannot remove the secrets: the page still shows the App.
	exec("CREATE TRIGGER kept BEFORE DELETE ON secrets BEGIN SELECT RAISE(ABORT,'broken'); END")
	hidden("the secrets that stay", b.post("/github/disconnect", "same-origin", s.cookie))
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	wantText(t, b.get("/", s.cookie).Body.String(), "<strong>arx-test</strong>")

	// arx cannot read its settings.
	other := newSite(t, "")
	other.proxy = nil
	b = other.browser()
	if _, err := other.db.Exec("DROP TABLE settings"); err != nil {
		t.Fatal(err)
	}
	hidden("the home page", b.get("/", other.cookie))
	hidden("the address", b.post("/github/hook", "same-origin", other.cookie))
	hidden("the disconnection", b.post("/github/disconnect", "same-origin", other.cookie))
	if len(api.asked) != asked+1 {
		t.Errorf("arx asked GitHub %v", api.asked[asked+1:])
	}
}

// With the App, a repository of GitHub does not have to be public.
func TestServiceFormTellsAboutPrivateRepositories(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	_, form := s.get("/projects")
	wantText(t, form, `<p class="git">HTTPS URL of a repository on GitHub or GitLab. A private repository of GitHub works when the GitHub App of arx can read it. The branch must have a Dockerfile at its root.</p>`)
	if strings.Contains(form, "Public GitHub") {
		t.Errorf("the form still wants a public repository:\n%s", form)
	}
}

// The admin opens the page again, for example in a second tab to read the
// steps, after the click that makes the App on GitHub: the state of that
// click still ends the connection.
func TestGitHubAppPageKeepsTheStateThatWaits(t *testing.T) {
	fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	if again := b.start(t, s.cookie); again != state {
		t.Errorf("the page made the state %q for the same session, want the one that waits", again)
	}
	// Another owner of the App is another connection.
	if _, other, _ := manifest(t, b.get("/github?org=acme", s.cookie).Body.String()); other == state {
		t.Error("the state of an App of the account is the state of an App of an organization")
	}
	state = b.start(t, s.cookie)
	// Another session gets its own state, and the one that waited is gone:
	// arx has one connection.
	second := s.otherSession(t)
	other := b.start(t, second)
	if other == state {
		t.Fatal("two sessions have the same state")
	}
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("the state that another session replaced = %d, want 403", rec.Code)
	}
	if rec := b.get("/github/connect?code=good-code&state="+other, s.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("the state of another session = %d, want 403", rec.Code)
	}
	if rec := b.get("/github/connect?code=good-code&state="+other, second); rec.Code != http.StatusSeeOther {
		t.Errorf("the state of the session = %d, want 303:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

// A state does not live longer because the page opens again: the hour is
// from its first start.
func TestGitHubAppStateHasOneHourFromItsStart(t *testing.T) {
	c := new(connection)
	state := c.start("session", "")
	almost := time.Now().Add(-59 * time.Minute)
	c.started = almost
	if again := c.start("session", ""); again != state || !c.started.Equal(almost) {
		t.Errorf("after 59 minutes: state %q started %v, want %q with the first start", again, c.started, state)
	}
	c.started = time.Now().Add(-61 * time.Minute)
	later := c.start("session", "")
	if later == state || time.Since(c.started) > time.Minute {
		t.Errorf("after 61 minutes: state %q started %v, want a new one", later, c.started)
	}
	if _, _, ok := c.end("session", state, "code"); ok {
		t.Error("the old state ended a connection")
	}
	if _, _, ok := c.end("session", later, "code"); !ok {
		t.Error("the new state did not end the connection")
	}
	// A state that ended a connection waits no more.
	if next := c.start("session", ""); !connectionState.MatchString(next) || next == later {
		t.Errorf("after the end: state %q, want a new one", next)
	}
}

// GitHub keeps the App for the code for one hour. When GitHub gives no
// answer, the connection waits again: the admin loads the page again.
func TestGitHubAppConnectionWaitsAgainWhenGitHubGivesNoAnswer(t *testing.T) {
	api := fakeAPI(t)
	api.conversion = http.StatusInternalServerError
	capture(t)
	s := newSite(t, ip)
	b := s.browser()
	target := "/github/connect?code=good-code&state=" + b.start(t, s.cookie)
	rec := b.get(target, s.cookie)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GitHub fails: status = %d, want 502", rec.Code)
	}
	// The address has the code, and GitHub gives the key for it for one hour.
	wantText(t, rec.Body.String(), "GitHub did not answer as arx expects.", `<a href="">Try again</a>`, "Do not share the address of this page")
	if strings.Contains(rec.Body.String(), "arx does not use it") {
		t.Errorf("the page tells to delete an App that arx can still take:\n%s", rec.Body)
	}
	// The attack: the state still belongs to the session that started it.
	if rec := b.get(target, s.otherSession(t)); rec.Code != http.StatusForbidden {
		t.Errorf("another session after a failure of GitHub = %d, want 403", rec.Code)
	}
	api.Lock()
	api.conversion = http.StatusCreated
	api.Unlock()
	if rec := b.get(target, s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("the same page again = %d, want 303:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	// The state that connected the App is used.
	if rec := b.get(target, s.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("the state after the connection = %d, want 403", rec.Code)
	}
}

// The attack on a state that waits again: the state is in the address of
// the page, and in the history of the browser. A person who knows it sends
// the browser of the admin to arx with the code of their own App. arx would
// then ask that App for its tokens, and that person could sign pushes.
func TestGitHubAppStateThatWaitsAgainTakesOnlyItsCode(t *testing.T) {
	api := fakeAPI(t)
	api.conversion = http.StatusInternalServerError
	logged := capture(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusBadGateway {
		t.Fatalf("GitHub fails: status = %d, want 502", rec.Code)
	}
	asked := len(api.asked)
	// The public page sends the browser on, and the browser adds the session.
	wantText(t, b.get("/github/callback?code=other-code&state="+state).Body.String(), `url=/github/connect?code=other-code&amp;state=`+state)
	rec := b.get("/github/connect?code=other-code&state="+state, s.cookie)
	if rec.Code != http.StatusForbidden || len(api.asked) != asked {
		t.Errorf("another code with the state that waits again = %d, want 403; arx asked GitHub %v", rec.Code, api.asked[asked:])
	}
	s.wantApp(t, "", "", "")
	// The code opens the key for one hour: arx keeps it out of the page and
	// the log.
	if told := rec.Body.String() + logged.String(); strings.Contains(told, "good-code") || strings.Contains(told, "other-code") {
		t.Errorf("a code is in the page or the log:\n%s\n%s", rec.Body, logged)
	}
	// The other code did not end the connection: the admin tries again.
	api.Lock()
	api.conversion = http.StatusCreated
	api.Unlock()
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("the code of the connection again = %d, want 303:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

// After a failure of GitHub the page also offers "Start the connection
// again": the admin makes a new App on GitHub, and it has another code. The
// state that waits again takes only its own code, so the page must give a
// new state.
func TestGitHubAppStartsAgainAfterGitHubGaveNoAnswer(t *testing.T) {
	api := fakeAPI(t)
	api.conversion = http.StatusInternalServerError
	capture(t)
	s := newSite(t, ip)
	b := s.browser()
	old := b.start(t, s.cookie)
	if rec := b.get("/github/connect?code=good-code&state="+old, s.cookie); rec.Code != http.StatusBadGateway {
		t.Fatalf("GitHub fails: status = %d, want 502", rec.Code)
	}
	api.Lock()
	api.conversion = http.StatusCreated
	api.Unlock()
	state := b.start(t, s.cookie)
	if state == old {
		t.Fatal("the page gave the state that waits for another code")
	}
	// The address of "Try again" is of the connection that the admin left.
	if rec := b.get("/github/connect?code=good-code&state="+old, s.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("the old address after a new start = %d, want 403", rec.Code)
	}
	if rec := b.get("/github/connect?code=other-code&state="+state, s.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("the new App = %d, want 303:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, otherApp, appKey(), "the-secret-of-mallory")
}

// A refusal of GitHub ends the connection: the code is not good.
func TestGitHubAppConnectionEndsWhenGitHubRefuses(t *testing.T) {
	api := fakeAPI(t)
	s := newSite(t, ip)
	b := s.browser()
	state := b.start(t, s.cookie)
	if rec := b.get("/github/connect?code=bad-code&state="+state, s.cookie); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a code that GitHub refuses = %d, want 422", rec.Code)
	}
	if rec := b.get("/github/connect?code=good-code&state="+state, s.cookie); rec.Code != http.StatusForbidden || len(api.asked) != 1 {
		t.Errorf("the state after a refusal = %d, want 403; arx asked GitHub %v", rec.Code, api.asked)
	}
	s.wantApp(t, "", "", "")
}

// Two requests with the same state at the same time: only one of them asks
// GitHub.
func TestGitHubAppConnectionIsForOneRequestAtATime(t *testing.T) {
	api := fakeAPI(t)
	api.hold = make(chan struct{})
	s := newSite(t, ip)
	b := s.browser()
	target := "/github/connect?code=good-code&state=" + b.start(t, s.cookie)
	first := make(chan int)
	go func() { first <- b.get(target, s.cookie).Code }()
	api.hold <- struct{}{} // The first request waits for GitHub now.
	if rec := b.get(target, s.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("a second request while the first one waits for GitHub = %d, want 403", rec.Code)
	}
	close(api.hold)
	if code := <-first; code != http.StatusSeeOther {
		t.Errorf("the first request = %d, want 303", code)
	}
	if len(api.asked) != 2 || !strings.HasPrefix(api.asked[0], "POST /app-manifests/") || !strings.HasPrefix(api.asked[1], "PATCH ") {
		t.Errorf("arx asked GitHub %v, want one conversion and one address", api.asked)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
}

// The attack on a state that waits again: it keeps its session and its
// hour, and it does not take the place of a newer connection.
func TestGitHubAppStateThatWaitsAgainKeepsItsLimits(t *testing.T) {
	c := new(connection)
	state := c.start("session", "acme")
	almost := time.Now().Add(-59 * time.Minute)
	c.started = almost
	org, turn, ok := c.end("session", state, "code")
	if org != "acme" || !ok {
		t.Fatalf("end = %q, %v", org, ok)
	}
	c.again(state, "code", turn)
	if _, _, ok := c.end("other", state, "code"); ok {
		t.Error("another session ended the connection that waits again")
	}
	if !c.started.Equal(almost) {
		t.Errorf("the connection that waits again started at %v, want the first start %v", c.started, almost)
	}
	if org, same, ok := c.end("session", state, "code"); org != "acme" || same != turn || !ok {
		t.Errorf("the session of the connection: end = %q, %d, %v, want acme, %d, true", org, same, ok, turn)
	}
	c.again(state, "code", turn)
	c.started = time.Now().Add(-61 * time.Minute)
	if _, _, ok := c.end("session", state, "code"); ok {
		t.Error("the connection that waits again ended after its hour")
	}

	// A newer connection stays, also when it ended.
	c = new(connection)
	state = c.start("session", "")
	_, turn, _ = c.end("session", state, "code")
	newer := c.start("other", "")
	c.again(state, "code", turn)
	if _, _, ok := c.end("session", state, "code"); ok {
		t.Error("the old state took the place of a newer connection")
	}
	if _, _, ok := c.end("other", newer, "code"); !ok {
		t.Error("the newer connection is gone")
	}
	c.again(state, "code", turn)
	for _, session := range []string{"session", "other"} {
		if _, _, ok := c.end(session, state, "code"); ok {
			t.Errorf("the old state waits again for %q after a newer connection ended", session)
		}
	}
}

// arx does not know the code that GitHub makes: the first use of a state
// takes any code. A state that waits again takes only that code, and arx
// keeps the code no longer than the state.
func TestGitHubAppStateKeepsItsCodeOnlyWhileItWaitsAgain(t *testing.T) {
	c := new(connection)
	state := c.start("session", "")
	_, turn, ok := c.end("session", state, "first-code")
	if !ok || c.code != nil {
		t.Fatalf("the first use: %v, arx keeps a code: %t", ok, c.code != nil)
	}
	c.again(state, "first-code", turn)
	if bytes.Contains(c.code, []byte("first-code")) {
		t.Error("arx keeps the code itself, not its digest")
	}
	// Another code changes nothing: the admin can still try again.
	for _, code := range []string{"other-code", "", "first-cod", "first-code2"} {
		if _, _, ok := c.end("session", state, code); ok {
			t.Errorf("the state that waits again took the code %q", code)
		}
	}
	if _, _, ok := c.end("other", state, "first-code"); ok {
		t.Error("another session ended the connection with the code")
	}
	if _, _, ok := c.end("session", state, "first-code"); !ok || c.code != nil {
		t.Errorf("the same code again: %v, arx still keeps a code: %t", ok, c.code != nil)
	}
	// The next connection has a code of its own.
	c.again(state, "first-code", turn)
	c.started = time.Now().Add(-61 * time.Minute)
	next := c.start("session", "")
	if _, _, ok := c.end("session", next, "second-code"); !ok {
		t.Error("a new connection did not take its code: arx kept the old one")
	}
}

// otherApp is what arx keeps of the App of the code "other-code".
const otherApp = "github-app=43 github-hook-url=https://" + ip + "/hooks/github github-org= github-owner=mallory github-slug=other-app"

// While the first connection waits for GitHub, arx has no App yet: the page
// gives a new state, and the admin makes a second App with it. arx takes one
// App at a time. Without that, the two connections keep parts of two Apps,
// and arx then forgets both.
func TestGitHubAppsConnectOneAtATime(t *testing.T) {
	for name, tc := range map[string]struct {
		conversion    int // The answer of GitHub to the first connection.
		first, second int
		settings, key string
	}{
		"the first one works": {http.StatusCreated, http.StatusSeeOther, http.StatusConflict, storedApp, "the-hook-secret"},
		"the first one fails": {http.StatusInternalServerError, http.StatusBadGateway, http.StatusSeeOther, otherApp, "the-secret-of-mallory"},
	} {
		api := fakeAPI(t)
		api.conversion, api.hold = tc.conversion, make(chan struct{})
		capture(t)
		s := newSite(t, ip)
		b := s.browser()
		target := "/github/connect?code=good-code&state=" + b.start(t, s.cookie)
		first, second := make(chan int), make(chan int)
		go func() { first <- b.get(target, s.cookie).Code }()
		api.hold <- struct{}{} // The first connection waits for GitHub now.
		state := b.start(t, s.cookie)
		go func() { second <- b.get("/github/connect?code=other-code&state="+state, s.cookie).Code }()
		// The second connection used its state: the page has a new one.
		for b.start(t, s.cookie) == state {
			time.Sleep(time.Millisecond)
		}
		close(api.hold)
		if first, second := <-first, <-second; first != tc.first || second != tc.second {
			t.Errorf("%s: the connections = %d and %d, want %d and %d", name, first, second, tc.first, tc.second)
		}
		// The App that arx kept first is whole.
		s.wantApp(t, tc.settings, appKey(), tc.key)
		if asked := strings.Join(api.asked, "\n"); strings.Contains(asked, "other-code") != (tc.second == http.StatusSeeOther) {
			t.Errorf("%s: arx asked GitHub:\n%s", name, asked)
		}
	}
}

// GitHub can take 10 seconds. A connection that waits for another one ends
// when its browser leaves: it asks GitHub nothing, and its state waits
// again.
func TestGitHubAppConnectionThatWaitsEndsWithItsBrowser(t *testing.T) {
	api := fakeAPI(t)
	api.hold = make(chan struct{})
	s := newSite(t, ip)
	// Without the check of the session: a closed browser ends that too.
	arx := http.NewServeMux()
	registerGitHub(arx, http.NewServeMux(), s.db, s.proxy, s.socket, new(journal))
	b := browser{arx, s}
	target := "/github/connect?code=good-code&state=" + b.start(t, s.cookie)
	first := make(chan int)
	go func() { first <- b.get(target, s.cookie).Code }()
	api.hold <- struct{}{} // The first connection waits for GitHub now.
	other := "/github/connect?code=other-code&state=" + b.start(t, s.cookie)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest("GET", other, nil).WithContext(gone)
	req.AddCookie(s.cookie)
	arx.ServeHTTP(httptest.NewRecorder(), req) // It comes back: it does not wait for the first one.
	s.wantApp(t, "", "", "")
	close(api.hold)
	if code := <-first; code != http.StatusSeeOther {
		t.Errorf("the first connection = %d, want 303", code)
	}
	// The admin opens the address again: the state is good, and arx has the
	// first App.
	if rec := b.get(other, s.cookie); rec.Code != http.StatusConflict {
		t.Errorf("the connection that left, again = %d, want 409:\n%s", rec.Code, rec.Body)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	if asked := strings.Join(api.asked, "\n"); strings.Contains(asked, "other-code") {
		t.Errorf("arx asked GitHub for the second App:\n%s", asked)
	}
}
