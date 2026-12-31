package catalog

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/deploy"
	"arx/src/storage"
)

func database(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func invalid(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v, want a validation error", err)
	}
}

// reason wants the refusal of the settings with exactly these words.
func reason(t *testing.T, err error, want string) {
	t.Helper()
	if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrRefused) || err.Error() != "Invalid settings. "+want {
		t.Errorf("error = %v, want %q about the settings", err, want)
	}
}

const (
	projectName = "Another project has that name. Use another name."
	serviceName = "Another service of the project has that name. Use another name."
	sameDomain  = "Another service has that domain. Use another domain."
	sameAddress = "Two services of a project cannot have names that give the same address. Rename one of them. A renamed service keeps its old address until its next deployment."
	samePort    = "Another service uses that host port. Use another host port: each service needs its own."
	heldPort    = "The containers of another service still have that host port, from its last deployment. Deploy that service again, or use another host port."
)

func TestProjects(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	projects, err := Projects(ctx, db)
	if err != nil || len(projects) != 0 {
		t.Fatalf("empty list = %v, %v", projects, err)
	}
	id, err := SaveProject(ctx, db, Project{Name: " Site "})
	if err != nil || id < 1 {
		t.Fatalf("create = %d, %v", id, err)
	}
	for _, p := range []Project{{Name: "site"}, {Name: " "}, {Name: "a;b"}, {ID: id + 1, Name: "missing"}} {
		_, err := SaveProject(ctx, db, p)
		invalid(t, err)
	}
	if got, err := SaveProject(ctx, db, Project{ID: id, Name: "Main site"}); got != id || err != nil {
		t.Fatalf("rename = %d, %v", got, err)
	}
	projects, err = Projects(ctx, db)
	if err != nil || len(projects) != 1 || projects[0].Name != "Main site" || projects[0].ID != id || len(projects[0].Services) != 0 {
		t.Fatalf("projects = %v, %v", projects, err)
	}
	if err := DeleteProject(ctx, db, id, "/missing/docker.sock"); err != nil {
		t.Fatal(err)
	}
	invalid(t, DeleteProject(ctx, db, id, "/missing/docker.sock"))
	db.Close()
	if _, err := Projects(ctx, db); err == nil {
		t.Fatal("listed closed database")
	}
	if _, err := SaveProject(ctx, db, Project{Name: "Main"}); err == nil || errors.Is(err, ErrInvalid) {
		t.Fatalf("closed = %v", err)
	}
}

// A refusal that is not about the settings does not blame them. The pages
// show it like the other refusals.
func TestRefusalsDoNotBlameTheSettings(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	if _, err := SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	_, missing := Get(ctx, db, 9)
	_, unknown := SaveProject(ctx, db, Project{ID: 9, Name: "Other"})
	s.ProjectID = 9
	_, homeless := SaveService(ctx, db, s)
	for want, err := range map[string]error{
		"Request refused. Project is not empty. Remove its services first.": DeleteProject(ctx, db, 1, "/missing/docker.sock"),
		"Request refused. Service not found.":                               missing,
		"Request refused. Project or service not found.":                    unknown,
		"Request refused. Project not found.":                               homeless,
	} {
		if err == nil || err.Error() != want || !errors.Is(err, ErrRefused) || !errors.Is(err, ErrInvalid) {
			t.Errorf("error = %v, want %q as a refusal that the pages show", err, want)
		}
	}
	// A name that is in use is about the settings.
	_, err := SaveProject(ctx, db, Project{Name: "first"})
	reason(t, err, projectName)
}

// Each refusal says only what is taken. A project has no domain.
func TestSaveSaysWhatIsTaken(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	s.Domain = "web.example.com"
	if _, err := SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	other, err := SaveProject(ctx, db, Project{Name: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = SaveProject(ctx, db, Project{ID: other, Name: "FIRST"})
	reason(t, err, projectName)
	s.Domain = "api.example.com"
	_, err = SaveService(ctx, db, s)
	reason(t, err, serviceName)
	s.Name, s.Domain, s.Ports = "Api", "web.example.com", "8090:80"
	_, err = SaveService(ctx, db, s)
	reason(t, err, sameDomain)
	s.Domain = "api.example.com"
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID, s.Name = id, "web"
	_, err = SaveService(ctx, db, s)
	reason(t, err, serviceName)
	s.Name, s.Domain = "Api", "web.example.com"
	_, err = SaveService(ctx, db, s)
	reason(t, err, sameDomain)
	// arx knows nothing of another rule: it blames no setting.
	if _, err := db.Exec("CREATE UNIQUE INDEX one_port ON services(ports)"); err != nil {
		t.Fatal(err)
	}
	s.ID, s.Name, s.Domain = 0, "Worker", ""
	if _, err := SaveService(ctx, db, s); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("unknown rule: %v, want an error that is not about the settings", err)
	}
}

func service(t *testing.T, db *sql.DB) Service {
	t.Helper()
	id, err := SaveProject(t.Context(), db, Project{Name: "First"})
	if err != nil {
		t.Fatal(err)
	}
	return Service{ProjectID: id, Name: "Web", Kind: "image", Source: "nginx:alpine", Env: "KEY=supersecret\nTOKEN=abc=xyz", Volumes: "data:/data", Ports: "8080:80"}
}

func TestServices(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	s := service(t, db)
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	_, err = SaveService(ctx, db, s)
	reason(t, err, serviceName)
	s.ID = id
	s.State = "Draft"
	got, err := Get(ctx, db, id)
	runID := got.RunID
	got.RunID = 0
	if err != nil || got != s || runID <= 0 {
		t.Fatalf("get = %+v, %v", got, err)
	}
	var blob []byte
	if err := db.QueryRow("SELECT env FROM services WHERE id=?", id).Scan(&blob); err != nil || strings.Contains(string(blob), "supersecret") {
		t.Fatalf("env not encrypted: %v", err)
	}
	if info, err := os.Stat(path + ".key"); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("missing private key file", err)
	}
	if err := DeleteProject(ctx, db, s.ProjectID, "/missing/docker.sock"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Remove its services first") {
		t.Fatalf("nonempty: %v", err)
	}
	other, err := SaveProject(ctx, db, Project{Name: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	s.ProjectID = other
	_, err = SaveService(ctx, db, s)
	invalid(t, err)
	s.ProjectID = got.ProjectID
	s.Name = "renamed"
	s.Env = ""
	if _, err := SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	got, err = Get(ctx, db, id)
	if err != nil || got.RunID != runID || got.Name != "renamed" || got.Env != "KEY=supersecret\nTOKEN=abc=xyz" {
		t.Fatalf("preserve = %+v, %v", got, err)
	}
	projects, err := Projects(ctx, db)
	if err != nil || len(projects) != 2 || len(projects[0].Services) != 1 || len(projects[1].Services) != 0 {
		t.Fatalf("list = %+v, %v", projects, err)
	}
	s.Env, s.RunID = "KEY, TOKEN", runID
	if projects[0].Services[0] != s {
		t.Fatalf("listed service = %+v", projects[0].Services[0])
	}
	for _, env := range []string{"ABC=test\r\nDEF=2\r\n", "-"} {
		s.Env = env
		if _, err := SaveService(ctx, db, s); err != nil {
			t.Fatal(err)
		}
		got, err = Get(ctx, db, id)
		if err != nil || got.Env != map[string]string{"-": "", "ABC=test\r\nDEF=2\r\n": "ABC=test\nDEF=2"}[env] {
			t.Fatalf("updated env = %q, %v", got.Env, err)
		}
	}
	// The runner deletes a service, with its jobs.
	if _, err := db.Exec("DELETE FROM services WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	_, err = Get(ctx, db, id)
	invalid(t, err)
	s.ID = 0
	s.Env = ""
	if next, err := SaveService(ctx, db, s); next <= id || err != nil {
		t.Fatalf("reused id %d: %v", next, err)
	}
}

func TestInvalidService(t *testing.T) {
	db, _ := database(t)
	base := service(t, db)
	for _, f := range []func(*Service){
		func(s *Service) { s.Name = "bad!" },
		func(s *Service) { s.ProjectID = 999 },
		func(s *Service) { s.Source = "--privileged" },
		func(s *Service) { s.Kind, s.Source, s.Branch = "git", "https://github.com/org/repo", "main:../.." },
		func(s *Service) { s.Env = "KEY=supersecret\nKEY=again" },
		func(s *Service) { s.Volumes = "/:/host" },
		func(s *Service) { s.Ports = "22:22" },
		func(s *Service) { s.CPUs = "1e3" },
		func(s *Service) { s.Memory = "5" },
	} {
		s := base
		f(&s)
		_, err := SaveService(t.Context(), db, s)
		invalid(t, err)
		if strings.Contains(err.Error(), "supersecret") {
			t.Fatal("secret in error")
		}
	}
}

func TestState(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID = id
	invalid(t, SetState(ctx, db, id+1, "Running"))
	if err := SetState(ctx, db, id, "Running"); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"Running", "Changed"} {
		got, err := Get(ctx, db, id)
		if err != nil || got.State != state {
			t.Fatalf("got %s, want %s, %v", got.State, state, err)
		}
		if _, err := SaveService(ctx, db, s); err != nil {
			t.Fatal(err)
		}
	}
}

// Docker can have a part of a service that arx could not delete: no edit
// makes it a service with a pending deployment again.
func TestSaveServiceRefusesAServiceInDeletion(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetState(ctx, db, id, "Deleting"); err != nil {
		t.Fatal(err)
	}
	s.ID, s.Name, s.Env = id, "Other", "KEY=changed"
	_, err = SaveService(ctx, db, s)
	const want = "Request refused. The service is in deletion. Delete the service again."
	if err == nil || err.Error() != want || !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want %q", err, want)
	}
	got, err := Get(ctx, db, id)
	if err != nil || got.State != "Deleting" || got.Name != "Web" || !strings.Contains(got.Env, "KEY=supersecret") {
		t.Errorf("service = %s %s, %v, want no change", got.Name, got.State, err)
	}
	// The other refusal stays as it is.
	s.ID = id + 1
	if _, err := SaveService(ctx, db, s); err == nil || err.Error() != "Request refused. Project or service not found." {
		t.Errorf("unknown service: %v", err)
	}
}

func TestStorageFailures(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	if _, err := db.Exec("DROP TABLE services"); err != nil {
		t.Fatal(err)
	}
	if _, err := envCipher(ctx, db, true); err == nil {
		t.Fatal("initialized a key without its table")
	}
	if _, err := db.Exec("DROP TABLE projects; CREATE TABLE projects(id TEXT, name TEXT); INSERT INTO projects VALUES ('bad','site')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE services(id,run_id,project_id,name,kind,source,branch,env_names,volumes,ports,cpus,memory,state,hook,on_push,domain,health_path,published)"); err != nil {
		t.Fatal(err)
	}
	if _, err := Projects(ctx, db); err == nil {
		t.Fatal("accepted a corrupt row")
	}
	db.Close()
	if _, err := SaveService(ctx, db, s); err == nil {
		t.Fatal("saved to closed database")
	}
	if _, err := envCipher(ctx, db, false); err == nil {
		t.Fatal("loaded key from closed database")
	}
}

func TestKeyFailuresRollBack(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	s := service(t, db)
	key := path + ".key"
	if err := os.Symlink(path+".missing", key); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveService(ctx, db, s); err == nil {
		t.Fatal("overwrote key symlink")
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID = id
	s.Name = "other"
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveService(ctx, db, s); err == nil {
		t.Fatal("replaced lost key")
	}
	if _, err := Get(ctx, db, id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lost key: %v", err)
	}
	if err := os.WriteFile(key, []byte("bad key"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(ctx, db, id); err == nil {
		t.Fatal("accepted malformed key")
	}
	list, err := Projects(ctx, db)
	if err != nil || list[0].Services[0].Name != "Web" {
		t.Fatalf("partial save: %v %v", list, err)
	}
}

func TestEnvBoundToService(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	first, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.Name = "second"
	s.Ports = ""
	second, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE services SET env=(SELECT env FROM services WHERE id=?) WHERE id=?", first, second); err != nil {
		t.Fatal(err)
	}
	if got, err := Get(ctx, db, second); err == nil || got.Env != "" {
		t.Fatal("secret could be moved to another service")
	}
}

func TestRejectExposedOrRedirectedKey(t *testing.T) {
	db, path := database(t)
	s := service(t, db)
	ctx := t.Context()
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	key := path + ".key"
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(ctx, db, id); err == nil {
		t.Error("used world-readable key")
	}
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(key, key+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key+".backup", key); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(ctx, db, id); err == nil {
		t.Error("followed key symlink")
	}
}

func TestKeyCreationNeedsDatabaseDirectory(t *testing.T) {
	db, path := database(t)
	dir := filepath.Dir(path)
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := envCipher(t.Context(), db, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing directory: %v", err)
	}
}

func TestSeparateDockerResourcesAcrossDatabases(t *testing.T) {
	ctx := t.Context()
	create := func() Service {
		db, _ := database(t)
		s := service(t, db)
		s.RunID = 1 // form input must never select an existing Docker resource
		id, err := SaveService(ctx, db, s)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := Get(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	a, b := create(), create()
	if a.ID != b.ID || a.RunID == b.RunID || a.RunID == 1 || b.RunID == 1 {
		t.Fatalf("same row ids need separate generated Docker ids: %d, %d", a.RunID, b.RunID)
	}
}

func TestSpecUsesTheDockerID(t *testing.T) {
	s := Service{ID: 3, RunID: 77, Kind: "image", Source: "nginx", Branch: "dev", Env: "A=1", Volumes: "data:/data", Ports: "8080:80", CPUs: "0.5", Memory: "256"}
	want := deploy.Spec{ID: 77, Kind: "image", Source: "nginx", Branch: "dev", Env: "A=1", Volumes: "data:/data", Ports: "8080:80", CPUs: "0.5", Memory: "256"}
	if got := s.Spec(); got != want {
		t.Fatalf("spec = %+v, want %+v", got, want)
	}
}

func TestBranch(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	s.Kind, s.Source, s.Branch = "git", "https://github.com/org/repo", " release/1.2\n"
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	want := func(branch string) {
		t.Helper()
		got, err := Get(ctx, db, id)
		list, listErr := Projects(ctx, db)
		if err != nil || listErr != nil || got.Branch != branch || list[0].Services[0].Branch != branch {
			t.Fatalf("branch = %q, %v, list = %+v, %v, want %q", got.Branch, err, list, listErr, branch)
		}
	}
	want("release/1.2")
	// The form also sends the hidden field of another source.
	s.ID, s.Kind, s.Source, s.Branch = id, "image", "nginx", "main:../.."
	if _, err := SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	want("")
}

func TestLimits(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	// Set the limits, then remove them.
	for _, limit := range [][2]string{{" 0.5 ", " 256\n"}, {}} {
		s.CPUs, s.Memory = limit[0], limit[1]
		id, err := SaveService(ctx, db, s)
		if err != nil {
			t.Fatal(err)
		}
		s.ID = id
		got, err := Get(ctx, db, id)
		list, listErr := Projects(ctx, db)
		cpus, memory := strings.TrimSpace(limit[0]), strings.TrimSpace(limit[1])
		if err != nil || listErr != nil || got.CPUs != cpus || got.Memory != memory || list[0].Services[0].CPUs != cpus || list[0].Services[0].Memory != memory {
			t.Fatalf("limits = %q, %q, %v, list = %+v, %v, want %q, %q", got.CPUs, got.Memory, err, list, listErr, cpus, memory)
		}
	}
}

func TestSecretBoundToItsUse(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	data, err := seal(ctx, db, "hook", 7, []byte("supersecret"))
	if err != nil || strings.Contains(string(data), "supersecret") {
		t.Fatalf("seal: %q, %v", data, err)
	}
	if plain, err := open(ctx, db, "hook", 7, data); err != nil || string(plain) != "supersecret" {
		t.Fatalf("open: %q, %v", plain, err)
	}
	if _, err := open(ctx, db, "token", 7, data); err == nil {
		t.Error("secret opened for another use")
	}
	if _, err := open(ctx, db, "hook", 8, data); err == nil {
		t.Error("secret opened for another row")
	}
}

func TestSecrets(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	if got, err := Secret(ctx, db, "github"); got != "" || err != nil {
		t.Fatalf("missing secret = %q, %v", got, err)
	}
	// Set it, then replace it.
	for _, value := range []string{"supersecret", "another"} {
		if err := SetSecret(ctx, db, "github", value); err != nil {
			t.Fatal(err)
		}
		if got, err := Secret(ctx, db, "github"); got != value || err != nil {
			t.Fatalf("secret = %q, %v, want %q", got, err, value)
		}
	}
	var blob []byte
	if err := db.QueryRow("SELECT value FROM secrets WHERE name='github'").Scan(&blob); err != nil || strings.Contains(string(blob), "another") {
		t.Fatalf("secret not encrypted: %v", err)
	}
	if info, err := os.Stat(path + ".key"); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("missing private key file", err)
	}
	// An empty value removes it.
	if err := SetSecret(ctx, db, "github", ""); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM secrets").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d secrets after the removal, %v", rows, err)
	}
	if got, err := Secret(ctx, db, "github"); got != "" || err != nil {
		t.Fatalf("removed secret = %q, %v", got, err)
	}
}

func TestSecretBoundToItsName(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	if err := SetSecret(ctx, db, "github", "supersecret"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO secrets(name,value) SELECT 'other',value FROM secrets"); err != nil {
		t.Fatal(err)
	}
	if got, err := Secret(ctx, db, "other"); err == nil || got != "" {
		t.Fatal("secret could be copied to another name")
	}
}

// A new key cannot open the secrets of the lost one.
func TestSecretsNeverReplaceALostKey(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	if err := SetSecret(ctx, db, "github", "supersecret"); err != nil {
		t.Fatal(err)
	}
	key := path + ".key"
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(ctx, db, "other", "value"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second secret: %v", err)
	}
	if _, err := SaveService(ctx, db, service(t, db)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("variables: %v", err)
	}
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replaced lost key: %v", err)
	}
	if got, err := Secret(ctx, db, "github"); got != "" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lost key: %q, %v", got, err)
	}
	// The admin can still remove what arx cannot open.
	if err := SetSecret(ctx, db, "github", ""); err != nil {
		t.Fatal(err)
	}
	// Now no secret needs the lost key: a new key loses nothing.
	if err := SetSecret(ctx, db, "github", "another"); err != nil {
		t.Fatal(err)
	}
	if got, err := Secret(ctx, db, "github"); got != "another" || err != nil {
		t.Fatalf("new key: %q, %v", got, err)
	}
}

// The removal of the old value and the new value are one step.
func TestFailedSecretChangeKeepsTheOldOne(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	if err := SetSecret(ctx, db, "github", "supersecret"); err != nil {
		t.Fatal(err)
	}
	key := path + ".key"
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(ctx, db, "github", "another"); err == nil {
		t.Fatal("used world-readable key")
	}
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := Secret(ctx, db, "github"); got != "supersecret" || err != nil {
		t.Fatalf("secret = %q, %v", got, err)
	}
	db.Close()
	if err := SetSecret(ctx, db, "github", "another"); err == nil {
		t.Error("saved to closed database")
	}
	if _, err := Secret(ctx, db, "github"); err == nil {
		t.Error("read from closed database")
	}
}

func TestDomainNeedsPort(t *testing.T) {
	db, _ := database(t)
	s := service(t, db)
	s.Domain, s.Ports = "site.example.com", ""
	_, err := SaveService(t.Context(), db, s)
	reason(t, err, "Use a valid domain and a local TCP port.")
	s.Ports = "8080:80"
	if _, err := db.Exec("INSERT INTO settings VALUES('domain','site.example.com')"); err != nil {
		t.Fatal(err)
	}
	_, err = SaveService(t.Context(), db, s)
	reason(t, err, "arx uses or used this domain. A browser that knows the name keeps the session of the admin for it: use another domain for the service.")
}

// A browser that knows a name of arx keeps the session of the admin for it.
// The name never goes to a service, also after arx left it.
func TestServiceNeverGetsADomainOfArx(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	if _, err := db.Exec("INSERT INTO settings VALUES('domain','old.example.com'); UPDATE settings SET value='arx.example.com' WHERE name='domain'"); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		for _, name := range []string{"old.example.com", "arx.example.com"} {
			s.Domain = name
			if _, err := SaveService(ctx, db, s); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "use another domain for the service") {
				t.Errorf("%q: %v, want the refusal with the reason", name, err)
			}
		}
	}
	refused() // A new service.
	s.Domain = "web.example.com"
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	s.ID = id
	refused() // An edit.
	// A refused edit changes nothing, and an edit that keeps the name is no move.
	s.Domain, s.Name = "web.example.com", "Renamed"
	if _, err := SaveService(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	if got, err := Get(ctx, db, id); err != nil || got.Domain != "web.example.com" || got.Name != "Renamed" {
		t.Errorf("service = %q %q, %v", got.Name, got.Domain, err)
	}
	// Another refusal keeps its own reason.
	s.ID, s.Domain, s.Ports = 0, "free.example.com", "8090:80"
	_, err = SaveService(ctx, db, s)
	reason(t, err, serviceName)
}

// The pages say if the proxy has the route of the domain.
func TestServiceTellsIfItsDomainIsPublic(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	s.Domain = "web.example.com"
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	for _, published := range []bool{false, true} {
		if _, err := db.Exec("UPDATE services SET published=?", published); err != nil {
			t.Fatal(err)
		}
		got, err := Get(ctx, db, id)
		list, listErr := Projects(ctx, db)
		if err != nil || listErr != nil || got.Published != published || list[0].Services[0].Published != published {
			t.Errorf("published = %v, %v, list = %+v, %v, want %v", got.Published, err, list, listErr, published)
		}
	}
}

// A route goes to a port of the server: the port has one service.
func TestHostPortHasOneService(t *testing.T) {
	db, _ := database(t)
	s := service(t, db)
	if _, err := SaveService(t.Context(), db, s); err != nil {
		t.Fatal(err)
	}
	s.Name, s.Ports = "Api", "8080:81"
	_, err := SaveService(t.Context(), db, s)
	reason(t, err, samePort)
}

// The routes of the proxy change with a service or not at all. A check runs
// in the transaction of the save, after the statements and before the
// commit, and its failure undoes the save.
func TestSaveRunsChecksBeforeTheCommit(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	id, err := SaveService(ctx, db, s)
	if err != nil {
		t.Fatal(err)
	}
	name := func() (name string) {
		t.Helper()
		if err := db.QueryRow("SELECT name FROM services WHERE id=?", id).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	s.ID, s.Name = id, "Renamed"
	failed := errors.New("the routes are not there")
	var inside, outside string
	_, err = SaveService(ctx, db, s, func(tx *sql.Tx) error {
		outside = name()
		if err := tx.QueryRow("SELECT name FROM services WHERE id=?", id).Scan(&inside); err != nil {
			return err
		}
		return failed
	}, func(*sql.Tx) error {
		t.Error("a check ran after a failed one")
		return nil
	})
	if err != failed || inside != "Renamed" || outside != "Web" {
		t.Errorf("a failed check = %v, it saw %q in the transaction and %q outside", err, inside, outside)
	}
	if got := name(); got != "Web" {
		t.Errorf("a failed check kept the save: %q", got)
	}
	// A refused save runs no check: the port is the one of another service.
	other := s
	other.ID, other.Name, other.Ports = 0, "Other", "8090:80"
	if _, err := SaveService(ctx, db, other); err != nil {
		t.Fatal(err)
	}
	s.Ports = "8090:81"
	_, err = SaveService(ctx, db, s, func(*sql.Tx) error {
		t.Error("a check ran for a refused save")
		return nil
	})
	invalid(t, err)
	s.Ports = "8080:80"
	checks := 0
	count := func(*sql.Tx) error { checks++; return nil }
	if _, err := SaveService(ctx, db, s, count, count); err != nil || checks != 2 || name() != "Renamed" {
		t.Errorf("save = %v with %d checks, name %q", err, checks, name())
	}
}
