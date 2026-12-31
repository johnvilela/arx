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
