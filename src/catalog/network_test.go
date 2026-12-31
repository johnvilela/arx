package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDocker puts a shell script with the name docker first in PATH. It
// returns the file that gets the command line of each call.
func fakeDocker(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return calls
}

func TestProjectAliases(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	s.Name = "My  DB__1..."
	if got := Slug(s.Name); got != "my-db-1" || Slug(strings.Repeat("x", 62)+"_z") != strings.Repeat("x", 62) {
		t.Fatal(got)
	}
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID = id
	net, err := PrepareNetwork(ctx, db, s)
	if err != nil || net <= 0 {
		t.Fatal(net, err)
	}
	copy := s
	copy.ID = 0
	copy.Ports = ""
	copy.Name = "MY-db.1"
	_, err = SaveService(ctx, db, copy)
	reason(t, err, sameAddress)
	s.Name = "Renamed"
	if _, err = SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	// Docker still answers at the old name until redeployment.
	_, err = SaveService(ctx, db, copy)
	reason(t, err, sameAddress)
	if got, err := PrepareNetwork(ctx, db, s); err != nil || got != net {
		t.Fatal(got, err)
	}
	if err := ReleaseAliases(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	if _, err = SaveService(ctx, db, copy); err != nil {
		t.Fatal(err)
	}
	copy.ProjectID, err = SaveProject(ctx, db, Project{Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	copy.ID, err = SaveService(ctx, db, copy)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := PrepareNetwork(ctx, db, copy); err != nil || other == net {
		t.Fatal(other, err)
	}
}

func TestNetworkRefusals(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID = id
	if _, err := db.Exec("DROP TABLE aliases; CREATE TABLE aliases(service_id INTEGER,slug TEXT); INSERT INTO services(project_id,name,kind,source,volumes,ports) VALUES(1,'Another','image','nginx','',''); INSERT INTO aliases VALUES(2,NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareNetwork(ctx, db, s); err == nil {
		t.Fatal("accepted corrupt alias")
	}
	if _, err := db.Exec("DROP TABLE aliases"); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareNetwork(ctx, db, s); err == nil {
		t.Fatal("accepted missing aliases")
	}
	db.Close()
	if _, err := PrepareNetwork(ctx, db, s); err == nil {
		t.Fatal("accepted closed database")
	}
}

func TestNetworkCleanup(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	if _, err := db.Exec("UPDATE projects SET run_id=5"); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, "exit 1")
	const want = "Request refused. Docker could not remove the project network. Check Docker and try again."
	if err := DeleteProject(ctx, db, s.ProjectID, "/missing/docker.sock"); err == nil || err.Error() != want {
		t.Fatalf("lost network on failure: %v", err)
	}
	var id int64
	if err := db.QueryRow("SELECT run_id FROM projects").Scan(&id); err != nil || id != 5 {
		t.Fatal(id, err)
	}
	db.Close()
	if err := DeleteProject(ctx, db, s.ProjectID, "/missing/docker.sock"); err == nil {
		t.Fatal("deleted from closed db")
	}
}

// Docker can take seconds. In a transaction, every other write would wait
// for it: a login, a webhook and the end of a job fail after busy_timeout.
func TestDeleteProjectLetsOthersWriteWhileDockerWorks(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	if _, err := db.Exec("UPDATE projects SET run_id=5"); err != nil {
		t.Fatal(err)
	}
	// Another connection. It waits for a lock for a short time only.
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ExecContext(ctx, "PRAGMA busy_timeout=100"); err != nil {
		t.Fatal(err)
	}
	// Docker answers after the other write, or fails after two seconds.
	dir := t.TempDir()
	fakeDocker(t, `: > `+dir+`/started
n=0
until [ -e `+dir+`/written ]; do
	n=$((n+1))
	[ $n -lt 200 ] || exit 1
	sleep 0.01
done`)
	done := make(chan error, 1)
	go func() { done <- DeleteProject(ctx, db, s.ProjectID, "/missing/docker.sock") }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the deletion ended before Docker ran: %v", err)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if _, err := other.ExecContext(ctx, "INSERT INTO settings VALUES('name','value')"); err != nil {
		t.Errorf("a write while Docker works: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "written"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := <-done; err != nil || db.QueryRow("SELECT count(*) FROM projects").Scan(&left) != nil || left != 0 {
		t.Errorf("deletion = %v with %d projects left", err, left)
	}
}

// The network goes before the row: only the row knows its name. Docker gets
// a call only for the network of a project without services.
func TestDeleteProjectAsksDockerOnlyForItsNetwork(t *testing.T) {
	const (
		network = "UPDATE projects SET run_id=5"
		found   = "arx-p5 bridge arx.project=5"
		ls      = "--host unix:///missing/docker.sock network ls --filter name=^arx-p5$ --format {{.Name}} {{.Driver}} {{.Labels}}\n"
	)
	for _, test := range []struct {
		setup, found, calls, refusal string
		left                         int
	}{
		// A project that never had a network needs no Docker.
		{"SELECT 1", found, "", "", 0},
		{network, found, ls + "--host unix:///missing/docker.sock network rm arx-p5\n", "", 0},
		// Docker lost the network: the next deployment would make it again.
		{network, "", ls, "", 0},
		// A project with a service keeps its network.
		{network + "; INSERT INTO services(project_id,name,kind,source,volumes,ports) VALUES(1,'Web','image','nginx','','')", found, "", "Request refused. Project is not empty. Remove its services first.", 1},
		{"DELETE FROM projects", found, "", "Request refused. Project or service not found.", 0},
	} {
		db, _ := database(t)
		s := service(t, db)
		if _, err := db.Exec(test.setup); err != nil {
			t.Fatal(err)
		}
		calls := fakeDocker(t, `[ "$4" != ls ] || echo "`+test.found+`"`)
		err := DeleteProject(t.Context(), db, s.ProjectID, "/missing/docker.sock")
		got, _ := os.ReadFile(calls)
		var left int
		if err := db.QueryRow("SELECT count(*) FROM projects").Scan(&left); err != nil {
			t.Fatal(err)
		}
		if (err == nil) != (test.refusal == "") || err != nil && err.Error() != test.refusal || string(got) != test.calls || left != test.left {
			t.Errorf("%s: deletion = %v, %d projects left, Docker got %q, want %q, %d left and %q", test.setup, err, left, got, test.refusal, test.left, test.calls)
		}
	}
}

// Docker gives a host port to the containers of a deployment, and a stopped
// container takes its port again at the next start. So a port stays with its
// service after an edit, until the next deployment of that service that ends
// well: another service with that port and a public domain could send its
// visitors to the old container.
func TestHostPortStaysWithTheContainers(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	save := func(s Service) int64 {
		t.Helper()
		id, err := SaveService(ctx, db, s)
		if err != nil {
			t.Fatalf("save %s with the port %s: %v", s.Name, s.Ports, err)
		}
		return id
	}
	// deploy does what the runner does around Docker.
	deploy := func(s Service, worked bool) {
		t.Helper()
		if _, err := PrepareNetwork(ctx, db, s); err != nil {
			t.Fatalf("deploy %s with the port %s: %v", s.Name, s.Ports, err)
		}
		if worked {
			if err := ReleaseAliases(ctx, db, s); err != nil {
				t.Fatal(err)
			}
		}
	}
	private := service(t, db)
	private.Name, private.Env, private.Ports = "Private", "", "8081:80"
	private.ID = save(private)
	deploy(private, true)
	// The admin gives another port to the service, and does not deploy it:
	// its containers have the old port.
	private.Ports = "8082:80"
	save(private)
	site := Service{ProjectID: private.ProjectID, Name: "Site", Kind: "image", Source: "nginx", Ports: "8081:80"}
	_, err := SaveService(ctx, db, site)
	reason(t, err, heldPort)
	// A deployment that failed can leave a container on each of the two ports.
	deploy(private, false)
	_, err = SaveService(ctx, db, site)
	reason(t, err, heldPort)
	// The deployment that ends well frees the old port, and keeps the new one.
	deploy(private, true)
	site.ID = save(site)
	site.Ports = "8082:80"
	_, err = SaveService(ctx, db, site)
	reason(t, err, samePort)
	// A database from before this rule can have one port in two services.
	// arx then starts no container of the one or the other on that port.
	site.Ports = "8081:80"
	if _, err := db.Exec("UPDATE services SET ports='8081:80' WHERE id=?", private.ID); err != nil {
		t.Fatal(err)
	}
	_, err = PrepareNetwork(ctx, db, site)
	reason(t, err, samePort)
	if _, err := db.Exec("UPDATE services SET ports='8082:80' WHERE id=?", private.ID); err != nil {
		t.Fatal(err)
	}
	// The containers of a failed deployment keep the port after an edit too.
	deploy(site, false)
	site.Ports = "8083:80"
	save(site)
	other := Service{ProjectID: private.ProjectID, Name: "Other", Kind: "image", Source: "nginx", Ports: "8081:80"}
	_, err = SaveService(ctx, db, other)
	reason(t, err, heldPort)
	_, err = PrepareNetwork(ctx, db, Service{ID: private.ID, ProjectID: private.ProjectID, Name: "Private", Ports: "8081:80"})
	reason(t, err, heldPort)
	// A service without a port, after its deployment, has no port. A deleted
	// service has none.
	site.Ports = ""
	save(site)
	deploy(site, true)
	other.ID = save(other)
	deploy(other, true)
	if _, err := db.Exec("DELETE FROM services WHERE id=?", other.ID); err != nil {
		t.Fatal(err)
	}
	site.Ports = "8081:80"
	save(site)
}
