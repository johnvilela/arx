package catalog

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// twoServices saves the services Web and Api, with variables and the branch
// main. It returns the row ID and the Docker ID of each one.
func twoServices(t *testing.T, db *sql.DB) (ids, runIDs [2]int64) {
	t.Helper()
	s := service(t, db)
	s.Kind, s.Source, s.Branch = "git", "https://github.com/org/repo", "main"
	for i, name := range []string{"Web", "Api"} {
		s.Ports = ""
		s.Name = name
		id, err := SaveService(t.Context(), db, s)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := Get(t.Context(), db, id)
		if err != nil || stored.Hook {
			t.Fatalf("new service = %+v, %v, want no webhook", stored, err)
		}
		ids[i], runIDs[i] = id, stored.RunID
	}
	return ids, runIDs
}

// wantHook checks the webhook that a request for the Docker ID finds: an
// empty secret means no webhook.
func wantHook(t *testing.T, db *sql.DB, runID, id int64, secret string) {
	t.Helper()
	want := Service{ID: id, Branch: "main"}
	if secret == "" {
		want = Service{}
	}
	if got, gotSecret, err := Hook(t.Context(), db, runID); err != nil || gotSecret != secret || got != want {
		t.Fatalf("webhook = %+v, secret %q, %v, want %+v with %q", got, gotSecret, err, want, secret)
	}
}

func TestHook(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	ids, runIDs := twoServices(t, db)
	id, runID := ids[0], runIDs[0]
	wantHook(t, db, runID, id, "")

	first, err := NewHook(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	if random, err := hex.DecodeString(first); err != nil || len(random) != 32 {
		t.Fatalf("secret = %q, want 32 random bytes as text", first)
	}
	wantHook(t, db, runID, id, first)
	// Only this service has it.
	wantHook(t, db, runIDs[1], ids[1], "")
	wantHook(t, db, runID+1, 0, "")

	var blob string
	if err := db.QueryRow("SELECT hex(hook)||hook FROM services WHERE id=?", id).Scan(&blob); err != nil || strings.Contains(strings.ToLower(blob), first) {
		t.Fatalf("the secret is not encrypted: %v", err)
	}
	// The pages learn only that the webhook is there, and where it answers.
	projects, err := Projects(ctx, db)
	if err != nil || len(projects) != 1 || len(projects[0].Services) != 2 {
		t.Fatalf("projects = %+v, %v", projects, err)
	}
	api, web := projects[0].Services[0], projects[0].Services[1]
	if !web.Hook || web.RunID != runID || api.Hook || api.RunID != runIDs[1] || strings.Contains(fmt.Sprintf("%+v", projects), first) {
		t.Fatalf("listed services = %+v", projects[0].Services)
	}
	if stored, err := Get(ctx, db, id); err != nil || !stored.Hook || strings.Contains(fmt.Sprintf("%+v", stored), first) {
		t.Fatalf("service = %v, want a webhook without its secret", err)
	}

	// A new secret takes the place of the old one.
	second, err := NewHook(ctx, db, id)
	if err != nil || second == first {
		t.Fatalf("second secret is the first, or %v", err)
	}
	wantHook(t, db, runID, id, second)
	// A change of the settings keeps it.
	if _, err := SaveService(ctx, db, Service{ID: id, ProjectID: web.ProjectID, Name: "Web", Kind: "git", Source: "https://github.com/org/repo", Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runID, id, second)
	// A service in deletion has no webhook more. The other states keep it:
	// the statement that adds the job knows where a webhook must not deploy.
	if err := SetState(ctx, db, id, "Deleting"); err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runID, id, "")
	for _, state := range []string{"Stopped", "Draft"} {
		if err := SetState(ctx, db, id, state); err != nil {
			t.Fatal(err)
		}
		wantHook(t, db, runID, id, second)
	}

	if err := RemoveHook(ctx, db, id); err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runID, id, "")
	if stored, err := Get(ctx, db, id); err != nil || stored.Hook {
		t.Fatalf("service = %v, want no webhook", err)
	}

	_, err = NewHook(ctx, db, ids[1]+1)
	invalid(t, err)
	invalid(t, RemoveHook(ctx, db, ids[1]+1))
	db.Close()
	if _, err := NewHook(ctx, db, id); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("new secret in a closed database: %v", err)
	}
	if err := RemoveHook(ctx, db, id); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("removal in a closed database: %v", err)
	}
	if service, secret, err := Hook(ctx, db, runID); err == nil || secret != "" || service != (Service{}) {
		t.Errorf("read from a closed database: %+v, %v", service, err)
	}
}

// Only the admin deploys a new service and a service that the admin stopped.
// The state does not always tell that the admin stopped it: a change of the
// settings takes the place of Stopped, and a service with a change or a
// failure keeps its state after a stop. The jobs tell it.
func TestOnlyTheAdminDeploysANewOrAStoppedService(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	ids, _ := twoServices(t, db)
	// want checks the condition for the service Web. The admin stopped Api:
	// each service has its own jobs.
	want := func(name string, only bool) {
		t.Helper()
		var web, api bool
		err := db.QueryRow("SELECT (SELECT "+OnlyAdmin+" FROM services WHERE id=?),(SELECT "+OnlyAdmin+" FROM services WHERE id=?)", ids[0], ids[1]).Scan(&web, &api)
		if err != nil || web != only || !api {
			t.Errorf("%s: only the admin deploys Web = %v and Api = %v, %v, want %v and true", name, web, api, err, only)
		}
	}
	state := func(state string) {
		t.Helper()
		if err := SetState(ctx, db, ids[0], state); err != nil {
			t.Fatal(err)
		}
	}
	job := func(service int64, action, state string) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO jobs(service_id,action,trigger,state,queued_at) VALUES (?,?,'manual',?,0)", service, action, state); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("UPDATE services SET state='Changed' WHERE id=?", ids[1]); err != nil {
		t.Fatal(err)
	}
	job(ids[1], "stop", "Done")
	// Without a job, the state tells it.
	for name, only := range map[string]bool{"Draft": true, "Stopped": true, "Changed": false, "Deploying": false, "Failed": false, "Deployed": false} {
		state(name)
		want("without a job, in the state "+name, only)
	}
	state("Deployed")
	job(ids[0], "deploy", "Done")
	want("after a deployment", false)
	// From the click on, the admin wants the service to stop.
	job(ids[0], "stop", "Queued")
	want("with a stop that waits", true)
	for _, state := range []string{"Running", "Done"} {
		if _, err := db.Exec("UPDATE jobs SET state=? WHERE service_id=? AND action='stop'", state, ids[0]); err != nil {
			t.Fatal(err)
		}
		want("with a stop in the state "+state, true)
	}
	for _, name := range []string{"Changed", "Failed", "Stopped", "Deployed"} {
		state(name)
		want("after a stop, with the state "+name, true)
	}
	// A job that did not do its work changes nothing.
	job(ids[0], "start", "Failed")
	job(ids[0], "deploy", "Canceled")
	want("after a start that failed", true)
	job(ids[0], "start", "Queued")
	want("with a start that waits", false)
	// A canceled stop is one that the admin took back.
	job(ids[0], "stop", "Canceled")
	want("after a stop that the admin canceled", false)
	// A stop that failed counts as a stop: without an answer of Docker, the
	// stop can still end.
	job(ids[0], "stop", "Failed")
	want("after a stop that failed", true)
	job(ids[0], "restart", "Done")
	want("after a restart", false)
	job(ids[0], "stop", "Done")
	job(ids[0], "deploy", "Running")
	want("with a deployment that runs", false)
	// A start or a restart that failed left the service as the stop left it.
	job(ids[0], "stop", "Done")
	job(ids[0], "restart", "Failed")
	want("after a restart that failed", true)
	// A deployment that failed counts: the admin asked for a deployment, and
	// a push with the correction must deploy.
	job(ids[0], "deploy", "Failed")
	want("after a deployment that failed", false)
	job(ids[0], "stop", "Canceled")
	want("after a failed deployment and a canceled stop", false)
	job(ids[0], "stop", "Failed")
	want("after a failed deployment and a stop that failed", true)
	job(ids[0], "start", "Done")
	want("after a new start", false)
	job(ids[0], "stop", "Running")
	want("with a new stop that runs", true)
}

// A secret that somebody moves in the database must not open: not for
// another service, not as the variables, and the variables not as a secret.
func TestHookBoundToItsServiceAndItsUse(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	ids, runIDs := twoServices(t, db)
	if _, err := NewHook(ctx, db, ids[0]); err != nil {
		t.Fatal(err)
	}
	// The request finds no webhook then: its caller must not learn more.
	refused := func(runID int64) {
		t.Helper()
		wantHook(t, db, runID, 0, "")
	}
	if _, err := db.Exec("UPDATE services SET hook=(SELECT hook FROM services WHERE id=?) WHERE id=?", ids[0], ids[1]); err != nil {
		t.Fatal(err)
	}
	refused(runIDs[1])
	if _, err := db.Exec("UPDATE services SET hook=env WHERE id=?", ids[1]); err != nil {
		t.Fatal(err)
	}
	refused(runIDs[1])
	if _, err := db.Exec("UPDATE services SET env=hook WHERE id=?", ids[0]); err != nil {
		t.Fatal(err)
	}
	if got, err := Get(ctx, db, ids[0]); err == nil || got.Env != "" {
		t.Error("the secret of the webhook opened as the variables")
	}
}

// A new key cannot open the secret of the lost one.
func TestHookNeverReplacesALostKey(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	ids, runIDs := twoServices(t, db)
	// The webhook is the only secret in the database.
	if _, err := db.Exec("UPDATE services SET env=NULL"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHook(ctx, db, ids[0]); err != nil {
		t.Fatal(err)
	}
	key := path + ".key"
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHook(ctx, db, ids[1]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("webhook of another service: %v", err)
	}
	if err := SetSecret(ctx, db, "github", "value"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setting: %v", err)
	}
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replaced the lost key: %v", err)
	}
	// A request finds no webhook then, like for a service without one: its
	// caller must not learn that the key is lost, and cannot fill the log.
	wantHook(t, db, runIDs[0], 0, "")
	// The admin can still remove what arx cannot open, or replace it: then
	// no secret needs the lost key.
	if err := RemoveHook(ctx, db, ids[0]); err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runIDs[0], ids[0], "")
	secret, err := NewHook(ctx, db, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runIDs[0], ids[0], secret)
}

// AppHook gives the webhook secret of the GitHub App to check a request.
func TestAppHook(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	want := func(name, secret string) {
		t.Helper()
		if got, err := AppHook(ctx, db); err != nil || got != secret {
			t.Errorf("%s: the secret is %q, %v, want %q", name, got, err, secret)
		}
	}
	want("without the App", "")
	if err := SetSecret(ctx, db, "github-hook", "the secret"); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(ctx, db, "github-key", "another secret"); err != nil {
		t.Fatal(err)
	}
	want("with the App", "the secret")
	// A secret that somebody moves in the database does not open.
	if _, err := db.Exec("UPDATE secrets SET value=(SELECT value FROM secrets WHERE name='github-key') WHERE name='github-hook'"); err != nil {
		t.Fatal(err)
	}
	want("with the secret of another setting", "")
	if err := SetSecret(ctx, db, "github-hook", "the secret"); err != nil {
		t.Fatal(err)
	}
	// Without the key, a request finds no secret, like without the App: its
	// caller must not learn that the key is lost, and cannot fill the log.
	key := path + ".key"
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	want("with a key that others can read", "")
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	want("with a lost key", "")
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replaced the lost key: %v", err)
	}
	if err := SetSecret(ctx, db, "github-hook", ""); err != nil {
		t.Fatal(err)
	}
	want("after the removal of the App", "")
	db.Close()
	if secret, err := AppHook(ctx, db); err == nil || secret != "" {
		t.Errorf("read from a closed database: %q, %v", secret, err)
	}
}

// The removal of the old secret and the new secret are one step.
func TestFailedNewHookKeepsTheOldOne(t *testing.T) {
	db, path := database(t)
	ctx := t.Context()
	ids, runIDs := twoServices(t, db)
	secret, err := NewHook(ctx, db, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	key := path + ".key"
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHook(ctx, db, ids[0]); err == nil {
		t.Fatal("used a world-readable key")
	}
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	wantHook(t, db, runIDs[0], ids[0], secret)
}

func TestDeployOnPush(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	s := service(t, db)
	s.Kind, s.Source = "git", "https://github.com/org/repo"
	// A new service with the setting, then a change to off and to on again.
	for _, on := range []bool{true, false, true} {
		s.OnPush = on
		id, err := SaveService(ctx, db, s)
		if err != nil {
			t.Fatal(err)
		}
		s.ID = id
		got, err := Get(ctx, db, id)
		list, listErr := Projects(ctx, db)
		if err != nil || listErr != nil || got.OnPush != on || list[0].Services[0].OnPush != on {
			t.Fatalf("deploy on push = %v, %v, list = %+v, %v, want %v", got.OnPush, err, list, listErr, on)
		}
	}
}

// pushed returns the names of the services that deploy on a push to the
// repository, with the branch of each one.
func pushed(t *testing.T, db *sql.DB, repository string) string {
	t.Helper()
	services, err := Pushed(t.Context(), db, repository)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, s := range services {
		var name string
		if err := db.QueryRow("SELECT name FROM services WHERE id=?", s.ID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		found = append(found, name+":"+s.Branch)
	}
	return strings.Join(found, " ")
}

func TestPushed(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	base := service(t, db)
	long := "org/" + strings.Repeat("a", 296)
	for _, s := range []Service{
		{Name: "Web", Kind: "git", Source: "https://github.com/Org/App", Branch: "main", OnPush: true},
		{Name: "Api", Kind: "git", Source: "https://github.com/org/app.git", OnPush: true},
		{Name: "Upper", Kind: "git", Source: "https://github.com/ORG/APP.GIT", Branch: "dev", OnPush: true},
		{Name: "Off", Kind: "git", Source: "https://github.com/org/app", Branch: "main"},
		{Name: "Lab", Kind: "git", Source: "https://gitlab.com/org/app", Branch: "main", OnPush: true},
		{Name: "Two", Kind: "git", Source: "https://github.com/org/app2", OnPush: true},
		{Name: "Pre", Kind: "git", Source: "https://github.com/xorg/app", OnPush: true},
		{Name: "Dots", Kind: "git", Source: "https://github.com/org/app.git.git", OnPush: true},
		{Name: "Hub", Kind: "git", Source: "https://github.com/org/app.github", OnPush: true},
		{Name: "Long", Kind: "git", Source: "https://github.com/" + long, OnPush: true},
		// The hidden box of the form is on for another source too.
		{Name: "Image", Kind: "image", Source: "nginx", OnPush: true},
		{Name: "Other", Kind: "git", Source: "https://github.com/org/app", OnPush: true},
	} {
		s.ProjectID = base.ProjectID
		if _, err := SaveService(ctx, db, s); err != nil {
			t.Fatal(s.Name, err)
		}
	}
	// Only a Git source is a repository, whatever the text of the source is.
	// A service in deletion deploys no more. Every other state is in the list:
	// the statement that adds the job knows where a webhook must not deploy.
	if _, err := db.Exec("UPDATE services SET kind='image' WHERE name='Other'; UPDATE services SET state='Deleting' WHERE name='Two'; UPDATE services SET state='Stopped' WHERE name='Pre'"); err != nil {
		t.Fatal(err)
	}
	for repository, want := range map[string]string{
		"org/app":        "Web:main Api: Upper:dev",
		"ORG/app":        "Web:main Api: Upper:dev",
		"org/app2":       "",
		"xorg/app":       "Pre:",
		"org/app.git":    "Dots:",
		"org/app.github": "Hub:",
		long:             "Long:",
		// Another repository, also when only the start or the end is different.
		"org/ap": "", "rg/app": "", "org/app3": "", "org/app.gi": "", "org/appgit": "", "org/app.git.git": "", "other/app": "",
		// A sign with a meaning in SQL is only a letter.
		"o_g/app": "", "org/_pp": "", "org/app_": "",
		// Not the name of a repository.
		"": "", "org": "", "/": "", "/app": "", "org/": "", "org/app/": "", "org/app/x": "", "org/../app": "", "../app": "", "org/..": "",
		"org/app%": "", "%/%": "", "org/%": "", "%": "", "org/app\n": "", "org/app\r\n": "", "org\n/app": "", "org/app\x00": "",
		" org/app": "", "org/app ": "", "org/app?x": "", "org/app#main": "", "org/app;": "", "org/app' OR 1=1 --": "",
		"https://github.com/org/app": "", "github.com/org/app": "", "org/" + strings.Repeat("a", 600): "", "nginx": "",
	} {
		if got := pushed(t, db, repository); got != want {
			t.Errorf("a push to %q deploys %q, want %q", repository, got, want)
		}
	}
	// A row that arx cannot read, then no database.
	if _, err := db.Exec(`DROP TABLE services; CREATE TABLE services(id,kind,source,branch,state,on_push);
		INSERT INTO services VALUES ('bad','git','https://github.com/org/app','','Draft',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Pushed(ctx, db, "org/app"); err == nil {
		t.Error("accepted a corrupt row")
	}
	db.Close()
	if _, err := Pushed(ctx, db, "org/app"); err == nil {
		t.Error("read from a closed database")
	}
	// A name that cannot be a repository does not come to the database.
	for _, bad := range []string{"org/app%", "org/../app", "org/app\n", "org/" + strings.Repeat("a", 600)} {
		if _, err := Pushed(ctx, db, bad); err != nil {
			t.Errorf("the name %q came to the database: %v", bad, err)
		}
	}
}
