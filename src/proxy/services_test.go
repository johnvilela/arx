package proxy

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestServiceRoutes(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	ctx := t.Context()
	d := newDashboard(t, db, dir, ip)
	_, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
 INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state)
 VALUES(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed'),
 (6,1,'site','image','nginx','','8200:80','site.example.com','Deployed')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetDomain(ctx, "api.example.com"); err != ErrDomainTaken {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2} {
		if err := d.Publish(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "services.yml")
	check := func() {
		t.Helper()
		data, err := os.ReadFile(file)
		var got routes
		if err != nil || json.Unmarshal(data, &got) != nil || len(got.HTTP.Routers) != 2 || strings.Contains(string(data), d.Secret) {
			t.Fatal("bad services file", err)
		}
		// The name has a part that changes: see services.
		for name, r := range got.HTTP.Routers {
			if strings.HasPrefix(name, "s5-") && r.Rule == "Host(`api.example.com`)" && r.Service == name && r.TLS.CertResolver == "domain" && r.EntryPoints[0] == "websecure" && got.HTTP.Services[name].LoadBalancer.Servers[0].URL == "http://127.0.0.1:8100" {
				return
			}
		}
		t.Fatal(got.HTTP.Routers)
	}
	check()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	d = newDashboard(t, db, dir, ip)
	check()
	if _, err := db.Exec("UPDATE services SET published=0"); err != nil || d.services(ctx, db) != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// Without a proxy there are no routes to write.
	var off *Dashboard
	if id, err := off.Save(ctx, func(write func(*sql.Tx) error) (int64, error) { return 7, write(nil) }); id != 7 || err != nil || off.Publish(ctx, 1, true) != nil {
		t.Fatal(id, err)
	}
	// A row on the port of arx gets no route, and arx starts: the admin
	// needs the dashboard to change the row.
	if _, err := db.Exec("UPDATE services SET ports='8080:80'"); err != nil {
		t.Fatal(err)
	}
	if err := d.Publish(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, db, dir, ip, target); err != nil {
		t.Fatal("arx does not start", err)
	}
	if got := live(t, file); got != "" {
		t.Fatal("publishes dashboard port", got)
	}
	if _, err := db.Exec("DROP TABLE services; DROP TABLE origins"); err != nil {
		t.Fatal(err)
	}
	if d.services(ctx, db) == nil || d.SetDomain(ctx, domain) == nil || d.Publish(ctx, 1, true) == nil || d.Publish(ctx, 1, false) == nil {
		t.Fatal("missing tables")
	}
	// A database that cannot tell the routes still stops the start.
	if _, err := New(ctx, db, dir, ip, target); err == nil {
		t.Fatal("starts without the routes of the services")
	}
	for _, q := range []string{"NULL", "2 AS run_id,'a.test' AS domain,'8181:80' AS ports UNION ALL SELECT 1,1,abs(-9223372036854775808)"} {
		if _, err := db.Exec("DROP VIEW IF EXISTS services;CREATE VIEW services AS SELECT 1 AS published,1 AS id," + q + " AS run_id,'' AS domain,'' AS ports"); err != nil {
			t.Fatal(err)
		}
		if d.services(ctx, db) == nil {
			t.Fatal(q)
		}
	}
	// An edit that fails before the write keeps its own reason: the routes are
	// as before, and nothing reads them again.
	if _, err := d.Save(ctx, func(func(*sql.Tx) error) (int64, error) { return 0, context.Canceled }); err != context.Canceled {
		t.Fatal(err)
	}
}

// live returns the routes of the file in a fixed order, or nothing when the
// file is not there.
func live(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return ""
	}
	var got routes
	if err != nil || json.Unmarshal(data, &got) != nil {
		t.Fatal("bad services file", err)
	}
	var live []string
	for name, r := range got.HTTP.Routers {
		// Without the part of the name that changes: see services.
		name, _, _ = strings.Cut(name, "-")
		live = append(live, name+" "+r.Rule+" "+got.HTTP.Services[r.Service].LoadBalancer.Servers[0].URL)
	}
	slices.Sort(live)
	return strings.Join(live, ", ")
}

// One published row that is not valid any more, such as a row on the port
// where arx listens now, must not keep arx from its start: the admin needs
// the dashboard to change the row. The row gets no route, the log has its
// name in Docker, and the other services keep their routes.
func TestARowThatIsNotValidGetsNoRouteAndArxStarts(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	if _, err := db.Exec("INSERT INTO projects(name) VALUES('test');" +
		"INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state,published) VALUES" +
		"(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed',1)," +
		"(6,1,'arx','image','nginx','','8080:80','moved.example.com','Deployed',1)," +
		"(7,1,'rule','image','nginx','','8300:80','a.example.com`) || Host(`b.example.com','Deployed',1)," +
		"(8,1,'low','image','nginx','','80:80','low.example.com','Deployed',1)," +
		"(9,1,'none','image','nginx','','','none.example.com','Deployed',1)"); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	log.SetOutput(&said)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	file := filepath.Join(dir, "services.yml")
	const api = "s5 Host(`api.example.com`) http://127.0.0.1:8100"
	d, err := New(t.Context(), db, dir, ip, target)
	if err != nil {
		t.Fatalf("arx does not start: %v", err)
	}
	if got := live(t, file); got != api {
		t.Errorf("routes = %s, want only %s", got, api)
	}
	// The log has the run of each row without a route, and no text of a row.
	lines := strings.Split(strings.TrimSpace(said.String()), "\n")
	for i, run := range []string{"6", "7", "8", "9"} {
		if len(lines) != 4 || !strings.HasSuffix(lines[i], " no route for the service arx-s"+run+": its domain or its port is not valid") {
			t.Fatalf("log = %q, want the run of each of the 4 rows only", lines)
		}
	}
	// A later change of the routes does not publish such a row either.
	for id := int64(1); id <= 5; id++ {
		if err := d.Publish(t.Context(), id, true); err != nil {
			t.Errorf("Publish(%d) = %v", id, err)
		}
		if got := live(t, file); got != api {
			t.Errorf("after Publish(%d): routes = %s, want only %s", id, got, api)
		}
	}
	// Only such rows: the proxy gets no file.
	if _, err := db.Exec("DELETE FROM services WHERE run_id=5"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), db, dir, ip, target); err != nil || live(t, file) != "" {
		t.Errorf("only rows that are not valid: %v, routes = %s", err, live(t, file))
	}
}

// flags returns the mark of a public domain of each service.
func flags(t *testing.T, db *sql.DB) string {
	t.Helper()
	var got string
	if err := db.QueryRow("SELECT group_concat(published, ' ') FROM (SELECT published FROM services ORDER BY id)").Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// A job that ended well gives the route only to a service with a domain
// whose settings are the deployed ones. In every other state the route
// stays as it is: a restart after an edit must not take the site away, and
// must not publish settings that Docker does not have.
func TestPublishGivesARouteOnlyToDeployedSettings(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	ctx := t.Context()
	d := newDashboard(t, db, dir, ip)
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
		INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state) VALUES
		(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed'),
		(6,1,'site','image','nginx','','8200:80','site.example.com','Deployed'),
		(7,1,'plain','image','nginx','','8300:80','','Deployed')`); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "services.yml")
	const api = "s5 Host(`api.example.com`) http://127.0.0.1:8100"
	// The first service gets its route. The one without a domain gets none.
	for _, id := range []int64{3, 1} {
		if err := d.Publish(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if routes, marks := live(t, file), flags(t, db); routes != api || marks != "1 0 0" {
		t.Fatalf("routes = %s, flags = %s, want only the route of the first service", routes, marks)
	}
	for _, state := range []string{"Draft", "Deploying", "Changed", "Failed", "Stopped", "Deleting"} {
		if _, err := db.Exec("UPDATE services SET state=?", state); err != nil {
			t.Fatal(err)
		}
		for id := int64(1); id <= 3; id++ {
			if err := d.Publish(ctx, id, true); err != nil {
				t.Fatal(err)
			}
		}
		if routes, marks := live(t, file), flags(t, db); routes != api || marks != "1 0 0" {
			t.Errorf("%s: routes = %s, flags = %s, want the routes as before", state, routes, marks)
		}
	}
}

// The proxy never has a route that the database does not have. A route goes
// from the file first and from the database after it, and it comes to the
// database first: after a failure in the middle the file has less. A route
// in the file that the database does not have would stay after Docker freed
// its port.
func TestPublishKeepsTheFileBehindTheDatabase(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	d := newDashboard(t, db, dir, ip)
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
		INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state) VALUES
		(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed'),
		(6,1,'site','image','nginx','','8200:80','site.example.com','Deployed')`); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "services.yml")
	const api, site = "s5 Host(`api.example.com`) http://127.0.0.1:8100", "s6 Host(`site.example.com`) http://127.0.0.1:8200"
	want := func(routers, marks string) {
		t.Helper()
		if got, saved := live(t, file), flags(t, db); got != routers || saved != marks {
			t.Errorf("routes = %q, flags = %q, want %q and %q", got, saved, routers, marks)
		}
	}
	// A folder in the place of the temporary file: no write of the routes
	// works. The removal of the file of the routes still does.
	block := file + ".tmp"
	blocked := func(blocked bool) {
		t.Helper()
		err := os.Remove(block)
		if blocked {
			err = os.Mkdir(block, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// publish changes the route of a service and tells if it failed with
	// each of the reasons.
	publish := func(id int64, active bool, reasons ...string) {
		t.Helper()
		// The browser went away: the change still goes to its end.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := d.Publish(ctx, id, active)
		if (err == nil) != (len(reasons) == 0) {
			t.Errorf("Publish(%d, %v) = %v, want the errors %q", id, active, err, reasons)
		}
		for _, reason := range reasons {
			if err != nil && !strings.Contains(err.Error(), reason) {
				t.Errorf("Publish(%d, %v) = %v, want the error %q", id, active, err, reason)
			}
		}
	}
	// A new route, and the file cannot change: only the database has it.
	blocked(true)
	publish(1, true, block)
	want("", "1 0")
	// The next change of the routes gives it to the file.
	blocked(false)
	publish(2, true)
	want(api+", "+site, "1 1")
	// A route goes away, and the file cannot change: the database keeps it.
	blocked(true)
	publish(1, false, block)
	want(api+", "+site, "1 1")
	blocked(false)
	// The database refuses the commit of the first service: a row waits for
	// its parent until then. The route stays, and the file follows the
	// database again.
	if _, err := db.Exec(`CREATE TABLE late (parent INTEGER REFERENCES projects(id) DEFERRABLE INITIALLY DEFERRED);
		CREATE TRIGGER late AFTER UPDATE OF published ON services WHEN new.id=1 AND NOT new.published BEGIN INSERT INTO late VALUES (0); END`); err != nil {
		t.Fatal(err)
	}
	publish(1, false, "FOREIGN KEY")
	want(api+", "+site, "1 1")
	publish(2, false)
	want(api, "1 0")
	// The same, and the file cannot follow: the route left the file before
	// the commit, so the file has a route less, never one more.
	blocked(true)
	publish(1, false, "FOREIGN KEY", block)
	want("", "1 0")
	blocked(false)
	// The next start gives the route of the database to the file again.
	d = newDashboard(t, db, dir, ip)
	want(api, "1 0")
	if _, err := db.Exec("DROP TRIGGER late"); err != nil {
		t.Fatal(err)
	}
	publish(1, false)
	want("", "0 0")
	// No change starts without the database.
	db.Close()
	publish(1, false, "closed")
}

// The edit of a service and the routes are one change. A route that stays in
// the file after the database freed its name or its port would send the
// visitors of the name to the next service that takes the port.
func TestSaveChangesTheRoutesWithTheDatabase(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	d := newDashboard(t, db, dir, ip)
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
		INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state) VALUES
		(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed'),
		(6,1,'site','image','nginx','','8200:80','site.example.com','Deployed')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2} {
		if err := d.Publish(t.Context(), id, true); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "services.yml")
	// want checks the routes of the file and the names of the database.
	want := func(routers, names string) {
		t.Helper()
		if got := live(t, file); got != routers {
			t.Errorf("routes = %s, want %s", got, routers)
		}
		var saved string
		if err := db.QueryRow("SELECT group_concat(domain||' '||published, ', ') FROM (SELECT * FROM services ORDER BY id)").Scan(&saved); err != nil || saved != names {
			t.Errorf("database = %q, %v, want %q", saved, err, names)
		}
	}
	const api, site = "s5 Host(`api.example.com`) http://127.0.0.1:8100", "s6 Host(`site.example.com`) http://127.0.0.1:8200"
	const before, after = "api.example.com 1, site.example.com 1", " 0, site.example.com 1"
	want(api+", "+site, before)
	// edit frees the name of the first service in a transaction of ctx, as the
	// save of a service does. It calls last between the write and the commit.
	edit := func(ctx context.Context, last func()) (int64, error) {
		return d.Save(ctx, func(write func(*sql.Tx) error) (int64, error) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return 0, err
			}
			defer tx.Rollback()
			if _, err := tx.Exec("UPDATE services SET domain='', published=0 WHERE id=1"); err != nil {
				return 0, err
			}
			if err := write(tx); err != nil {
				return 0, err
			}
			last()
			return 1, tx.Commit()
		})
	}
	// A folder in the place of the temporary file: the write fails, and the
	// edit must not stay.
	block := file + ".tmp"
	if err := os.Mkdir(block, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := edit(t.Context(), func() { t.Error("the edit continued after a failed write") }); err == nil {
		t.Error("a failed write: want an error")
	}
	want(api+", "+site, before)
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	// The browser goes away between the write and the commit: the database
	// keeps the old state, and the file must follow it again.
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := edit(ctx, func() {
		want(site, before) // The write has what only the transaction has.
		cancel()
	}); err == nil {
		t.Error("a failed commit: want an error")
	}
	want(api+", "+site, before)
	// The same, and the file cannot follow: it has a route less, never a
	// route that the database does not have.
	ctx, cancel = context.WithCancel(t.Context())
	_, err := edit(ctx, func() {
		if err := os.Mkdir(block, 0o700); err != nil {
			t.Error(err)
		}
		cancel()
	})
	// The commit tells that the browser went away, or that the transaction
	// ended for that reason.
	if err == nil || !strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), block) {
		t.Errorf("a failed commit and a failed write = %v, want the two errors", err)
	}
	want(site, before)
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if id, err := edit(t.Context(), func() {}); id != 1 || err != nil {
		t.Errorf("edit = %d, %v", id, err)
	}
	want(site, after)
}

// A browser that knows a name keeps what the service left there, such as a
// service worker. The name never becomes the one of arx, also after the
// service left it or went away.
func TestDomainOfAServiceIsNeverTheDomainOfArx(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	ctx := t.Context()
	d := newDashboard(t, db, dir, ip)
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
		INSERT INTO services(project_id,name,kind,source,volumes,ports,domain) VALUES
		(1,'api','image','nginx','','8100:80','api.example.com'),
		(1,'old','image','nginx','','8200:80','old.example.com'),
		(1,'gone','image','nginx','','8300:80','gone.example.com');
		UPDATE services SET domain='' WHERE name='old';
		DELETE FROM services WHERE name='gone'`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api.example.com", "old.example.com", "gone.example.com"} {
		if err := d.SetDomain(ctx, name); err != ErrDomainTaken {
			t.Errorf("SetDomain(%q) = %v, want the refusal", name, err)
		}
		if got, err := d.Domain(ctx); got != "" || err != nil {
			t.Errorf("after %q: Domain = %q, %v, want none", name, got, err)
		}
		if _, got := rules(t, dir); len(got) != 1 {
			t.Errorf("after %q: routers = %v, want only the IP address", name, got)
		}
	}
	// arx can leave a name and take it again: the name stays on its side.
	for _, name := range []string{domain, "new.example.com", "", domain} {
		if err := d.SetDomain(ctx, name); err != nil {
			t.Errorf("SetDomain(%q) = %v", name, err)
		}
	}
}

// Traefik asks for a missing certificate only when a route changes: see
// write. A job of a service that ends well gives a new name to its route, so
// a deployment after a correction of the DNS gets the certificate. The routes
// of the other services stay as they are.
func TestAJobAsksForTheCertificateOfItsServiceAgain(t *testing.T) {
	db, dir := openDB(t), t.TempDir()
	ctx := t.Context()
	d := newDashboard(t, db, dir, ip)
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES('test');
		INSERT INTO services(run_id,project_id,name,kind,source,volumes,ports,domain,state) VALUES
		(5,1,'api','image','nginx','','8100:80','api.example.com','Deployed'),
		(6,1,'site','image','nginx','','8200:80','site.example.com','Deployed')`); err != nil {
		t.Fatal(err)
	}
	// names returns the name of the route of each domain.
	names := func() (api, site string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "services.yml"))
		var got routes
		if err != nil || json.Unmarshal(data, &got) != nil {
			t.Fatal("bad services file", err)
		}
		for name, r := range got.HTTP.Routers {
			if _, ok := got.HTTP.Services[name]; !ok || r.Service != name {
				t.Errorf("the route %q goes to %q, want its own service", name, r.Service)
			}
			switch r.Rule {
			case "Host(`api.example.com`)":
				api = name
			case "Host(`site.example.com`)":
				site = name
			}
		}
		return api, site
	}
	publish := func(id int64, active bool) {
		t.Helper()
		if err := d.Publish(ctx, id, active); err != nil {
			t.Fatal(err)
		}
	}
	publish(1, true)
	publish(2, true)
	api, site := names()
	if !strings.HasPrefix(api, "s5-") || !strings.HasPrefix(site, "s6-") {
		t.Fatalf("routes %q and %q, want the names of Docker with a part that changes", api, site)
	}
	// A deployment, a start or a restart of the API that ends well.
	publish(1, true)
	again, other := names()
	if again == api || !strings.HasPrefix(again, "s5-") || other != site {
		t.Errorf("after a job of the API: routes %q and %q, want a new name in the place of %q and the same %q", again, other, api, site)
	}
	// A stop of the site changes nothing for the API.
	publish(2, false)
	if same, gone := names(); same != again || gone != "" {
		t.Errorf("after a stop of the site: routes %q and %q, want only %q", same, gone, again)
	}
}
