package storage

import (
	"bytes"
	"database/sql"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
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
		// A connection that forgets this leaves deleted secrets in the file.
		"secure_delete": "1",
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

// To open a connection is much slower than a query.
func TestOpenKeepsConnectionsUnderLoad(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var group sync.WaitGroup
	for range 64 {
		group.Go(func() {
			for range 20 {
				var one int
				if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()
	if closed := db.Stats().MaxIdleClosed; closed != 0 {
		t.Errorf("%d connections were closed and opened again, want 0", closed)
	}
}

// A connection keeps memory, and arx is at rest most of the time.
func TestOpenClosesTheConnectionsAtRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "arx.db")
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("INSERT INTO settings (name, value) VALUES ('a', 'b')"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute) // The clock of the test: it does not wait.
		synctest.Wait()
		if open := db.Stats().OpenConnections; open != 0 {
			t.Errorf("%d connections are open at rest, want 0", open)
		}

		// The next request opens a connection again, with the same rules.
		var value, keys string
		if err := db.QueryRow("SELECT value, (SELECT * FROM pragma_foreign_keys) FROM settings").Scan(&value, &keys); err != nil || value+keys != "b1" {
			t.Errorf("value = %q, foreign_keys = %q, %v, want b and 1", value, keys, err)
		}
		if _, err := db.Exec("UPDATE settings SET value = 'c'"); err != nil {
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
	})
}

// A deleted secret must not stay in the files, where a backup takes it: the
// key of a GitHub App that the admin disconnected, for example.
func TestOpenOverwritesDeletedData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "arx.db")
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		// More than one page: SQLite frees the pages of a long value.
		secret := strings.Repeat("deleted secret ", 600)
		if _, err := db.Exec("INSERT INTO secrets (name, value) VALUES ('old', ?), ('new', ?)", []byte(secret), []byte("secret that stays")); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DELETE FROM secrets WHERE name = 'old'"); err != nil {
			t.Fatal(err)
		}
		// At rest the connections close. SQLite then moves the changes to the
		// database and deletes the WAL file, which has the old pages.
		time.Sleep(5 * time.Minute)
		synctest.Wait()

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("secret that stays")) {
			t.Error("the database does not have the secret that stays")
		}
		wal, _ := os.ReadFile(path + "-wal")
		if bytes.Contains(append(data, wal...), []byte("deleted secret")) {
			t.Error("the files still have the deleted secret")
		}
	})
}

// deleted opens a database where a long secret was deleted, and checks that
// the WAL file still has it: secure_delete cleans only the database file.
func deleted(t *testing.T) (db *sql.DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// More than one page: SQLite frees the pages of a long value.
	secret := strings.Repeat("deleted secret ", 600)
	if _, err := db.Exec("INSERT INTO secrets (name, value) VALUES ('old', ?), ('new', ?)", []byte(secret), []byte("secret that stays")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM secrets WHERE name = 'old'"); err != nil {
		t.Fatal(err)
	}
	if database, wal := files(t, path); bytes.Contains(database, []byte("deleted secret")) || !bytes.Contains(wal, []byte("deleted secret")) {
		t.Fatal("want the deleted secret in the WAL file only: the test proves nothing")
	}
	return db, path
}

// files reads the database file and its WAL file. Without changes, SQLite
// has no WAL file.
func files(t *testing.T, path string) (database, wal []byte) {
	t.Helper()
	database, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, _ = os.ReadFile(path + "-wal")
	return database, wal
}

// logged keeps what the test writes to the log.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var text bytes.Buffer
	log.SetOutput(&text)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &text
}

// The old pages of the WAL file go away at once: arx does not wait until
// the connections close.
func TestEmptyWALRemovesDeletedData(t *testing.T) {
	db, path := deleted(t)
	told := logged(t)
	EmptyWAL(t.Context(), db)
	database, wal := files(t, path)
	if !bytes.Contains(database, []byte("secret that stays")) {
		t.Error("the database does not have the secret that stays")
	}
	if len(wal) != 0 || bytes.Contains(database, []byte("deleted secret")) || told.Len() != 0 {
		t.Errorf("the WAL file has %d bytes, the database has the deleted secret: %t, the log has %q", len(wal), bytes.Contains(database, []byte("deleted secret")), told)
	}
}

// A connection in the middle of a read still needs the WAL file. arx waits
// for it as long as for a write, then tells that the data stays.
func TestEmptyWALTellsWhenTheDatabaseIsInUse(t *testing.T) {
	db, path := deleted(t)
	// Two connections that wait 10 ms, not 5 seconds: one reads, and EmptyWAL
	// gets the other one.
	db.SetMaxOpenConns(2)
	ctx := t.Context()
	read, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, conn := range []*sql.Conn{read, other} {
		if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 10"); err != nil {
			t.Fatal(err)
		}
	}
	other.Close()
	var count int
	if _, err := read.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if err := read.QueryRowContext(ctx, "SELECT count(*) FROM secrets").Scan(&count); err != nil {
		t.Fatal(err)
	}
	told := logged(t)
	EmptyWAL(ctx, db)
	if _, wal := files(t, path); !bytes.Contains(wal, []byte("deleted secret")) || !strings.Contains(told.String(), "the database is in use") {
		t.Errorf("during a read: the WAL file has the deleted secret: %t, the log has %q", bytes.Contains(wal, []byte("deleted secret")), told)
	}
	if _, err := read.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	told.Reset()
	EmptyWAL(ctx, db)
	if _, wal := files(t, path); len(wal) != 0 || told.Len() != 0 {
		t.Errorf("after the read: the WAL file has %d bytes, the log has %q", len(wal), told)
	}
}

func TestEmptyWALTellsAnError(t *testing.T) {
	db, _ := deleted(t)
	db.Close()
	told := logged(t)
	EmptyWAL(t.Context(), db)
	if !strings.Contains(told.String(), "sql: database is closed") {
		t.Errorf("the log has %q, want the error of the database", told)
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

// A database from before the versions has the first tables and version 0.
func TestOpenUpgradesAnOldDatabase(t *testing.T) {
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:1]
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE settings; PRAGMA user_version = 0; INSERT INTO projects(name) VALUES ('Site');
		INSERT INTO services(project_id,name,kind,source,volumes,ports) VALUES (1,'Web','image','nginx','','')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrations = all
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO settings (name, value) VALUES ('a', 'b')"); err != nil {
		t.Errorf("the upgrade did not make the table: %v", err)
	}
	// Its project gets a network at the first deployment, as a new one does:
	// the deletion of an empty project then needs no Docker.
	var network sql.NullInt64
	if err := db.QueryRow("SELECT run_id FROM projects WHERE id=1").Scan(&network); err != nil || network.Valid {
		t.Errorf("network of the old project = %v, %v, want none", network, err)
	}
	// Its services keep working: the settings of later versions are empty.
	var settings string
	if err := db.QueryRow("SELECT branch||cpus||memory FROM services WHERE name='Web'").Scan(&settings); err != nil || settings != "" {
		t.Errorf("settings = %q, %v", settings, err)
	}
	var hook bool
	if err := db.QueryRow("SELECT hook IS NOT NULL FROM services WHERE name='Web'").Scan(&hook); err != nil || hook {
		t.Errorf("webhook = %v, %v, want none", hook, err)
	}
	// A push never deploys a service that was there before the setting: the
	// admin turns it on.
	var onPush bool
	if err := db.QueryRow("SELECT on_push FROM services WHERE name='Web'").Scan(&onPush); err != nil || onPush {
		t.Errorf("deploy on push = %v, %v, want off", onPush, err)
	}
}

func TestOpenRunsEachMigrationOneTime(t *testing.T) {
	defer func(old []string) { migrations = old }(migrations)
	// A second run of this one fails: the column is already there.
	migrations = append(migrations[:len(migrations):len(migrations)], "ALTER TABLE settings ADD COLUMN extra TEXT")
	path := filepath.Join(t.TempDir(), "arx.db")
	for range 2 {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
			t.Errorf("version = %d, %v, want %d", version, err, len(migrations))
		}
		db.Close()
	}
}

func TestOpenKeepsTheOldVersionWhenAMigrationFails(t *testing.T) {
	defer func(old []string) { migrations = old }(migrations)
	good := len(migrations)
	migrations = append(migrations[:good:good], "CREATE TABLE half (id INTEGER); this is not SQL")
	path := filepath.Join(t.TempDir(), "arx.db")
	if _, err := Open(path); err == nil {
		t.Fatal("want an error")
	}
	migrations = migrations[:good]
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE half (id INTEGER)"); err != nil {
		t.Errorf("the failed migration left a part: %v", err)
	}
}

// arx and 'arx admin' can open an old database at the same time.
func TestOpenWaitsForAnotherMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	defer func(old []string) { migrations = old }(migrations)
	older := len(migrations)
	// A second run of one of these fails: the column is already there.
	migrations = append(migrations[:older:older], "ALTER TABLE settings ADD COLUMN extra TEXT", "ALTER TABLE settings ADD COLUMN more TEXT")
	errs := make(chan error, 8)
	var start sync.WaitGroup
	start.Add(1)
	for range cap(errs) {
		go func() {
			start.Wait()
			db, err := Open(path)
			if err == nil {
				err = db.Close()
			}
			errs <- err
		}()
	}
	start.Done()
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// The copy is from before the first migration: the one that waited never
	// puts a later database in its place, which the older arx refuses.
	if version, _ := state(t, path+lastCopy); version != older {
		t.Errorf("the copy has version %d, want %d", version, older)
	}
}

// After a failed update the older arx comes back, and the database has the
// schema of the newer one: tables and columns that the older arx does not know.
func TestOpenRefusesTheDatabaseOfANewerArx(t *testing.T) {
	defer func(old []string) { migrations = old }(migrations)
	older := migrations
	migrations = append(older[:len(older):len(older)], "ALTER TABLE settings ADD COLUMN extra TEXT")
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	newer, _ := files(t, path)
	migrations = older
	if db, err = Open(path); err == nil {
		db.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "from a newer arx") {
		t.Fatalf("the older arx opened the database: %v, want a refusal", err)
	}
	if now, _ := files(t, path); !bytes.Equal(now, newer) {
		t.Error("the older arx changed the database")
	}
}

// A command that reads the database without Open, such as 'arx volume', asks
// first.
func TestCheckVersion(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := CheckVersion(t.Context(), db); err != nil {
		t.Errorf("the database of this arx: %v", err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := CheckVersion(t.Context(), db); err == nil || !strings.Contains(err.Error(), "from a newer arx") {
		t.Errorf("the database of a newer arx: %v, want a refusal", err)
	}
	db.Close()
	if err := CheckVersion(t.Context(), db); err == nil {
		t.Error("a database that arx cannot read: want an error")
	}
}

// updated makes a database with data, then gives arx one more migration: the
// next Open is the first start after an update.
func updated(t *testing.T) (path string) {
	t.Helper()
	older := migrations
	t.Cleanup(func() { migrations = older })
	path = filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO settings (name, value) VALUES ('a', 'b')"); err != nil {
		t.Fatal(err)
	}
	migrations = append(older[:len(older):len(older)], "ALTER TABLE settings ADD COLUMN extra TEXT")
	return path
}

// state reads the schema number and the names of the settings of the database
// file at path. It runs no migration.
func state(t *testing.T, path string) (version int, settings string) {
	t.Helper()
	db, err := sql.Open("sqlite", uri(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow("SELECT user_version, (SELECT ifnull(group_concat(name), '') FROM settings) FROM pragma_user_version").Scan(&version, &settings); err != nil {
		t.Fatal(err)
	}
	return version, settings
}

// The installer replaces arx, and the new arx changes the only database. The
// older arx refuses the result: a failed update needs the database from before.
func TestOpenCopiesTheDatabaseBeforeAnUpdate(t *testing.T) {
	path := updated(t)
	older := len(migrations) - 1
	// A crash in the middle of an earlier copy left a part of it.
	if err := os.WriteFile(path+lastCopy+".new", []byte("a part of a copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if version, settings := state(t, path+lastCopy); version != older || settings != "a" {
		t.Errorf("the copy has version %d and the settings %q, want %d and a", version, settings, older)
	}
	// The copy has the same sealed secrets as the database.
	if info, err := os.Stat(path + lastCopy); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the copy: %v, %v, want permissions 600", info, err)
	}

	// The next update keeps only its own copy.
	if _, err := db.Exec("INSERT INTO settings (name, value) VALUES ('c', 'd')"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrations = append(migrations, "ALTER TABLE settings ADD COLUMN more TEXT")
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if version, settings := state(t, path+lastCopy); version != older+1 || settings != "a,c" {
		t.Errorf("the second copy has version %d and the settings %q, want %d and a,c", version, settings, older+1)
	}
	if version, _ := state(t, path); version != older+2 {
		t.Errorf("the database has version %d, want %d", version, older+2)
	}
	if copies, err := filepath.Glob(path + lastCopy + "*"); err != nil || len(copies) != 1 {
		t.Errorf("the copies are %q, %v, want one", copies, err)
	}
}

// An update is one change. After a failure in a later migration, the database
// has no part of the update: the older arx opens it, and needs no copy.
func TestOpenKeepsTheOldVersionWhenALaterMigrationFails(t *testing.T) {
	path := updated(t)
	older := len(migrations) - 1
	migrations = append(migrations, "this is not SQL")
	if _, err := Open(path); err == nil {
		t.Fatal("want an error")
	}
	if version, _ := state(t, path); version != older {
		t.Errorf("the database has version %d, want %d", version, older)
	}
}

// A new database has nothing to lose.
func TestOpenMakesNoCopyOfANewDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Errorf("the folder has %v, %v, want only the database", files, err)
	}
}

// Without the copy there is no update: arx stops, and the database keeps the
// schema that the older arx knows.
func TestOpenMigratesNothingWithoutACopy(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, path string){
		"a folder has the name of the copy": func(t *testing.T, path string) {
			if err := errors.Join(os.Remove(path+lastCopy), os.MkdirAll(path+lastCopy+"/full", 0o700)); err != nil {
				t.Fatal(err)
			}
		},
		"a folder has the name of the unfinished copy": func(t *testing.T, path string) {
			if err := os.MkdirAll(path+lastCopy+".new/full", 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"arx cannot write in the folder": func(t *testing.T, path string) {
			if os.Getuid() == 0 {
				t.Skip("root can write in every folder")
			}
			// An open database keeps the files that SQLite needs in the folder.
			db, err := sql.Open("sqlite", uri(path))
			if err == nil {
				t.Cleanup(func() { db.Close() })
				err = db.QueryRow("SELECT count(*) FROM settings").Scan(new(int))
			}
			if err == nil {
				t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0o700) })
				err = os.Chmod(filepath.Dir(path), 0o500)
			}
			if err != nil {
				t.Fatal(err)
			}
		},
		// SQLite reads every table for the copy. The migration reads only the
		// table of the settings, and so it would work.
		"the database is damaged": func(t *testing.T, path string) {
			var root, size int64
			db, err := sql.Open("sqlite", uri(path)+"?mode=ro")
			if err == nil {
				err = db.QueryRow("SELECT rootpage, (SELECT * FROM pragma_page_size) FROM sqlite_schema WHERE name = 'secrets'").Scan(&root, &size)
				db.Close()
			}
			if err == nil {
				var file *os.File
				if file, err = os.OpenFile(path, os.O_WRONLY, 0); err == nil {
					_, err = file.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (root-1)*size)
					file.Close()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := updated(t)
			older, _ := state(t, path)
			if err := os.WriteFile(path+lastCopy, []byte("the copy of the update before"), 0o600); err != nil {
				t.Fatal(err)
			}
			damage(t, path)
			last, _ := os.ReadFile(path + lastCopy)
			db, err := Open(path)
			if err == nil {
				db.Close()
				t.Fatal("arx changed the database with no copy of it")
			}
			// The admin must know which step of the start failed.
			if !strings.Contains(err.Error(), "copy the database before the update: ") {
				t.Errorf("the error is %q, want the name of the step", err)
			}
			if version, _ := state(t, path); version != older {
				t.Errorf("after %v the database has version %d, want %d", err, version, older)
			}
			if now, _ := os.ReadFile(path + lastCopy); !bytes.Equal(now, last) {
				t.Errorf("after %v the copy of the update before changed", err)
			}
			if info, err := os.Lstat(path + lastCopy + ".new"); err == nil && !info.IsDir() {
				t.Error("a part of a copy stays")
			}
		})
	}
}

// The caller gets no database to close after a failure.
func TestOpenLeavesNoOpenFileWhenAMigrationFails(t *testing.T) {
	defer func(old []string) { migrations = old }(migrations)
	migrations = append(migrations[:len(migrations):len(migrations)], "this is not SQL")
	path := filepath.Join(t.TempDir(), "arx.db")
	if _, err := Open(path); err == nil {
		t.Fatal("want an error")
	}
	files, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if target, _ := os.Readlink("/proc/self/fd/" + file.Name()); strings.HasPrefix(target, path) {
			t.Errorf("open after the failure: %s", target)
		}
	}
}

// An early version of arx kept a personal token of GitHub. arx uses a GitHub
// App now and no page removes that token: the upgrade does.
func TestOpenRemovesTheOldGitHubToken(t *testing.T) {
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:slices.Index(all, oldToken)]
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO secrets (name, value) VALUES ('github', x'00'), ('github-key', x'01');
		INSERT INTO settings (name, value) VALUES ('github', 'octocat'), ('github-app', '42'), ('domain', 'arx.example.com')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrations = all
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var left string
	if err := db.QueryRow("SELECT group_concat(name, ' ') FROM (SELECT name FROM secrets UNION ALL SELECT name FROM settings ORDER BY name)").Scan(&left); err != nil || left != "domain github-app github-key" {
		t.Errorf("after the upgrade: %q, %v, want all but the token", left, err)
	}
}

// A browser keeps what it got from a name after the name moves: the session
// of the admin, a service worker, a cache. The database keeps every name with
// its side, also the names from before this rule, and refuses the other side.
func TestOpenKeepsTheSideOfEachDomain(t *testing.T) {
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:slices.Index(all, origins)]
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const service = "INSERT INTO services(project_id,name,kind,source,volumes,ports,domain) VALUES (1,"
	// The old checks never gave one name to arx and to a service. The upgrade
	// must work for such a database too: arx keeps the name.
	if _, err := db.Exec(`INSERT INTO settings VALUES ('domain','arx.example.com'); INSERT INTO projects(name) VALUES ('Site');` +
		service + `'Web','image','nginx','','8081:80','web.example.com'), (1,'Draft','image','nginx','','',''), (1,'Twin','image','nginx','','8082:80','arx.example.com')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrations = all
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	want := func(sides string) {
		t.Helper()
		var got string
		if err := db.QueryRow("SELECT group_concat(domain||'='||dashboard, ' ') FROM (SELECT * FROM origins ORDER BY domain)").Scan(&got); err != nil || got != sides {
			t.Errorf("sides = %q, %v, want %q", got, err, sides)
		}
	}
	want("arx.example.com=1 web.example.com=0")
	run := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.Exec(statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	refused := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.Exec(statement); err == nil || !strings.Contains(err.Error(), "the other side used this domain") {
				t.Errorf("%s: %v, want a refusal", statement, err)
			}
		}
	}
	const dashboard = "INSERT INTO settings VALUES ('domain',"
	const again = ") ON CONFLICT (name) DO UPDATE SET value = excluded.value"
	run("UPDATE services SET domain='' WHERE name='Twin'")
	refused(
		"UPDATE services SET domain='arx.example.com' WHERE name='Draft'",
		service+"'New','image','nginx','','','arx.example.com')",
		"UPDATE settings SET value='web.example.com' WHERE name='domain'",
		dashboard+"'web.example.com'"+again,
	)
	// The same side again is no move: a save of the same name, and a name that
	// goes from one service to another.
	run(
		dashboard+"'arx.example.com'"+again,
		"UPDATE services SET domain='web.example.com' WHERE name='Web'",
		"UPDATE services SET domain='' WHERE name='Web'",
		"UPDATE services SET domain='web.example.com' WHERE name='Draft'",
	)
	want("arx.example.com=1 web.example.com=0")
	// New names get their side, and keep it after arx and the service leave them.
	run(
		dashboard+"'new.example.com'"+again,
		"UPDATE services SET domain='api.example.com' WHERE name='Web'",
		service+"'Blog','image','nginx','','','blog.example.com')",
		"UPDATE services SET domain='' WHERE name='Web'",
		"DELETE FROM services WHERE name='Blog'",
		"DELETE FROM settings WHERE name='domain'",
	)
	want("api.example.com=0 arx.example.com=1 blog.example.com=0 new.example.com=1 web.example.com=0")
	refused(
		dashboard+"'api.example.com')",
		dashboard+"'blog.example.com'"+again,
		service+"'New','image','nginx','','','new.example.com')",
		"UPDATE services SET domain='new.example.com' WHERE name='Web'",
	)
	run(dashboard+"'arx.example.com')", "UPDATE services SET domain='blog.example.com' WHERE name='Web'")
	// A refusal changes nothing, and another setting is no domain.
	run("INSERT INTO settings VALUES ('other','api.example.com')", "UPDATE settings SET value='web.example.com' WHERE name='other'")
	want("api.example.com=0 arx.example.com=1 blog.example.com=0 new.example.com=1 web.example.com=0")
	var names string
	if err := db.QueryRow("SELECT (SELECT value FROM settings WHERE name='domain')||' '||(SELECT group_concat(domain, ' ') FROM (SELECT domain FROM services WHERE domain<>'' ORDER BY domain))").Scan(&names); err != nil || names != "arx.example.com blog.example.com web.example.com" {
		t.Errorf("names = %q, %v", names, err)
	}
}

// The containers that a database from before this rule has keep their host
// ports: a service with a port that Docker can have holds it after the
// upgrade. A draft has no container.
// A change of the admin forgets the addresses of the good logins, also when
// only the email changes: they can be the addresses of an attacker. The
// database does it, so no code can forget it.
func TestOpenForgetsTheKnownAddressesWhenTheAdminChanges(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO admin (id, email, password) VALUES (1, 'a@example.com', 'hash')"); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"email = 'b@example.com'", "password = 'other'"} {
		if _, err := db.Exec("INSERT INTO login_successes (ip, at) VALUES ('192.0.2.1', 1); UPDATE admin SET " + change); err != nil {
			t.Fatal(err)
		}
		var known int
		if err := db.QueryRow("SELECT count(*) FROM login_successes").Scan(&known); err != nil || known != 0 {
			t.Errorf("known addresses after a new %s = %d, %v, want 0", change, known, err)
		}
	}
}

func TestOpenKeepsTheHostPortsOfTheContainers(t *testing.T) {
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:slices.Index(all, heldPorts)]
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const service = "INSERT INTO services(project_id,name,kind,source,volumes,ports,state) VALUES (1,"
	if _, err := db.Exec(`INSERT INTO projects(name) VALUES ('Site');` +
		service + `'Web','image','nginx','','8081:80','Deployed'), (1,'Old','image','nginx','','8082:80','Stopped'), (1,'Draft','image','nginx','','8083:80','Draft'), (1,'Worker','image','nginx','','','Deployed')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrations = all
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var got string
	if err := db.QueryRow("SELECT group_concat(name||'='||port, ' ') FROM (SELECT name, port FROM held_ports JOIN services ON services.id=service_id ORDER BY port)").Scan(&got); err != nil || got != "Web=8081 Old=8082" {
		t.Errorf("held ports = %q, %v, want those of the services that can have containers", got, err)
	}
	// The ports go with the service.
	if _, err := db.Exec("DELETE FROM services WHERE name='Web'"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT group_concat(port) FROM held_ports").Scan(&got); err != nil || got != "8082" {
		t.Errorf("held ports after the deletion = %q, %v, want 8082", got, err)
	}
}

// The update gives an older database the table of the webhook deliveries. Its
// trigger keeps the newest delivery and the 4096 before it, and a copy of one
// that it has changes nothing.
func TestOpenKeepsTheLastDeliveries(t *testing.T) {
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:slices.Index(all, deliveries)]
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO settings VALUES ('a', 'b')"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	older := len(migrations)
	migrations = all
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if version, settings := state(t, path+lastCopy); version != older || settings != "a" {
		t.Errorf("the copy has version %d and the settings %q, want %d and a", version, settings, older)
	}
	if _, settings := state(t, path); settings != "a" {
		t.Errorf("settings after the update = %q, want a", settings)
	}
	for range 2 {
		if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
			INSERT INTO deliveries(signature) SELECT cast(i AS BLOB) FROM n WHERE i>903 ON CONFLICT DO NOTHING`); err != nil {
			t.Fatal(err)
		}
		var count, oldest int
		if err := db.QueryRow("SELECT count(*), min(cast(cast(signature AS TEXT) AS INTEGER)) FROM deliveries").Scan(&count, &oldest); err != nil || count != 4097 || oldest != 904 {
			t.Errorf("%d deliveries from %d, %v, want 4097 from 904", count, oldest, err)
		}
	}
}
