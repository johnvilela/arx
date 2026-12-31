package web

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"arx/src/catalog"
	"arx/src/github"
)

const githubToken = "github_pat_supersecret"

// fakeGitHub puts a local server in the place of GitHub. It knows one token,
// and counts the requests.
func fakeGitHub(t *testing.T) *atomic.Int32 {
	t.Helper()
	calls := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+githubToken {
			w.WriteHeader(http.StatusUnauthorized)
		}
		io.WriteString(w, `{"login":"octocat","message":"sensitive"}`)
	}))
	old := github.API
	github.API = server.URL
	t.Cleanup(func() {
		github.API = old
		server.Close()
	})
	return calls
}

func githubRequest(token string) *http.Request {
	req := httptest.NewRequest("POST", "/github", strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func (s *site) wantToken(t *testing.T, want string) {
	t.Helper()
	if got, err := catalog.Secret(t.Context(), s.db, "github"); got != want || err != nil {
		t.Errorf("token = %q, %v, want %q", got, err, want)
	}
}

func TestConnectAndDisconnectGitHub(t *testing.T) {
	calls := fakeGitHub(t)
	for _, proxy := range []bool{true, false} {
		s := newSite(t, ip)
		if !proxy {
			s.proxy = nil
		}
		body := s.home()
		wantText(t, body, `action="/github"`, `name="token" type="password"`, "fine-grained", "Contents", "Webhooks")
		if strings.Contains(body, "Connected as") || strings.Contains(body, "Disconnect") {
			t.Error("the page shows a connection that does not exist")
		}

		req := githubRequest(" " + githubToken + "\n")
		req.AddCookie(s.cookie)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		// The token is never in an address or in a page.
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || strings.Contains(rec.Body.String(), "supersecret") {
			t.Fatalf("connect = %d to %q:\n%s", rec.Code, rec.Header().Get("Location"), rec.Body)
		}
		s.wantToken(t, githubToken)
		before := calls.Load()
		body = s.home()
		wantText(t, body, `<span class="state good">Connected as octocat</span>`, "Disconnect", `name="token" value=""`)
		if strings.Contains(body, "supersecret") || strings.Contains(body, `type="password"`) {
			t.Errorf("the page shows the token or asks for another one:\n%s", body)
		}
		// No work at rest: the page asks nothing to GitHub.
		if calls.Load() != before {
			t.Errorf("the page made %d requests to GitHub", calls.Load()-before)
		}

		if code, _ := s.send(githubRequest("")); code != http.StatusSeeOther {
			t.Errorf("disconnect = %d, want 303", code)
		}
		s.wantToken(t, "")
		if body := s.home(); strings.Contains(body, "octocat") || !strings.Contains(body, `type="password"`) {
			t.Errorf("the page shows the old connection:\n%s", body)
		}
		if calls.Load() != before {
			t.Error("the removal asked GitHub")
		}
	}
}

func TestRefusedGitHubTokenIsNotSaved(t *testing.T) {
	calls := fakeGitHub(t)
	s := newSite(t, ip)
	const form = `name="token" type="password"`
	for _, token := range []string{"wrong", `wrong"><script>alert(1)</script>`} {
		code, body := s.send(githubRequest(token))
		if code != http.StatusUnprocessableEntity {
			t.Errorf("%q = %d, want 422", token, code)
		}
		wantText(t, body, "GitHub refused the token", `role="alert"`, `aria-invalid="true"`, form)
		if strings.Contains(body, "<script>") || strings.Contains(body, "wrong") || strings.Contains(body, "sensitive") {
			t.Errorf("the page shows the token or the answer of GitHub:\n%s", body)
		}
		s.wantToken(t, "")
		wantText(t, s.home(), form)
	}
	if calls.Load() != 2 {
		t.Errorf("GitHub got %d requests, want 2", calls.Load())
	}

	// A refused token does not replace a good one.
	if code, _ := s.send(githubRequest(githubToken)); code != http.StatusSeeOther {
		t.Fatalf("connect = %d, want 303", code)
	}
	code, body := s.send(githubRequest("wrong"))
	if code != http.StatusUnprocessableEntity {
		t.Errorf("replace = %d, want 422", code)
	}
	wantText(t, body, "Connected as octocat")
	s.wantToken(t, githubToken)
}

func TestGitHubDoesNotAnswer(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "sensitive", http.StatusInternalServerError)
	}))
	defer func(old string) { github.API = old }(github.API)
	github.API = down.URL
	s := newSite(t, ip)
	// The server has a problem, then it is not there.
	for _, reason := range []string{"status 500", "connection refused"} {
		logged.Reset()
		code, body := s.send(githubRequest(githubToken))
		if code != http.StatusUnprocessableEntity || strings.Contains(body, "refused the token") || strings.Contains(body, "sensitive") {
			t.Errorf("%s = %d:\n%s", reason, code, body)
		}
		wantText(t, body, "GitHub did not answer. Try again in a minute.", `role="alert"`)
		s.wantToken(t, "")
		// The reason is only for the admin of the server.
		if !strings.Contains(logged.String(), reason) || strings.Contains(logged.String(), "supersecret") || strings.Contains(body, reason) {
			t.Errorf("log = %q, want %q without the token", &logged, reason)
		}
		down.Close()
	}
}

func TestGitHubFormIsProtected(t *testing.T) {
	calls := fakeGitHub(t)
	s := newSite(t, ip)
	other := githubRequest(githubToken)
	other.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ := s.send(other); code != http.StatusForbidden {
		t.Errorf("from another site = %d, want 403", code)
	}
	if code, _ := s.send(githubRequest(strings.Repeat("a", 1<<20))); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a big form = %d, want 413", code)
	}
	broken := httptest.NewRequest("POST", "/github", strings.NewReader("token=%zz"))
	broken.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if code, _ := s.send(broken); code != http.StatusBadRequest {
		t.Errorf("a broken form = %d, want 400", code)
	}
	// An address stays in logs and in the history of the browser.
	if code, _ := s.send(httptest.NewRequest("GET", "/github?token="+githubToken, nil)); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", code)
	}
	s.send(httptest.NewRequest("POST", "/github?token="+githubToken, nil))
	for _, cookie := range []string{"", "arx_session=x"} {
		req := githubRequest(githubToken)
		req.Header.Set("Cookie", cookie)
		rec := send(s.db, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("with the cookie %q = %d, want a redirect to /login", cookie, rec.Code)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("GitHub got %d requests", calls.Load())
	}
	s.wantToken(t, "")
}

func TestGitHubErrorsAreHidden(t *testing.T) {
	fakeGitHub(t)
	s := newSite(t, ip)
	s.proxy = nil
	check := func(req *http.Request) {
		t.Helper()
		if code, body := s.send(req); code != http.StatusInternalServerError || body != "internal error\n" {
			t.Errorf("%s %s = %d %q, want 500 without details", req.Method, req.URL, code, body)
		}
	}
	// arx cannot make the key of the token.
	var key string
	if err := s.db.QueryRow("SELECT file || '.key' FROM pragma_database_list WHERE name = 'main'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key+".missing", key); err != nil {
		t.Fatal(err)
	}
	check(githubRequest(githubToken))
	if body := s.home(); strings.Contains(body, "octocat") {
		t.Errorf("the page shows a connection without a token:\n%s", body)
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}

	// arx cannot keep the login, then cannot read it.
	if _, err := s.db.Exec("CREATE TRIGGER a BEFORE INSERT ON settings BEGIN SELECT RAISE(ABORT, 'sql secret'); END"); err != nil {
		t.Fatal(err)
	}
	check(githubRequest(githubToken))
	// A token that the page does not show cannot be removed there.
	s.wantToken(t, "")
	if _, err := s.db.Exec("DROP TABLE settings"); err != nil {
		t.Fatal(err)
	}
	check(httptest.NewRequest("GET", "/", nil))
}

// A closed browser must not stop the change in the middle.
func TestGitHubChangeFinishesWithoutTheBrowser(t *testing.T) {
	fakeGitHub(t)
	s := newSite(t, ip)
	if code, _ := s.send(githubRequest(githubToken)); code != http.StatusSeeOther {
		t.Fatalf("connect = %d, want 303", code)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	handleGitHub(s.db, nil, "", httptest.NewRecorder(), githubRequest("").WithContext(ctx))
	s.wantToken(t, "")
	if body := s.home(); strings.Contains(body, "octocat") {
		t.Errorf("the page shows the old connection:\n%s", body)
	}
}

// The login comes from another server: the page must not trust it.
func TestGitHubLoginIsEscaped(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO settings (name, value) VALUES ('github', '<script>alert(1)</script>')"); err != nil {
		t.Fatal(err)
	}
	body := s.home()
	wantText(t, body, "Connected as &lt;script&gt;")
	if strings.Contains(body, "<script>alert") {
		t.Errorf("the page has the script of the login:\n%s", body)
	}
}
