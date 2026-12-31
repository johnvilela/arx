package catalog

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestReferenceSyntax(t *testing.T) {
	db, _ := database(t)
	s := service(t, db)
	for _, token := range []string{"", "DB", "db.", "dbFOO", "db.URL.more", "-db", "db-", "db.1", "db-name_", "db.-", "db..x", strings.Repeat("a", 64)} {
		s.Env = "URL=hidden$docker." + token
		if _, err := SaveService(t.Context(), db, s); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("accepted invalid reference or leaked value for %q: %v", token, err)
		}
	}
}

func TestDeploymentReferences(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	app := service(t, db)
	app.Ports = ""
	save := func(s Service) int64 {
		t.Helper()
		id, err := SaveService(ctx, db, s)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	source := app
	source.Name = "DB"
	source.Env = "PASS=secret=abc$$docker.never\ncustom_db_url=postgres://$docker.db:5432/x"
	source.ID = save(source)
	other := source
	other.ProjectID, _ = SaveProject(ctx, db, Project{Name: "Other"})
	other.ID = 0
	other.Name = "Vault"
	other.Env = "custom_db_url=other\nLEAK=secret\nprivate_key=other"
	save(other)
	app.Env = "URL=\"$docker.custom_db_url\"\nPASS=prefix$docker.db.PASS@suffix\nHOST=$docker.db\nESC=$$docker.db\nCASH=$5 $HOME ${X} $$ $docker"
	app.ID = save(app)
	s, digest, err := Deployment(ctx, db, app.ID)
	want := "URL=postgres://db.internal:5432/x\nPASS=prefixsecret=abc$docker.never@suffix\nHOST=db.internal\nESC=$docker.db\nCASH=$5 $HOME ${X} $$ $docker"
	if err != nil || s.Env != want || len(digest) <= 32 {
		t.Fatalf("deployment = %q %v", s.Env, err)
	}
	if _, err := db.Exec("UPDATE services SET resolved=? WHERE id=?", digest, app.ID); err != nil {
		t.Fatal(err)
	}
	if ReferencesChanged(ctx, db, app.ID) {
		t.Fatal("unchanged deployment")
	}
	source.Env = "PASS=changed\ncustom_db_url=other"
	save(source)
	if !ReferencesChanged(ctx, db, app.ID) {
		t.Fatal("missed change")
	}
	source.Name = "Renamed"
	save(source)
	if !ReferencesChanged(ctx, db, app.ID) {
		t.Fatal("missed missing service")
	}
	source.Name = "DB"
	source.Env = "PASS=$docker.web.URL\ncustom_db_url=x"
	save(source)
	duplicate := source
	duplicate.Name = "Duplicate"
	duplicate.ID = 0
	save(duplicate)
	for _, token := range []string{"vault", "private_key", "vault.LEAK", "db.NOPE", "db.PASS", "web.URL", "custom_db_url"} {
		app.Env = "URL=hidden$docker." + token
		save(app)
		if s, _, err := Deployment(ctx, db, app.ID); err == nil || s.Env != "" || strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q accepted or leaked: %v", token, err)
		}
	}
	app.Env = "URL=$docker.db:"
	app.Env += strings.Repeat("x", 65536-len(app.Env))
	save(app)
	if _, _, err := Deployment(ctx, db, app.ID); err == nil {
		t.Fatal("oversized environment")
	}
	app.Env = "X0=z"
	for i := 1; i <= 40; i++ {
		app.Env += fmt.Sprintf("\nX%d=$docker.web.X%d:$docker.web.X%d", i, i-1, i-1)
	}
	save(app)
	if _, _, err := Deployment(ctx, db, app.ID); err == nil {
		t.Fatal("accepted exponential expansion")
	}
	// Existing values are literal after upgrade.
	old, err := seal(ctx, db, "", app.ID, []byte("URL=$docker.db.PASS"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE services SET env=? WHERE id=?", old, app.ID); err != nil {
		t.Fatal(err)
	}
	if got, hash, err := Deployment(ctx, db, app.ID); err != nil || got.Env != "URL=$docker.db.PASS" || hash != nil {
		t.Fatal("legacy literal expanded")
	}
	db.Close()
	if _, _, err := Deployment(ctx, db, app.ID); err == nil {
		t.Fatal("read closed database")
	}
}

func TestReferenceLimitsAndFailures(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	app := service(t, db)
	app.Env = "LINK=$docker.db.X"
	id, err := SaveService(ctx, db, app)
	if err != nil || ReferencesChanged(ctx, db, id) {
		t.Fatal("reference before first deployment", err)
	}
	source := app
	source.Name = "DB"
	source.Ports = ""
	source.Env = "X=" + strings.Repeat("x", 65534)
	source.ID, err = SaveService(ctx, db, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Deployment(ctx, db, id); err == nil {
		t.Fatal("oversized value")
	}
	old, err := seal(ctx, db, "", source.ID, []byte("X=\"$docker.db\""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE services SET env=? WHERE id=?", old, source.ID); err != nil {
		t.Fatal(err)
	}
	if s, _, err := Deployment(ctx, db, id); err != nil || s.Env != "LINK=\"$docker.db\"" {
		t.Fatal("legacy literal changed", err)
	}
	if _, err := db.Exec("UPDATE services SET env=x'11' WHERE id=?", source.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Deployment(ctx, db, id); err == nil {
		t.Fatal("corrupted source used")
	}
	if _, err := db.Exec("ALTER TABLE services DROP COLUMN env_names"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Deployment(ctx, db, id); err == nil {
		t.Fatal("missing keys column")
	}
	if _, err := db.Exec("ALTER TABLE services ADD COLUMN env_names TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Deployment(ctx, db, id); err == nil {
		t.Fatal("invalid keys column")
	}
}

func TestReferenceQuotesAndShortForm(t *testing.T) {
	db, _ := database(t)
	ctx := t.Context()
	app := service(t, db)
	app.Ports = ""
	source := app
	source.Name = "DB"
	source.Env = "DATABASE_URL=postgres://$docker.db:5432/x\nLINK=$docker.app_key"
	if _, err := SaveService(ctx, db, source); err != nil {
		t.Fatal(err)
	}
	// The short form is for a key of another service: the same key here is
	// the variable that takes the value. Only one pair of quotes around the
	// whole value goes away.
	app.Env = "DATABASE_URL=$docker.DATABASE_URL\napp_key=one\nNESTED=$docker.db.LINK\nONE=\"$docker.db\"\nLIST=\"http://$docker.db\",\"http://localhost\"\nTWO=\"a\" \"$docker.db\""
	id, err := SaveService(ctx, db, app)
	if err != nil {
		t.Fatal(err)
	}
	want := "DATABASE_URL=postgres://db.internal:5432/x\napp_key=one\nNESTED=one\nONE=db.internal\nLIST=\"http://db.internal\",\"http://localhost\"\nTWO=\"a\" \"db.internal\""
	if s, _, err := Deployment(ctx, db, id); err != nil || s.Env != want {
		t.Fatalf("deployment = %q %v", s.Env, err)
	}
	app.ID, app.Env = id, "app_key=one\nOWN=$docker.app_key"
	if _, err := SaveService(ctx, db, app); err != nil {
		t.Fatal(err)
	}
	if s, _, err := Deployment(ctx, db, id); err == nil {
		t.Fatalf("the short form gave a key of the service itself: %q", s.Env)
	}
}
