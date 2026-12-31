package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/proxy"
)

func TestServiceDomains(t *testing.T) {
	s := shop(t)
	for _, name := range []string{"new.example.com.", ip, "missing.example.com", "a.example.com`) || Host(`b.example.com"} {
		saveService(t, s, 422, "1", "domain", name, "ports", "8081:80")
	}
	saveService(t, s, 422, "1", "domain", domain)
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	saveService(t, s, 422, "1", "domain", "  ARX.example.com ", "ports", "8081:80")
	saveService(t, s, 303, "1", "domain", " NEW.example.com ", "ports", "8081:80")
	_, page := s.get("/services/1")
	wantText(t, page, `name="domain"`, `value="new.example.com"`)
	saveService(t, s, 422, "0", "name", "api", "domain", "new.example.com", "ports", "8082:80")
	saveService(t, s, 422, "0", "name", "api", "ports", "8081:90")
	if err := s.proxy.SetDomain(t.Context(), "new.example.com"); err == nil {
		t.Fatal("dashboard took a service domain")
	}
	if code, _ := s.send(domainRequest("new.example.com")); code != 422 {
		t.Fatal(code)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "services.yml")); !os.IsNotExist(err) {
		t.Fatal("draft published")
	}
	s.proxy = nil
	s.jobs.Proxy = nil
	answer, _ := saveService(t, s, 422, "1", "domain", domain, "ports", "8081:80")
	wantText(t, answer, "A public domain needs the arx proxy.")
}

// The record of a domain can go away, and the DNS servers can fail: the
// service keeps its domain, and the admin can still save its other settings.
// arx asks the DNS servers only for a name that the service does not have.
func TestServiceKeepsItsDomainWithoutDNS(t *testing.T) {
	s := shop(t)
	for gone, problem := range map[string]string{
		"missing.example.com": "missing.example.com has no address",
		"broken.example.com":  "The DNS servers of broken.example.com did not answer",
	} {
		if _, err := s.db.Exec("UPDATE services SET domain = ? WHERE id = 1", gone); err != nil {
			t.Fatal(err)
		}
		_, list := saveService(t, s, 303, "1", "ports", "8081:80", "memory", "64", "domain", " "+strings.ToUpper(gone)+" ")
		wantText(t, list, "max 64 MB")
		_, page := s.get("/services/1")
		wantText(t, page, `name="domain" placeholder="app.example.com" value="`+gone+`"`)
		// Another name without a record is still a problem, for this service
		// and for a new one. So is the name of this service for a new one.
		for _, id := range []string{"1", "0"} {
			answer, _ := saveService(t, s, 422, id, "name", "Api"+id, "ports", "809"+id+":80", "domain", "missing.example.org")
			wantText(t, answer, "missing.example.org has no address")
		}
		answer, _ := saveService(t, s, 422, "0", "name", "Api", "ports", "8090:80", "domain", gone)
		wantText(t, answer, problem)
	}
}

// A browser keeps what it got from a name after the name moves: the session
// cookie of the admin, a service worker, a cache. A name that arx used never
// goes to a service, and a name that a service used never goes to arx.
func TestKeepOriginsSeparate(t *testing.T) {
	s := shop(t)
	for _, name := range []string{domain, ""} {
		if err := s.proxy.SetDomain(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	saveService(t, s, 422, "1", "ports", "8081:80", "domain", domain)
	saveService(t, s, 303, "1", "ports", "8081:80", "domain", "new.example.com")
	saveService(t, s, 303, "1", "ports", "8081:80")
	if err := s.proxy.SetDomain(t.Context(), "new.example.com"); err == nil {
		t.Fatal("used an application origin for the dashboard")
	}
	if !strings.HasPrefix(sessionCookie, "__Host-") {
		t.Fatal("sibling domain can set an Arx cookie")
	}
}

// The forms refuse a name of the other side in every spelling, also after
// arx moved to another name, and after the service left the name or went away.
func TestFormsKeepOriginsSeparate(t *testing.T) {
	s := shop(t)
	s.socket = dockerSocket(t) // The home page shows a refusal.
	// arx moves from its first name to another one.
	for _, name := range []string{domain, "cdn.example.com"} {
		if code, body := s.send(domainRequest(name)); code != http.StatusSeeOther {
			t.Fatalf("arx takes %s = %d, want 303:\n%s", name, code, body)
		}
	}
	const forService = "arx uses or used this domain. A browser that knows the name keeps the session of the admin for it: use another domain for the service."
	for _, name := range []string{domain, "  ARX.example.com ", "cdn.example.com", " CDN.Example.Com"} {
		for _, id := range []string{"0", "1"} { // A new service and an edit.
			answer, list := saveService(t, s, 422, id, "name", "Api"+id, "ports", "809"+id+":80", "domain", name)
			wantText(t, answer, forService)
			if strings.Contains(list, "Api"+id) || strings.Contains(list, strings.ToLower(strings.TrimSpace(name))) {
				t.Errorf("%q: the refused service is in the list:\n%s", name, list)
			}
		}
	}
	saveService(t, s, 303, "1", "ports", "8081:80", "domain", "new.example.com")
	// An edit that keeps its own name is no move.
	saveService(t, s, 303, "1", "name", "Renamed", "ports", "8081:80", "domain", " NEW.example.com ")
	saveService(t, s, 303, "0", "name", "Api", "ports", "8082:80", "domain", "waiting.example.org")
	const forArx = "A service uses or used this domain. A browser that knows the name keeps the data of that service: use another domain for arx."
	refused := func(names ...string) {
		t.Helper()
		for _, name := range names {
			if err := s.proxy.SetDomain(t.Context(), strings.ToLower(strings.TrimSpace(name))); err != proxy.ErrDomainTaken {
				t.Errorf("SetDomain(%q) = %v, want the refusal", name, err)
			}
			code, body := s.send(domainRequest(name))
			if code != http.StatusUnprocessableEntity {
				t.Errorf("arx takes %q = %d, want 422", name, code)
			}
			wantText(t, body, forArx, `role="alert"`)
			s.wantDomain(t, "cdn.example.com")
		}
	}
	refused("new.example.com", " NEW.example.com ", "waiting.example.org")
	// The first service leaves its name, and the second one goes away.
	saveService(t, s, 303, "1", "name", "Renamed", "ports", "8081:80")
	if code, body := s.send(projectPost(url.Values{"action": {"delete-service"}, "id": {"2"}})); code != http.StatusSeeOther {
		t.Fatalf("delete = %d, want 303:\n%s", code, body)
	}
	refused("new.example.com", " NEW.example.com ", "waiting.example.org", "Waiting.Example.Org ")
	// The same side again is no move: arx goes back to its first name, and a
	// new service takes the name that another one left.
	if code, body := s.send(domainRequest(domain)); code != http.StatusSeeOther {
		t.Errorf("arx takes its first name again = %d, want 303:\n%s", code, body)
	}
	s.wantDomain(t, domain)
	_, list := saveService(t, s, 303, "0", "name", "Blog", "ports", "8083:80", "domain", "new.example.com")
	wantText(t, list, "Blog")
}

// The proxy has the route of a service until the file changes. When the file
// cannot change, an edit must not free the name or the port in the database:
// the next service on the port would get the visitors of the name.
func TestKeepRouteWhenFileFails(t *testing.T) {
	s := shop(t)
	saveService(t, s, 303, "1", "ports", "8081:80", "domain", domain)
	if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	if err := s.proxy.Publish(t.Context(), 1, true); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.dir, "services.yml")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(file, "blocked"), 0700); err != nil {
		t.Fatal(err)
	}
	said := capture(t)
	saveService(t, s, 500, "1", "ports", "8081:80")
	var name string
	if err := s.db.QueryRow("SELECT domain FROM services").Scan(&name); err != nil || name != domain {
		t.Fatal("released a name still in use", err)
	}
	// The same for every edit that changes the route: a new port, a new name.
	row := func(want string) {
		t.Helper()
		var got string
		if err := s.db.QueryRow("SELECT name||' '||domain||' '||ports||' '||published||' '||state FROM services WHERE id=1").Scan(&got); err != nil || got != want {
			t.Errorf("service = %q, %v, want %q", got, err, want)
		}
	}
	for _, edit := range [][]string{{"ports", "8081:80"}, {"ports", "8090:80", "domain", domain}, {"ports", "8081:80", "domain", "new.example.com"}} {
		said.Reset()
		answer, _ := saveService(t, s, 500, "1", append(edit, "name", "Edited")...)
		if answer != "internal error\n" || !strings.Contains(said.String(), "services.yml") {
			t.Errorf("%v: the answer %q, the log %q, want the reason in the log only", edit, answer, said)
		}
		row("Web " + domain + " 8081:80 1 Deployed")
	}
	// So no other service gets the port, and the name that the service did
	// not get has no side: arx can take it.
	saveService(t, s, 422, "0", "name", "Other", "ports", "8081:90")
	if err := s.proxy.SetDomain(t.Context(), "new.example.com"); err != nil {
		t.Errorf("arx takes a name that no service got: %v", err)
	}
	// The file works again: the edit stays, and the route is not there.
	if err := os.RemoveAll(file); err != nil {
		t.Fatal(err)
	}
	saveService(t, s, 303, "1", "ports", "8081:80")
	row("Web  8081:80 0 Changed")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the route is still there: %v", err)
	}
}
