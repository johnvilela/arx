package web

import (
	"context"
	"html/template"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"arx/src/auth"
	"arx/src/runner"
)

// heard is what arx writes to its log during a test: one text for each
// event, without its time. The end of a server writes from another goroutine.
type heard struct {
	mu     sync.Mutex
	events []string
}

func (h *heard) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

func (h *heard) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// want checks the events, and that no one has a second line or a secret.
func (h *heard) want(t *testing.T, want []string, secrets ...string) {
	t.Helper()
	got := h.all()
	if !slices.Equal(got, want) {
		t.Errorf("the journal:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, event := range got {
		if strings.ContainsAny(event, "\r\n") {
			t.Errorf("one event has more than one line: %q", event)
		}
		for _, secret := range secrets {
			if strings.Contains(event, secret) {
				t.Errorf("the journal has %q, a secret or a text of a stranger: %q", secret, event)
			}
		}
	}
}

// end stops the server as arx does at its end, and returns the events. The
// counts that waited are there when Shutdown returns: the process ends after
// it, and on a server with one CPU nothing else runs before that.
func (h *heard) end(t *testing.T, server interface{ Shutdown(context.Context) error }) []string {
	t.Helper()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	if err := server.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h.all()
}

func hear(t *testing.T) *heard {
	t.Helper()
	h, flags := new(heard), log.Flags()
	log.SetOutput(h)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
	})
	return h
}

// The attack: a text of a request with the end of a line, then a line that
// looks like one of arx. The journal must have one line for one event.
func TestJournalWritesOneLineForOneEvent(t *testing.T) {
	output := capture(t)
	j := new(journal)
	const forged = "x\r\n2027/01/01 00:00:00 login from 203.0.113.9: ok"
	j.print("192.0.2.1 deleted the project %q", forged)
	// Also when the caller forgets the quotes, and for what a terminal obeys
	// and for the line ends of Unicode.
	j.print("192.0.2.1 deleted the project %s", forged+"\x1b[2J\u2028\u0085\x00\tend")
	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the journal has %d lines for 2 events:\n%s", len(lines), output)
	}
	if !strings.HasSuffix(lines[0], `192.0.2.1 deleted the project "x\r\n2027/01/01 00:00:00 login from 203.0.113.9: ok"`) {
		t.Errorf("the first line = %q, want the text in quotes", lines[0])
	}
	if !strings.HasSuffix(lines[1], "192.0.2.1 deleted the project x??2027/01/01 00:00:00 login from 203.0.113.9: ok?[2J????end") {
		t.Errorf("the second line = %q, want it without the control characters", lines[1])
	}
}

// The attack: requests without an end that need no account. They make one
// line for each minute and kind, and no timer writes it: the next event does.
func TestJournalCountsForEachMinute(t *testing.T) {
	output := capture(t)
	j := new(journal)
	for range 1000 {
		j.count("refused webhooks")
	}
	j.count("refused logins")
	j.print("logout from 192.0.2.1") // In the same minute.
	j.since = j.since.Add(-50 * time.Second)
	j.print("logout from 192.0.2.1") // 50 seconds later: the same minute.
	if got := output.String(); strings.Count(got, "\n") != 2 || strings.Count(got, "logout from 192.0.2.1\n") != 2 {
		t.Fatalf("the journal during the minute = %q, want only the two logouts", got)
	}

	output.Reset()
	j.since = j.since.Add(-10 * time.Second) // A minute after the first count.
	minute := j.since.UTC().Format(time.RFC3339)
	j.count("refused webhooks")
	got := output.String()
	for _, want := range []string{"refused webhooks: 1000 in the minute from " + minute + "\n", "refused logins: 1 in the minute from " + minute + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the journal after the minute = %q, want %q", got, want)
		}
	}
	if strings.Count(got, "\n") != 2 {
		t.Errorf("the journal after the minute has not 2 lines: %q", got)
	}

	// The count that came after the minute is of the next one. A line after
	// that minute comes after its counts.
	output.Reset()
	j.since = j.since.Add(-time.Minute)
	j.print("logout from 192.0.2.1")
	if got := output.String(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "refused webhooks: 1 in the minute from ") || !strings.HasSuffix(got, "logout from 192.0.2.1\n") {
		t.Errorf("the journal = %q, want the count of the second minute, then the logout", got)
	}

	// The end of arx writes the counts that wait, one time.
	output.Reset()
	j.count("refused webhooks")
	j.end()
	j.end()
	if got := output.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "refused webhooks: 1 in the minute from ") {
		t.Errorf("the journal at the end = %q, want the count that waited", got)
	}
}

// A text of the login form, from a stranger: an email that is the start of a
// false line. No line has a text of the form.
const forgedEmail = "mallory@example.com\r\n2027/01/01 00:00:00 login from 203.0.113.9: ok"

// The journal has each login that arx checked and each logout, with the
// address that arx trusts: the one that the proxy names, and never one that
// another computer names. The SSH tunnel has its name, and no address.
func TestJournalHasTheLoginsAndTheLogout(t *testing.T) {
	s := newSite(t, ip)
	if err := auth.New(s.db).SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}
	events := hear(t)
	arx := NewServer(s.db, s.proxy, "missing.sock", s.jobs).Handler
	visit := func(req *http.Request, peer string, keys ...string) *httptest.ResponseRecorder {
		req.RemoteAddr = peer
		req.Header.Set("X-Real-Ip", "198.51.100.1")
		req.Header["X-Arx-Proxy"] = keys
		rec := httptest.NewRecorder()
		arx.ServeHTTP(rec, req)
		return rec
	}
	const proxy, far = "127.0.0.1:5", "192.0.2.9:5"
	visit(loginRequest(forgedEmail, "Wr0ng-password"), proxy, s.proxy.Secret)
	cookies := visit(loginRequest(email, password), proxy, s.proxy.Secret).Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("the login gave no session")
	}
	visit(loginRequest(email, password), far, "a-wrong-key")
	visit(loginRequest(email, password), proxy) // The SSH tunnel: this server itself, without any key.
	logout := httptest.NewRequest("POST", "/logout", nil)
	logout.AddCookie(cookies[0])
	visit(logout, proxy, s.proxy.Secret)
	// Without a session there is no logout.
	for _, cookie := range []*http.Cookie{cookies[0], {Name: sessionCookie, Value: "a-wrong-session"}} {
		logout = httptest.NewRequest("POST", "/logout", nil)
		logout.AddCookie(cookie)
		visit(logout, proxy, s.proxy.Secret)
	}
	events.want(t, []string{
		"login from 198.51.100.1: wrong email or password, 1 of 5",
		"login from 198.51.100.1: ok, the first good login that arx knows: the admin is new or changed, or arx had no record of logins before its update",
		"login from 192.0.2.9: ok",
		"login from local: ok",
		"logout from 198.51.100.1",
	}, password, "Wr0ng-password", "mallory", "203.0.113.9", cookies[0].Value, s.proxy.Secret, "a-wrong-key")
}

// The attack: logins without an end that arx refuses before it checks a
// password. They need no account, so they make no line each: the journal has
// their count.
func TestJournalCountsTheRefusedLogins(t *testing.T) {
	db := openDB(t)
	if err := auth.New(db).SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}
	events := hear(t)
	server := NewServer(db, nil, "missing.sock", runner.New(db, "missing.sock", "missing"))
	send := func(email, password string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler.ServeHTTP(rec, loginRequest(email, password))
		if rec.Code != status {
			t.Fatalf("login = %d, want %d", rec.Code, status)
		}
	}
	for range 5 {
		send(forgedEmail, "Wr0ng-password", http.StatusUnauthorized)
	}
	want := []string{
		"login from 192.0.2.1: wrong email or password, 1 of 5",
		"login from 192.0.2.1: wrong email or password, 2 of 5",
		"login from 192.0.2.1: wrong email or password, 3 of 5",
		"login from 192.0.2.1: wrong email or password, 4 of 5",
		"login from 192.0.2.1: wrong email or password, 5 of 5",
		"192.0.2.1 is blocked: 5 wrong logins in 15 minutes",
	}
	for range 300 {
		send(forgedEmail, password, http.StatusTooManyRequests)
		// Nobody has an empty email or password: this is no try of a password.
		send(forgedEmail, "", http.StatusUnauthorized)
		send("", "Wr0ng-password", http.StatusUnauthorized)
	}
	events.want(t, want)
	got := events.end(t, server)
	if len(got) != len(want)+1 || !strings.HasPrefix(got[len(want)], "refused logins from blocked addresses: 300 in the minute from 2") {
		t.Errorf("the journal after the end:\n%s\nwant one more line with the count of 300 refused logins", strings.Join(got, "\n"))
	}
	events.want(t, got, password, "Wr0ng-password", "mallory", "203.0.113.9")
}

// The attack: webhooks without an end, with a wrong secret, to an address
// that is not there, or too big. The journal has their count, and never a
// part of them.
func TestJournalCountsTheRefusedWebhooks(t *testing.T) {
	s, hook, secret := hooked(t)
	events := hear(t)
	server := NewServer(s.db, s.proxy, s.socket, s.jobs)
	call := func(path, body string, status int, headers ...string) {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		server.Handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("POST %s = %d, want %d", path, rec.Code, status)
		}
	}
	for range 100 {
		call(hook, forgedEmail, http.StatusNotFound, "Authorization", "Bearer a-wrong-secret\tx", "X-Hub-Signature-256", forgedEmail)
		call("/hooks/1", forgedEmail, http.StatusNotFound)
		call("/hooks/github", forgedEmail, http.StatusNotFound, "X-GitHub-Event", "push")
	}
	call(hook, strings.Repeat("x", hookSize+1), http.StatusNotFound, "Authorization", "Bearer "+secret)
	// A request with the secret is not refused.
	call(hook, "", http.StatusAccepted, "Authorization", "Bearer "+secret)
	events.want(t, nil)
	got := events.end(t, server)
	if len(got) != 1 || !strings.HasPrefix(got[0], "refused webhooks: 301 in the minute from 2") {
		t.Errorf("the journal after the end = %q, want one line with the count of 301 refused webhooks", got)
	}
	events.want(t, got, secret, "a-wrong-secret", "mallory", "203.0.113.9")
}

// The attack: more callers than arx hears at the same time. It refuses them
// before a read, and the journal counts them too.
func TestJournalCountsTheWebhooksWhileArxIsBusy(t *testing.T) {
	db := openDB(t)
	events := hear(t)
	record := new(journal)
	h := newHooks(db, runner.New(db, "missing.sock", "missing"), record)
	for i := range h.slots {
		h.slots[i] = "192.0.2.1"
	}
	for range 3 {
		rec := httptest.NewRecorder()
		h.limit(h.service)(rec, httptest.NewRequest("POST", "/hooks/1", strings.NewReader(forgedEmail)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a webhook while arx is busy = %d, want 503", rec.Code)
		}
	}
	record.end()
	if got := events.all(); len(got) != 1 || !strings.HasPrefix(got[0], "refused webhooks: 3 in the minute from 2") {
		t.Errorf("the journal = %q, want one line with the count of 3 refused webhooks", got)
	}
}

// The lines of the logins go through the journal of the server, as the
// others: the counts of the minute before a login come before its line, and
// do not wait for the end of arx.
func TestJournalWritesTheCountsBeforeALogin(t *testing.T) {
	db := openDB(t)
	events := hear(t)
	server := NewServer(db, nil, "missing.sock", runner.New(db, "missing.sock", "missing"))
	server.record.count("refused webhooks")
	server.record.since = server.record.since.Add(-time.Minute) // A minute later.
	server.Handler.ServeHTTP(httptest.NewRecorder(), loginRequest(email, password))
	if got := events.all(); len(got) != 2 || !strings.HasPrefix(got[0], "refused webhooks: 1 in the minute from 2") || got[1] != "login from 192.0.2.1: wrong email or password, 1 of 5" {
		t.Errorf("the journal = %q, want the count of the minute before, then the login", got)
	}
}

// The journal has each dangerous change of the admin with the address, and
// no change that arx refused. It never has a secret.
func TestJournalHasTheDangerousChanges(t *testing.T) {
	fakeAPI(t)
	s := shop(t)
	s.socket = dockerSocket(t) // The home page asks Docker for its version.
	secret := s.newHook(t, 1)
	events := hear(t)
	post := func(status int, req *http.Request) {
		t.Helper()
		if code, body := s.send(req); code != status {
			t.Fatalf("%s = %d, want %d:\n%s", req.URL, code, status, body)
		}
	}
	project := func(action string) *http.Request {
		return projectPost(url.Values{"action": {action}, "id": {"1"}})
	}
	service := func(id string) *http.Request {
		return form("/services/"+id+"/delete", "action", "delete-service", "id", id)
	}
	save := func(id, name string) *http.Request {
		return projectPost(url.Values{"action": {"service"}, "id": {id}, "project": {"1"}, "name": {name},
			"kind": {"image"}, "source": {"nginx"}, "env": {"KEY=a-variable-value"}})
	}

	post(http.StatusSeeOther, domainRequest("new.example.com"))
	post(http.StatusSeeOther, domainRequest("new.example.com")) // It tries again: no change.
	post(http.StatusUnprocessableEntity, domainRequest("evil.example.com\nx"))
	post(http.StatusSeeOther, domainRequest(""))

	// A new secret takes the place of the old one: who has it can deploy.
	code, page := s.send(form("/services/1/hook"))
	_, shown, _ := strings.Cut(page, "Secret: <code>")
	shown, _, found := strings.Cut(shown, "</code>")
	if code != http.StatusOK || !found || shown == "" {
		t.Fatalf("a new webhook secret = %d, want the page with the secret:\n%s", code, page)
	}
	post(http.StatusNotFound, form("/services/9/hook"))
	post(http.StatusSeeOther, form("/services/1/hook/remove"))
	post(http.StatusUnprocessableEntity, form("/services/9/hook/remove"))

	b := s.browser()
	b.connectApp(t, s.cookie)
	for _, status := range []int{http.StatusOK, http.StatusSeeOther} { // The second time there is no App.
		if rec := b.post("/github/disconnect", "same-origin", s.cookie); rec.Code != status {
			t.Fatalf("disconnect = %d, want %d", rec.Code, status)
		}
	}

	// A service runs what its settings say: a new one and a changed one.
	post(http.StatusSeeOther, save("0", "Api"))
	post(http.StatusSeeOther, save("1", "Web 2"))
	post(http.StatusUnprocessableEntity, save("9", "Web 3"))
	post(http.StatusUnprocessableEntity, save("0", forgedEmail))

	post(http.StatusUnprocessableEntity, project("delete-project")) // It has services.
	post(http.StatusUnprocessableEntity, service("9"))
	post(http.StatusSeeOther, service("1"))
	post(http.StatusSeeOther, service("2"))
	post(http.StatusSeeOther, project("delete-project"))
	post(http.StatusUnprocessableEntity, project("delete-project"))

	events.want(t, []string{
		`192.0.2.1 changed the domain of arx from "" to "new.example.com"`,
		`192.0.2.1 changed the domain of arx from "new.example.com" to ""`,
		`192.0.2.1 made a new webhook secret for the service "Web" of the project "Shop"`,
		`192.0.2.1 removed the webhook of the service "Web" of the project "Shop"`,
		`192.0.2.1 connected the GitHub App "arx-test" of "octocat"`,
		`192.0.2.1 disconnected the GitHub App "arx-test"`,
		`192.0.2.1 added the service "Api" of the project "Shop"`,
		`192.0.2.1 changed the service "Web 2" of the project "Shop"`,
		`192.0.2.1 deleted the service "Web 2" of the project "Shop"`,
		`192.0.2.1 deleted the service "Api" of the project "Shop"`,
		`192.0.2.1 deleted the project "Shop"`,
	}, s.cookie.Value, secret, shown, appKey(), "the-hook-secret", "good-code", "sensitive", "KEY", "a-variable-value", "mallory", "203.0.113.9", s.proxy.Secret)
}

// The home page shows the logins: the admin sees a login from an address
// that is not its own, and an address that tries passwords now.
func TestHomeShowsTheLastLogins(t *testing.T) {
	s := newSite(t, ip)
	s.socket = dockerSocket(t)
	wantText(t, s.home(), `<h2 id="last-logins">Logins</h2>`, "No logins in the last 30 days.", "journalctl -u arx")

	// A login of the admin, and a wrong one of a stranger.
	if err := auth.New(s.db).SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}
	stranger := loginRequest(forgedEmail, "Wr0ng-password")
	stranger.RemoteAddr = "198.51.100.1:5"
	if code, _ := s.send(stranger); code != http.StatusUnauthorized {
		t.Fatalf("a wrong login = %d, want 401", code)
	}
	if code, _ := s.send(loginRequest(email, password)); code != http.StatusSeeOther {
		t.Fatalf("login = %d, want 303", code)
	}
	// A login through the SSH tunnel: it has its name in the place of an
	// address.
	tunnel := loginRequest(email, password)
	tunnel.RemoteAddr = "127.0.0.1:5"
	if code, _ := s.send(tunnel); code != http.StatusSeeOther {
		t.Fatalf("a login through the tunnel = %d, want 303", code)
	}
	// What the tables have goes on the page as text, and the old rows do not.
	const evil = `<script>alert(1)</script>`
	if _, err := s.db.Exec(`INSERT INTO login_successes (ip, at) VALUES (?1, unixepoch() - 86400), ('203.0.113.99', unixepoch() - 31 * 86400);
		INSERT INTO login_failures (ip, at) VALUES ('198.51.100.9', unixepoch() - 901),
			(?1, unixepoch()), (?1, unixepoch()), (?1, unixepoch()), (?1, unixepoch()), (?1, unixepoch())`, evil); err != nil {
		t.Fatal(err)
	}
	body := s.home()
	// The time that the table has, in UTC.
	row := func(state, table, address string) string {
		t.Helper()
		var at int64
		if err := s.db.QueryRow("SELECT max(at) FROM "+table+" WHERE ip = ?", address).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return state + "</span>\n            <span>" + template.HTMLEscapeString(address) + "</span>\n            <span>" + time.Unix(at, 0).UTC().Format("2006-01-02 15:04 UTC") + "</span>"
	}
	wantText(t, body, `<section class="panel" id="logins" data-live aria-labelledby="last-logins">`,
		row(`<span class="state good">Good`, "login_successes", "192.0.2.1"),
		row(`<span class="state good">Good`, "login_successes", auth.Local), "The name <code>local</code> is the SSH tunnel.",
		row(`<span class="state pending">1 wrong`, "login_failures", "198.51.100.1"),
		row(`<span class="state bad">Blocked`, "login_failures", evil),
		row(`<span class="state good">Good`, "login_successes", evil))
	for _, text := range []string{evil, "203.0.113.99", "198.51.100.9", "No logins", "mallory", "203.0.113.9:", password, "Wr0ng-password", s.cookie.Value} {
		if strings.Contains(body, text) {
			t.Errorf("the page has %q:\n%s", text, body)
		}
	}

	if _, err := s.db.Exec("DROP TABLE login_failures"); err != nil {
		t.Fatal(err)
	}
	if code, body := s.get("/"); code != http.StatusInternalServerError || strings.Contains(body, "login_failures") {
		t.Errorf("the home page without the table = %d %q, want 500 without details", code, body)
	}
}
