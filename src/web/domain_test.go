package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/proxy"
	"arx/src/runner"
)

const (
	ip     = "203.0.113.7"
	domain = "arx.example.com"
)

// The names that the DNS server of the tests knows.
var addresses = map[string][]string{
	domain:                {ip},
	"new.example.com":     {ip},
	"cdn.example.com":     {"198.51.100.1", "2001:db8::1"},
	"waiting.example.org": {ip},
}

// TestMain starts a DNS server and a proxy on this computer. The certificate
// of the proxy is valid for *.example.com and is the only one that Go trusts.
func TestMain(m *testing.M) {
	dns, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	go answerDNS(dns)
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp", dns.LocalAddr().String())
	}}

	traefik := httptest.NewUnstartedServer(nil)
	traefik.Config.ErrorLog = log.New(new(strings.Builder), "", 0)
	traefik.StartTLS()
	proxyAddress = traefik.Listener.Addr().String()
	folder, err := os.MkdirTemp("", "arx")
	if err != nil {
		log.Fatal(err)
	}
	roots := filepath.Join(folder, "roots.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: traefik.Certificate().Raw}
	if err := os.WriteFile(roots, pem.EncodeToMemory(block), 0o600); err != nil {
		log.Fatal(err)
	}
	os.Setenv("SSL_CERT_FILE", roots)
	os.Setenv("SSL_CERT_DIR", folder)
	code := m.Run()
	os.RemoveAll(folder)
	os.Exit(code)
}

// answerDNS knows only the records A and AAAA.
func answerDNS(conn net.PacketConn) {
	for {
		buffer := make([]byte, 512)
		n, client, err := conn.ReadFrom(buffer)
		if err != nil {
			return
		}
		var labels []string
		end := 12 // The size of the header.
		for buffer[end] != 0 {
			next := end + 1 + int(buffer[end])
			labels = append(labels, string(buffer[end+1:next]))
			end = next
		}
		name, kind := strings.Join(labels, "."), binary.BigEndian.Uint16(buffer[end+1:])
		answer := buffer[:min(n, end+5)]
		clear(answer[4:12])
		answer[2], answer[3], answer[5] = 0x81, 0x80, 1
		switch known, ok := addresses[name]; {
		case name == "broken.example.com":
			answer[3] |= 2 // The server failed.
		case !ok:
			answer[3] |= 3 // The name does not exist.
		default:
			for _, text := range known {
				address := netip.MustParseAddr(text)
				if address.Is4() != (kind == 1) {
					continue
				}
				answer[7]++
				answer = append(answer, 0xc0, 12, 0, byte(kind), 0, 1, 0, 0, 0, 0, 0, byte(address.BitLen()/8))
				answer = append(answer, address.AsSlice()...)
			}
		}
		conn.WriteTo(answer, client)
	}
}

// site is arx with a proxy and a session.
type site struct {
	db     *sql.DB
	proxy  *proxy.Dashboard
	jobs   *runner.Runner
	cookie *http.Cookie
	dir    string // The folder of the routes.
	logs   string // The folder of the output of the jobs.
	socket string
	host   string // The name of arx in a browser test. Empty: the one of the test server.
}

func newSite(t *testing.T, ip string) *site {
	t.Helper()
	db, dir := openDB(t), t.TempDir()
	dashboard, err := proxy.New(t.Context(), db, dir, ip, "http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	// These tests start after login. Seed a real session without hashing
	// the password twice per case. Login tests exercise the complete flow.
	token := rand.Text()
	hash := sha256.Sum256([]byte(token))
	if _, err := db.Exec("INSERT INTO sessions(token,expires_at) VALUES (?,unixepoch()+3600)", hash[:]); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(t.TempDir(), "logs")
	jobs := runner.New(db, "/missing/docker.sock", logs)
	jobs.Proxy = dashboard
	return &site{db: db, proxy: dashboard, jobs: jobs, cookie: &http.Cookie{Name: sessionCookie, Value: token}, dir: dir, logs: logs}
}

func (s *site) send(req *http.Request) (int, string) {
	req.AddCookie(s.cookie)
	rec := httptest.NewRecorder()
	NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (s *site) home() string {
	_, body := s.send(httptest.NewRequest("GET", "/", nil))
	return body
}

func domainRequest(name string) *http.Request {
	req := httptest.NewRequest("POST", "/domain", strings.NewReader(url.Values{"domain": {name}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func (s *site) wantDomain(t *testing.T, want string) {
	t.Helper()
	if got, err := s.proxy.Domain(t.Context()); got != want || err != nil {
		t.Errorf("domain = %q, %v, want %q", got, err, want)
	}
}

func wantText(t *testing.T, body string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(body, text) {
			t.Errorf("the page does not contain %q:\n%s", text, body)
		}
	}
}

func TestWithoutAProxyThereIsNoDomain(t *testing.T) {
	s := newSite(t, ip)
	s.proxy = nil
	if body := s.home(); strings.Contains(body, "/domain") {
		t.Error("the page has the form of the domain")
	}
	if code, _ := s.send(domainRequest(domain)); code != http.StatusNotFound {
		t.Errorf("POST /domain = %d, want 404", code)
	}
}

func TestSetAndRemoveTheDomain(t *testing.T) {
	s := newSite(t, ip)
	body := s.home()
	wantText(t, body, `href="https://203.0.113.7"`, `action="/domain"`)
	if strings.Contains(body, "Remove") || strings.Contains(body, "Try again") {
		t.Error("the page has the buttons of a domain that does not exist")
	}

	if code, body := s.send(domainRequest(" Arx.Example.com ")); code != http.StatusSeeOther {
		t.Fatalf("save = %d, want 303:\n%s", code, body)
	}
	s.wantDomain(t, domain)
	body = s.home()
	wantText(t, body, `href="https://203.0.113.7"`, `href="https://arx.example.com"`, "HTTPS works", "Remove")
	if strings.Contains(body, "Try again") {
		t.Error("the page has the button to try again, but HTTPS works")
	}

	if code, _ := s.send(domainRequest("")); code != http.StatusSeeOther {
		t.Errorf("remove = %d, want 303", code)
	}
	s.wantDomain(t, "")
}

func TestDomainWithAProblemIsNotSaved(t *testing.T) {
	s := newSite(t, ip)
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	for name, message := range map[string]string{
		`"><script>`:            "write only the name of the domain",
		"https://a.example.com": "write only the name of the domain",
		"203.0.113.7":           "write only the name of the domain",
		"missing.example.com":   "missing.example.com has no address. Create a DNS record of type A with the value 203.0.113.7",
		"broken.example.com":    "The DNS servers of broken.example.com did not answer",
	} {
		code, body := s.send(domainRequest(name))
		if code != http.StatusUnprocessableEntity {
			t.Errorf("%q = %d, want 422", name, code)
		}
		wantText(t, body, message, `role="alert"`)
		if strings.Contains(body, "<script>") {
			t.Error("the page contains the script from the request")
		}
		s.wantDomain(t, domain)
	}
}

func TestDomainWithAnotherAddressShowsAHint(t *testing.T) {
	s := newSite(t, ip)
	addresses := "198.51.100.1, 2001:db8::1"
	if code, _ := s.send(domainRequest("cdn.example.com")); code != http.StatusSeeOther {
		t.Errorf("save = %d, want 303", code)
	}
	// HTTPS works, so the other address is a proxy: there is no problem.
	if body := s.home(); strings.Contains(body, addresses) {
		t.Error("the page shows a hint, but HTTPS works")
	}
	defer func(old string) { proxyAddress = old }(proxyAddress)
	proxyAddress = "127.0.0.1:1"
	wantText(t, s.home(), "cdn.example.com points to "+addresses+", and this server is 203.0.113.7", "Cloudflare")
}

func TestHTTPSIsNotReady(t *testing.T) {
	s := newSite(t, ip)
	// The certificate of the proxy is not valid for this name.
	if code, _ := s.send(domainRequest("waiting.example.org")); code != http.StatusSeeOther {
		t.Errorf("save = %d, want 303", code)
	}
	body := s.home()
	wantText(t, body, "Not ready", "80 and 443", "systemctl restart arx-proxy", `value="waiting.example.org">Try again`)
	if strings.Contains(body, "HTTPS works") || strings.Contains(body, "points to") {
		t.Errorf("the page is wrong about a domain that waits for its certificate:\n%s", body)
	}

	// The record was deleted after the save.
	if err := s.proxy.SetDomain(t.Context(), "missing.example.org"); err != nil {
		t.Fatal(err)
	}
	wantText(t, s.home(), "missing.example.org has no address")
}

func TestASilentProxyDoesNotStopThePage(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer func(old string) { proxyAddress = old }(proxyAddress)
	proxyAddress = ln.Addr().String()
	s := newSite(t, ip)
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	wantText(t, s.home(), "Not ready")
}

func TestServerWithoutAPublicIP(t *testing.T) {
	s := newSite(t, "")
	if body := s.home(); strings.Contains(body, `class="addresses"`) {
		t.Error("the page has an address that does not exist")
	}
	_, body := s.send(domainRequest("missing.example.com"))
	wantText(t, body, "Create a DNS record of type A with the public IPv4 address of this server")

	// arx cannot know if the address is correct.
	if err := s.proxy.SetDomain(t.Context(), "waiting.example.org"); err != nil {
		t.Fatal(err)
	}
	if body := s.home(); strings.Contains(body, "points to") {
		t.Error("the page compares the address with an unknown one")
	}
}

// Without this, the admin loses the page that shows the result.
func TestDomainCannotChangeFromItself(t *testing.T) {
	s := newSite(t, ip)
	if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	// A browser can write the name with a port or with a last dot. The name
	// is the same: the proxy sends it to arx, and the session is at the domain.
	for _, host := range []string{domain, domain + ":8443", domain + ".", domain + ".:443", "ARX.Example.com"} {
		home := httptest.NewRequest("GET", "/", nil)
		home.Host = host
		_, body := s.send(home)
		wantText(t, body, "To change or remove the domain, open arx at", "https://203.0.113.7")
		if strings.Contains(body, `action="/domain"`) {
			t.Errorf("host %q: the page has the form of the domain", host)
		}
		for _, name := range []string{"", "new.example.com"} {
			change := domainRequest(name)
			change.Host = host
			if code, _ := s.send(change); code != http.StatusConflict {
				t.Errorf("host %q: change to %q = %d, want 409", host, name, code)
			}
			s.wantDomain(t, domain)
		}
	}
	// Another name that has the domain in it is another address.
	for _, host := range []string{"sub." + domain, domain + ".evil.example", "x" + domain, ip} {
		home := httptest.NewRequest("GET", "/", nil)
		home.Host = host
		_, body := s.send(home)
		wantText(t, body, `action="/domain"`)
	}
}

// A browser keeps the session cookie for a name, and sends it to the server
// that answers at the name after arx left it. So the sessions end when arx
// leaves a domain. The session that makes the change stays: its browser is
// at another address, because arx refuses the change at the domain itself.
func TestLeavingADomainEndsTheOtherSessions(t *testing.T) {
	s := newSite(t, ip)
	// A service used this name: arx refuses it.
	if _, err := s.db.Exec("INSERT INTO origins VALUES ('waiting.example.org', 0)"); err != nil {
		t.Fatal(err)
	}
	opens := func(cookie *http.Cookie) bool { return s.browser().get("/projects", cookie).Code == http.StatusOK }
	// The first domain: arx leaves no name.
	other := s.otherSession(t)
	if code, _ := s.send(domainRequest(domain)); code != http.StatusSeeOther || !opens(other) {
		t.Fatalf("the first domain = %d, want 303 and a session that stays", code)
	}
	for _, next := range []string{"new.example.com", ""} { // arx moves, then arx has no domain.
		old, err := s.proxy.Domain(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		other := s.otherSession(t) // The admin logged in at the old domain.
		// A change that arx refuses and the same domain again end nothing.
		atDomain := domainRequest(next)
		atDomain.Host = old
		if code, _ := s.send(atDomain); code != http.StatusConflict {
			t.Errorf("%q to %q at the domain itself = %d, want 409", old, next, code)
		}
		for name, status := range map[string]int{"x": 422, "missing.example.com": 422, "waiting.example.org": 422, old: 303} {
			if code, _ := s.send(domainRequest(name)); code != status {
				t.Errorf("%q to %q = %d, want %d", old, name, code, status)
			}
			s.wantDomain(t, old)
		}
		if !opens(other) {
			t.Errorf("%q: a session ended, but arx did not leave the domain", old)
		}
		// arx cannot end the sessions: it keeps the domain.
		if _, err := s.db.Exec("CREATE TRIGGER full BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
			t.Fatal(err)
		}
		if code, body := s.send(domainRequest(next)); code != http.StatusInternalServerError || body != "internal error\n" {
			t.Errorf("%q to %q without the end of the sessions = %d %q, want 500 without details", old, next, code, body)
		}
		s.wantDomain(t, old)
		if _, err := s.db.Exec("DROP TRIGGER full"); err != nil {
			t.Fatal(err)
		}

		if code, body := s.send(domainRequest(next)); code != http.StatusSeeOther {
			t.Fatalf("%q to %q = %d, want 303:\n%s", old, next, code, body)
		}
		s.wantDomain(t, next)
		if opens(other) {
			t.Errorf("a session from %q still opens arx after arx left the domain for %q", old, next)
		}
		if !opens(s.cookie) {
			t.Errorf("%q to %q ended the session that made the change", old, next)
		}
	}
}

func TestDomainFormIsProtected(t *testing.T) {
	s := newSite(t, ip)
	other := domainRequest(domain)
	other.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ := s.send(other); code != http.StatusForbidden {
		t.Errorf("from another site = %d, want 403", code)
	}
	if code, _ := s.send(domainRequest(strings.Repeat("a", 1<<20))); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a big form = %d, want 413", code)
	}
	s.cookie = &http.Cookie{Name: sessionCookie, Value: "x"}
	if code, _ := s.send(domainRequest(domain)); code != http.StatusSeeOther {
		t.Errorf("without a session = %d, want 303", code)
	}
	s.wantDomain(t, "")
}

func TestDomainErrorsAreHidden(t *testing.T) {
	s := newSite(t, ip)
	if err := os.RemoveAll(s.dir); err != nil {
		t.Fatal(err)
	}
	check := func(req *http.Request) {
		t.Helper()
		if code, body := s.send(req); code != http.StatusInternalServerError || body != "internal error\n" {
			t.Errorf("%s %s = %d %q, want 500 without details", req.Method, req.URL, code, body)
		}
	}
	check(domainRequest(domain))
	s.wantDomain(t, "")

	// The session is valid, but arx cannot read the domain.
	if _, err := s.db.Exec("DROP TABLE settings"); err != nil {
		t.Fatal(err)
	}
	check(httptest.NewRequest("GET", "/", nil))
	check(domainRequest(domain))
}
