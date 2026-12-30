package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenSetsPragmas(t *testing.T) {
	// The characters ? # % have a meaning in a SQLite URI.
	path := filepath.Join(t.TempDir(), "a?b#c%20.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for pragma, want := range map[string]string{
		"journal_mode": "wal",
		"foreign_keys": "1",
		"busy_timeout": "5000",
	} {
		var got string
		if err := db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", pragma, got, want)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the database is not at the given path: %v", err)
	}
}

func TestOpenKeepsFilesPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	// A file that already exists with open permissions must be closed down.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t (id INTEGER)"); err != nil {
		t.Fatal(err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("permissions of arx.db%s = %o, want 600", suffix, got)
		}
	}
}

func TestOpenFailsWhenFolderIsMissing(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing", "arx.db")); err == nil {
		t.Fatal("want an error")
	}
}

func TestOpenFailsWhenFileIsNotADatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	if err := os.WriteFile(path, []byte("this file is plain text and not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("want an error")
	}
}
