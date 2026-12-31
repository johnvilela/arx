package proxy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"arx/src/storage"
)

const (
	ip     = "203.0.113.7"
	domain = "arx.example.com"
	target = "http://127.0.0.1:8080"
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

func newDashboard(t *testing.T, db *sql.DB, dir, ip string) *Dashboard {
	t.Helper()
	d, err := New(t.Context(), db, dir, ip, target)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

type router struct {
	Rule, Service string
	Priority      int
	EntryPoints   []string
	Middlewares   []string
	TLS           *struct{ CertResolver string }
}

type routes struct {
	HTTP struct {
		Routers     map[string]router
		Middlewares map[string]struct {
			Headers struct{ StsSeconds int }
		}
		Services map[string]struct {
			LoadBalancer struct{ Servers []struct{ URL string } }
		}
	}
	TLS struct {
		Stores map[string]struct {
			DefaultGeneratedCert struct {
				Resolver string
				Domain   struct{ Main string }
			}
		}
	}
}

// rules returns the content of the file, and its routers by rule.
func rules(t *testing.T, dir string) (routes, map[string]router) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, "dashboard.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file routes
	if err := json.Unmarshal(content, &file); err != nil {
		t.Fatal(err)
	}
	byRule := map[string]router{}
	for _, r := range file.HTTP.Routers {
		byRule[r.Rule] = r
	}
	return file, byRule
}

func TestRoutesHaveTheIPAndTheDomain(t *testing.T) {
	dir := t.TempDir()
	d := newDashboard(t, openDB(t), dir, ip)
	if _, got := rules(t, dir); len(got) != 1 {
		t.Errorf("routers = %v, want only the IP address", got)
	}
	if err := d.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}

	file, got := rules(t, dir)
	byIP, byDomain := got["Host(`203.0.113.7`)"], got["Host(`arx.example.com`)"]
	if len(got) != 2 || byIP.TLS == nil || byIP.TLS.CertResolver != "" || strings.Join(byIP.Middlewares, " ") != "arx-proxy" {
		t.Errorf("routers = %v, want the IP address with the default certificate and without HSTS", got)
	}
	if byDomain.TLS == nil || byDomain.TLS.CertResolver != "domain" || strings.Join(byDomain.Middlewares, " ") != "arx-proxy hsts" {
		t.Errorf("router of the domain = %v, want its own certificate and HSTS", byDomain)
	}
	for _, r := range got {
		if r.Priority != 1000 || r.Service != "arx" || strings.Join(r.EntryPoints, " ") != "websecure" {
			t.Errorf("router = %v, want arx, only over HTTPS", r)
		}
	}
	if file.HTTP.Middlewares["hsts"].Headers.StsSeconds != 31536000 {
		t.Errorf("middlewares = %v, want HSTS for one year", file.HTTP.Middlewares)
	}
	if servers := file.HTTP.Services["arx"].LoadBalancer.Servers; len(servers) != 1 || servers[0].URL != target {
		t.Errorf("servers = %v, want %s", servers, target)
	}
	cert := file.TLS.Stores["default"].DefaultGeneratedCert
	if cert.Resolver != "ip" || cert.Domain.Main != ip {
		t.Errorf("default certificate = %v, want one for the IP address", cert)
	}
}

func TestRoutesWithoutAnIP(t *testing.T) {
	dir := t.TempDir()
	d := newDashboard(t, openDB(t), dir, "")
	for _, name := range []string{domain, ""} {
		if err := d.SetDomain(t.Context(), name); err != nil {
			t.Fatal(err)
		}
		if name == "" {
			break
		}
		if file, got := rules(t, dir); len(got) != 1 || len(file.TLS.Stores) != 0 {
			t.Errorf("file = %v, want only the domain", file)
		}
	}
	// Traefik must not serve the domain after its removal.
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Errorf("files = %v, %v, want none", files, err)
	}
}

// Traefik refuses a file with an empty part, such as "tls":{}, and then it
// follows no change of any route file.
func TestNoPartOfTheRoutesIsEmpty(t *testing.T) {
	for _, tc := range []struct{ ip, domain, want string }{
		{ip, "", "http tls"}, {ip, domain, "http tls"}, {"", domain, "http"},
	} {
		dir := t.TempDir()
		if err := newDashboard(t, openDB(t), dir, tc.ip).SetDomain(t.Context(), tc.domain); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(dir, "dashboard.yml"))
		if err != nil {
			t.Fatal(err)
		}
		var parts map[string]map[string]map[string]any
		if err := json.Unmarshal(content, &parts); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(slices.Sorted(maps.Keys(parts)), " "); got != tc.want {
			t.Errorf("IP %q, domain %q: the file has the parts %q, want %q", tc.ip, tc.domain, got, tc.want)
		}
		for name, part := range parts {
			for inner, values := range part {
				if len(values) == 0 {
					t.Errorf("IP %q, domain %q: %s.%s is empty", tc.ip, tc.domain, name, inner)
				}
			}
		}
	}
}

func TestRemoveDeletesTheRoutes(t *testing.T) {
	dir := t.TempDir()
	newDashboard(t, openDB(t), dir, ip)
	for range 2 { // The second time, there is no file.
		if err := Remove(dir); err != nil {
			t.Fatal(err)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Errorf("files = %v, %v, want none", files, err)
		}
	}
	// A folder with a file in the place of the routes: the removal fails.
	if err := os.MkdirAll(filepath.Join(dir, "dashboard.yml", "file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir); err == nil {
		t.Error("want an error")
	}
}

func TestDomainSurvivesARestart(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	if err := newDashboard(t, db, dir, ip).SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	d := newDashboard(t, db, dir, ip)
	if got, err := d.Domain(t.Context()); got != domain || err != nil {
		t.Errorf("Domain = %q, %v, want %s", got, err, domain)
	}
	if _, got := rules(t, dir); len(got) != 2 {
		t.Errorf("routers = %v, want the IP address and the domain", got)
	}
}

// Traefik tries a failed certificate again only when the file changes.
func TestEachWriteIsDifferent(t *testing.T) {
	dir := t.TempDir()
	d := newDashboard(t, openDB(t), dir, ip)
	seen := map[string]bool{}
	for range 3 {
		if err := d.SetDomain(t.Context(), domain); err != nil {
			t.Fatal(err)
		}
		content, _ := os.ReadFile(filepath.Join(dir, "dashboard.yml"))
		seen[string(content)] = true
	}
	if len(seen) != 3 {
		t.Errorf("%d different files, want 3", len(seen))
	}
}

func TestOnlyTheGroupCanReadTheRoutes(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077)) // The same as in arx.service.
	dir := t.TempDir()
	newDashboard(t, openDB(t), dir, ip)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v, %v, want one", files, err)
	}
	if info, err := files[0].Info(); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("file = %v, %v, want the permissions 640", info, err)
	}
}

func TestCheckDomain(t *testing.T) {
	label := strings.Repeat("a", 63)
	for _, name := range []string{"example.com", domain, "a-b.c1.io", "xn--caf-dma.example", label + ".com", "1.example.com"} {
		if err := CheckDomain(name); err != nil {
			t.Errorf("CheckDomain(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{
		"", "localhost", "203.0.113.7", "2001:db8::1", "a.1", "Example.com", "example.com.", ".example.com", "a..com",
		"-a.com", "a-.com", "a.com-", "a_b.com", "*.example.com", "caf\u00e9.com", "a.com:80", "https://a.com", "a.com/", "a b.com",
		"a.com\n", "a.com`) || Host(`b.com", "a.com`", label + "a.com", strings.Repeat("abcdefg.", 32) + "com",
	} {
		if err := CheckDomain(name); err == nil {
			t.Errorf("CheckDomain(%q) = nil, want an error", name)
		}
	}
}

func TestSetDomainRefusesABadName(t *testing.T) {
	dir := t.TempDir()
	d := newDashboard(t, openDB(t), dir, ip)
	if err := d.SetDomain(t.Context(), "a.com`) || Host(`b.com"); err == nil {
		t.Error("want an error")
	}
	if _, got := rules(t, dir); len(got) != 1 {
		t.Errorf("routers = %v, want no change", got)
	}
}

func TestNewRefusesABadIP(t *testing.T) {
	for _, bad := range []string{"x", "2001:db8::1", "1.2.3.4`)"} {
		if _, err := New(t.Context(), openDB(t), t.TempDir(), bad, target); err == nil {
			t.Errorf("New with the IP address %q = nil, want an error", bad)
		}
	}
}

func TestFailureKeepsTheDatabaseAndTheFileEqual(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	d := newDashboard(t, db, dir, ip)
	if err := d.SetDomain(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if err := d.SetDomain(t.Context(), "new.example.com"); err == nil {
			t.Error("want an error")
		}
		if got, err := d.Domain(t.Context()); got != domain || err != nil {
			t.Errorf("Domain = %q, %v, want the old one", got, err)
		}
		if _, got := rules(t, dir); got["Host(`arx.example.com`)"].Rule == "" || len(got) != 2 {
			t.Errorf("routers = %v, want the old domain", got)
		}
	}

	// A folder in the place of the temporary file: the write fails.
	block := filepath.Join(dir, "dashboard.yml.tmp")
	if err := os.Mkdir(block, 0o700); err != nil {
		t.Fatal(err)
	}
	check()
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec("CREATE TRIGGER a BEFORE UPDATE ON settings BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
		t.Fatal(err)
	}
	check()
}

// Another server can answer at a name that arx left, and a browser sends it
// what it keeps for the name. The caller ends that in the transaction that
// saves the domain: the two are one change.
func TestMoveDomainCallsLeftWhenArxLeavesAName(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	d := newDashboard(t, db, dir, ip)
	var calls int
	var failure error
	left := func(tx *sql.Tx) error {
		calls++
		if _, err := tx.Exec("INSERT INTO settings (name, value) VALUES ('left', '') ON CONFLICT (name) DO UPDATE SET value = value || 'x'"); err != nil {
			t.Fatal(err)
		}
		return failure
	}
	// move wants the domain and the calls of left after the change, and what
	// left wrote for each call that the database kept.
	move := func(name string, moved bool, domain string, kept int) {
		t.Helper()
		if err := d.MoveDomain(t.Context(), name, left); (err == nil) != moved {
			t.Errorf("MoveDomain(%q) = %v, want moved: %t", name, err, moved)
		}
		var got, written string
		if err := db.QueryRow("SELECT (SELECT value FROM settings WHERE name = 'domain'), coalesce((SELECT 'x' || value FROM settings WHERE name = 'left'), '')").Scan(&got, &written); err != nil {
			t.Fatal(err)
		}
		if got != domain || len(written) != kept {
			t.Errorf("after MoveDomain(%q): domain = %q, left wrote %d times, want %q and %d", name, got, len(written), domain, kept)
		}
		if _, routers := rules(t, dir); (routers["Host(`"+domain+"`)"].Rule != "") != (domain != "") || len(routers) != 1+min(len(domain), 1) {
			t.Errorf("after MoveDomain(%q): routers = %v, want the domain %q", name, routers, domain)
		}
	}
	// arx leaves no name: the first one, and the same one again.
	move(domain, true, domain, 0)
	move(domain, true, domain, 0)
	// A change that arx refuses or cannot make leaves no name.
	if _, err := db.Exec("INSERT INTO origins VALUES ('app.example.com', 0)"); err != nil {
		t.Fatal(err)
	}
	move("app.example.com", false, domain, 0)
	move("a.com`) || Host(`b.com", false, domain, 0)
	block := filepath.Join(dir, "dashboard.yml.tmp")
	if err := os.Mkdir(block, 0o700); err != nil {
		t.Fatal(err)
	}
	move("new.example.com", false, domain, 0)
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Errorf("left ran %d times for a name that arx did not leave", calls)
	}
	// left fails: arx keeps the name, and the database keeps nothing of left.
	failure = errors.New("full")
	move("new.example.com", false, domain, 0)
	move("", false, domain, 0)
	// arx leaves a name for another one, then for none.
	failure = nil
	move("new.example.com", true, "new.example.com", 1)
	move("", true, "", 2)
	if calls != 4 {
		t.Errorf("left ran %d times, want 4", calls)
	}
}

func TestErrorsOfTheDatabase(t *testing.T) {
	db := openDB(t)
	d := newDashboard(t, db, t.TempDir(), ip)
	db.Close()
	if err := d.SetDomain(t.Context(), domain); err == nil {
		t.Error("SetDomain: want an error")
	}
	dir := t.TempDir()
	if _, err := New(t.Context(), db, dir, ip, target); err == nil {
		t.Error("New: want an error")
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Error("New changed the routes without the domain from the database")
	}
}
