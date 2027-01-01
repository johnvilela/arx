package main

import (
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/catalog"
	"arx/src/runner"
	"arx/src/storage"
)

func TestConfigBackup(t *testing.T) {
	backupPassword(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "arx?#.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	file := filepath.Join(t.TempDir(), "new '?%#")
	command := func() error {
		return run(ctx, []string{"backup", file}, env(map[string]string{"ARX_DB": path}), nil, io.Discard)
	}
	if err := command(); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "arx.db")
	restore := func() error {
		return run(ctx, []string{"restore", file}, env(map[string]string{"ARX_DB": dest}), nil, io.Discard)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest + ".key"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected key: %v", err)
	}
	if err := command(); err == nil {
		t.Fatalf("overwriting a backup: %v", err)
	}
	file += " next"
	project, err := catalog.SaveProject(ctx, db, catalog.Project{Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := catalog.SaveService(ctx, db, catalog.Service{ProjectID: project, Name: "Web", Kind: "image", Source: "nginx", Env: "DB_PASSWORD=private", Domain: "web.example.com", Ports: "8081:80"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := catalog.Get(ctx, db, service)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.PrepareNetwork(ctx, db, current); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.New(db, "", "").Add(ctx, service, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO sessions VALUES (x'01',1); UPDATE services SET state='Deployed',published=1"); err != nil {
		t.Fatal(err)
	}
	if err := command(); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err == nil {
		t.Fatal("replaced existing database")
	}
	dest = filepath.Join(t.TempDir(), "recovered.db")
	lock, err := storage.Lock(dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(); !errors.Is(err, storage.ErrLocked) {
		t.Errorf("locked: %v", err)
	}
	lock.Close()
	if err := os.WriteFile(dest+"-wal", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err == nil {
		t.Fatal("accepted stale WAL")
	}
	if err := os.Remove(dest + "-wal"); err != nil {
		t.Fatal(err)
	}
	// The copy from before an update is no database and no journal: restore
	// leaves it, and the next update replaces it.
	if err := os.WriteFile(dest+".before-update", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if copy, err := os.ReadFile(dest + ".before-update"); err != nil || string(copy) != "old" {
		t.Fatalf("restore changed the copy from before an update: %q, %v", copy, err)
	}
	for _, name := range []string{file, dest, dest + ".key"} {
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("expected private file %s: %v,%v", name, info, err)
		}
	}
	restored, err := storage.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	for database, want := range map[*sql.DB]int{db: 1, restored: 0} {
		var sessions, jobs, published, aliases, ports int
		if err := database.QueryRow("SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM jobs),published, (SELECT count(*) FROM aliases),(SELECT count(*) FROM held_ports) FROM services").Scan(&sessions, &jobs, &published, &aliases, &ports); err != nil || sessions != want || jobs != want || published != want || aliases != want || ports != want {
			t.Fatalf("sessions, jobs, published, aliases, ports = %d,%d,%d,%d,%d, want %d each: %v", sessions, jobs, published, aliases, ports, want, err)
		}
	}
	s, err := catalog.Get(ctx, restored, service)
	if err != nil || s.Name != "Web" || s.Env != "DB_PASSWORD=private" || s.State != "Draft" || s.Domain != "web.example.com" {
		t.Fatalf("service not recovered: %v", err)
	}
	file += " lost"
	if err := os.Remove(path + ".key"); err != nil {
		t.Fatal(err)
	}
	if err := command(); err == nil || !strings.Contains(err.Error(), "key") {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed backup left files: %v", err)
	}
}

func TestConfigBackupFailure(t *testing.T) {
	backupPassword(t)
	root := t.TempDir()
	path := filepath.Join(root, "missing.db")
	file := filepath.Join(root, "backup")
	settings := env(map[string]string{"ARX_DB": path})
	for _, args := range [][]string{{"backup"}, {"backup", file, "extra"}, {"backup", file}} {
		if err := run(t.Context(), args, settings, nil, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup created a database: %v", err)
	}
}

func TestConfigStage(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", "")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if err := configuration(t.Context(), "restore", "arx.db", "missing"); errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage outside the database folder: %v", err)
	}
	if err := configuration(t.Context(), "backup", "missing/arx.db", "backup"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, bad := range []string{"", configHeader + "\x20short", configHeader + "\x01"} {
		if err := unpackConfig(strings.NewReader(bad), "arx.db"); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
	if err := installConfig(t.Context(), "missing", "db"); err == nil {
		t.Fatal("installed missing database")
	}
}

func TestInstallConfigNeverReplacesFiles(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "stage.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.SetSecret(ctx, db, "test", "secret"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for _, suffix := range []string{".key", ""} {
		dest := filepath.Join(t.TempDir(), "arx.db")
		if err := os.WriteFile(dest+suffix, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := installConfig(ctx, path, dest); !errors.Is(err, os.ErrExist) {
			t.Fatalf("collision %s: %v", suffix, err)
		}
		if got, err := os.ReadFile(dest + suffix); err != nil || string(got) != "original" {
			t.Fatal("changed an existing file")
		}
		if files, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(files) != 1 {
			t.Fatal("partial installation")
		}
	}
}

func TestConfigVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA user_version=11"); err != nil {
		t.Fatal(err)
	}
	backupPassword(t)
	if err := configuration(t.Context(), "backup", path, filepath.Join(t.TempDir(), "backup")); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("incompatible database: %v", err)
	}
}
