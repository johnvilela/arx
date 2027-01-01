// Package storage opens the SQLite database.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

// The first migration also runs on a database from before the versions, so
// each of its statements must accept a database that already has it.
const schema = `
	CREATE TABLE IF NOT EXISTS admin (
		id INTEGER PRIMARY KEY CHECK (id = 1), -- only one admin
		email TEXT NOT NULL,
		password TEXT NOT NULL -- Argon2id hash
	) STRICT;
	CREATE TABLE IF NOT EXISTS sessions (
		token BLOB PRIMARY KEY, -- SHA-256 of the token in the cookie
		expires_at INTEGER NOT NULL
	) STRICT, WITHOUT ROWID;
	CREATE TABLE IF NOT EXISTS login_failures (
		ip TEXT NOT NULL,
		at INTEGER NOT NULL
	) STRICT;
	CREATE TABLE IF NOT EXISTS settings (
		name TEXT PRIMARY KEY,
		value TEXT NOT NULL
	) STRICT, WITHOUT ROWID;
	CREATE TABLE IF NOT EXISTS projects (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE
	) STRICT;
	-- Docker resources can outlive the database or share a host with another installation.
	CREATE TABLE IF NOT EXISTS services (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		run_id INTEGER NOT NULL UNIQUE DEFAULT (abs(random())) CHECK (run_id > 0),
		project_id INTEGER NOT NULL REFERENCES projects(id),
		name TEXT NOT NULL COLLATE NOCASE,
		kind TEXT NOT NULL,
		source TEXT NOT NULL,
		env BLOB,
		env_names TEXT NOT NULL DEFAULT '',
		volumes TEXT NOT NULL,
		ports TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'Draft',
		UNIQUE(project_id, name)
	) STRICT;
	-- A new password must end the sessions of the old one in the same step.
	CREATE TRIGGER IF NOT EXISTS admin_changed AFTER UPDATE ON admin BEGIN
		DELETE FROM sessions;
		DELETE FROM login_failures;
	END;
`

// One action on one service. The runner takes the jobs in the order of
// arrival. The index refuses a second waiting job with the same action.
const jobs = `
	CREATE TABLE jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
		action TEXT NOT NULL, -- deploy, start, stop, restart
		trigger TEXT NOT NULL, -- manual, webhook
		note TEXT NOT NULL DEFAULT '', -- for example the commit of a webhook. Never a secret.
		state TEXT NOT NULL DEFAULT 'Queued', -- Queued, Running, Done, Failed, Canceled
		queued_at INTEGER NOT NULL,
		started_at INTEGER,
		finished_at INTEGER
	) STRICT;
	CREATE UNIQUE INDEX jobs_queued ON jobs(service_id, action) WHERE state = 'Queued'
`

// An early version kept a personal token of GitHub. arx uses a GitHub App
// now, and no page removes that token.
const oldToken = "DELETE FROM secrets WHERE name = 'github'; DELETE FROM settings WHERE name = 'github'"

// A browser keeps what it got from a name after the name moves to another
// site: the session of the admin, a service worker, a cache. So a name that
// arx used never goes to a service, and a name that a service used never
// goes to arx. The database keeps every name and refuses the other side
// itself: no code can forget it. A save of the same side changes nothing.
const origins = `
	CREATE TABLE origins (
		domain TEXT PRIMARY KEY,
		dashboard INTEGER NOT NULL -- 1: arx used the name. 0: a service did.
	) STRICT, WITHOUT ROWID;
	INSERT INTO origins SELECT value, 1 FROM settings WHERE name = 'domain' AND value <> '';
	INSERT OR IGNORE INTO origins SELECT domain, 0 FROM services WHERE domain <> '';
	CREATE TRIGGER origin_side BEFORE INSERT ON origins BEGIN
		SELECT RAISE(ABORT, 'the other side used this domain') FROM origins WHERE domain = new.domain AND dashboard <> new.dashboard;
		SELECT RAISE(IGNORE) FROM origins WHERE domain = new.domain;
	END;
	CREATE TRIGGER service_domain_new AFTER INSERT ON services WHEN new.domain <> '' BEGIN
		INSERT INTO origins VALUES (new.domain, 0);
	END;
	CREATE TRIGGER service_domain_changed AFTER UPDATE OF domain ON services WHEN new.domain <> '' BEGIN
		INSERT INTO origins VALUES (new.domain, 0);
	END;
	CREATE TRIGGER dashboard_domain_new AFTER INSERT ON settings WHEN new.name = 'domain' AND new.value <> '' BEGIN
		INSERT INTO origins VALUES (new.value, 1);
	END;
	CREATE TRIGGER dashboard_domain_changed AFTER UPDATE OF value ON settings WHEN new.name = 'domain' AND new.value <> '' BEGIN
		INSERT INTO origins VALUES (new.value, 1);
	END
`

// The host ports that the containers of a service can have: Docker gives a
// stopped container its port again at the next start, also after an edit of
// the settings. The containers of a draft have none.
const heldPorts = `
	CREATE TABLE held_ports (
		service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
		port INTEGER NOT NULL,
		PRIMARY KEY(service_id,port)
	) STRICT, WITHOUT ROWID;
	INSERT INTO held_ports SELECT id, cast(ports AS INTEGER) FROM services WHERE ports<>'' AND state<>'Draft'
`

// The addresses of the good logins. A part of the logins is only for them, so
// a flood of wrong logins from other addresses does not keep the admin out.
// A new password forgets them: they can be the addresses of an attacker.
const loginSuccesses = `
	CREATE TABLE login_successes (
		ip TEXT PRIMARY KEY,
		at INTEGER NOT NULL
	) STRICT, WITHOUT ROWID;
	CREATE TRIGGER admin_changed_addresses AFTER UPDATE ON admin BEGIN
		DELETE FROM login_successes;
	END
`

// The second factor of the admin. Its secret is in secrets with the name
// second-factor, which only the key file can open: a login needs a code
// while it is there. The row here keeps what the logins change. A new secret
// ends the sessions and forgets the addresses of the good logins: they had
// only the password, or the old secret. A new password ends the wait after
// too many wrong codes: the person who tried them knew the old one.
const secondFactor = `
	CREATE TABLE second_factor (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		step INTEGER NOT NULL, -- the time step of the newest code that a login used: a code works one time
		wrong INTEGER NOT NULL, -- the wrong codes of the 24 hours that started at since
		since INTEGER NOT NULL
	) STRICT;
	CREATE TRIGGER second_factor_on AFTER INSERT ON secrets WHEN new.name = 'second-factor' BEGIN
		DELETE FROM sessions;
		DELETE FROM login_successes;
		REPLACE INTO second_factor VALUES (1, 0, 0, 0);
	END;
	CREATE TRIGGER admin_changed_codes AFTER UPDATE ON admin BEGIN
		UPDATE second_factor SET wrong = 0;
	END
`

// The signed webhook deliveries that added a job: each one works one time,
// also after a restart. Only a correct signature adds a row. The trigger
// keeps the newest one and the 4096 before it: a limit of time would let an
// old copy work again. The newest one goes away when it adds no job, and its
// id is then free again: such deliveries cannot push out the others.
const deliveries = `
	CREATE TABLE deliveries (
		id INTEGER PRIMARY KEY, -- without AUTOINCREMENT: the newest id + 1
		signature BLOB NOT NULL UNIQUE -- SHA-256 of the signature
	) STRICT;
	CREATE TRIGGER deliveries_last AFTER INSERT ON deliveries BEGIN
		DELETE FROM deliveries WHERE id < new.id - 4096;
	END
`

// Each start runs the migrations that the database does not have. Never
// change a migration that is in a release: add a new one at the end.
var migrations = []string{
	schema,
	"ALTER TABLE services ADD COLUMN branch TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE services ADD COLUMN cpus TEXT NOT NULL DEFAULT ''; ALTER TABLE services ADD COLUMN memory TEXT NOT NULL DEFAULT ''",
	// Settings that only the key file can open, such as a token.
	"CREATE TABLE secrets (name TEXT PRIMARY KEY, value BLOB NOT NULL) STRICT, WITHOUT ROWID",
	jobs,
	// The secret of the webhook of a service, which only the key file can open.
	"ALTER TABLE services ADD COLUMN hook BLOB",
	// A push to the repository on GitHub deploys the service. A service that
	// is there before this setting stays as it is: the admin turns it on.
	"ALTER TABLE services ADD COLUMN on_push INTEGER NOT NULL DEFAULT 0",
	oldToken,
	`ALTER TABLE projects ADD COLUMN run_id INTEGER CHECK(run_id > 0);
	 CREATE UNIQUE INDEX project_network ON projects(run_id);
	 CREATE TABLE aliases (
	 	service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
		slug TEXT NOT NULL,
		PRIMARY KEY(service_id,slug)
	 ) STRICT, WITHOUT ROWID`,
	"ALTER TABLE services ADD COLUMN resolved BLOB",
	heldPorts,
	`ALTER TABLE services ADD COLUMN domain TEXT NOT NULL DEFAULT '';
 ALTER TABLE services ADD COLUMN published INTEGER NOT NULL DEFAULT 0;
 CREATE UNIQUE INDEX service_domain ON services(domain) WHERE domain<>''`,
	origins,
	"ALTER TABLE services ADD COLUMN health_path TEXT NOT NULL DEFAULT ''",
	loginSuccesses,
	secondFactor,
	deliveries,
}

// lastCopy ends the name of the copy of the database from before its last
// update. The README tells the admin this name.
const lastCopy = ".before-update"

// snapshot writes a copy of the database at path next to it, in the place of
// the copy of the update before. Another connection writes it, because
// VACUUM does not run in a transaction: it reads the database from before
// the transaction of migrate, which has the version that the older arx
// knows. The copy has the sealed secrets of the database: only the owner can
// read it, and it gets its name when it is complete.
func snapshot(ctx context.Context, db *sql.DB, path string) error {
	part := path + lastCopy + ".new"
	// A crash can leave a part. SQLite fills an empty file and keeps its
	// permissions.
	os.Remove(part)
	file, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(part)
	defer file.Close()
	if _, err = db.ExecContext(ctx, "VACUUM INTO ?", uri(part)); err == nil {
		err = file.Sync()
	}
	if err == nil {
		err = os.Rename(part, path+lastCopy)
	}
	return err
}

func migrate(db *sql.DB, path string) error {
	ctx := context.Background()
	// One connection keeps the write lock from the read of the version to the
	// end of the last migration: another arx that opens the same database
	// waits, then reads the new version and makes no copy of it.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var version int
	var used bool
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err == nil {
		err = conn.QueryRowContext(ctx, "SELECT user_version, EXISTS (SELECT 1 FROM sqlite_schema) FROM pragma_user_version").Scan(&version, &used)
	}
	if err == nil {
		err = newer(version)
	}
	// A new database has nothing to lose.
	if err == nil && used && version < len(migrations) {
		if err = snapshot(ctx, db, path); err != nil {
			err = fmt.Errorf("copy the database before the update: %w", err)
		}
	}
	for ; err == nil && version < len(migrations); version++ {
		_, err = conn.ExecContext(ctx, migrations[version]+";PRAGMA user_version = "+strconv.Itoa(version+1))
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "COMMIT")
	}
	// After an error, Open closes the database: that ends the transaction,
	// and the database keeps the version that the older arx knows.
	return err
}

// newer refuses the schema of a newer arx: this arx does not know its tables.
func newer(version int) error {
	if version > len(migrations) {
		return fmt.Errorf("the database is from a newer arx: it has schema version %d, and this arx knows %d", version, len(migrations))
	}
	return nil
}

// CheckVersion refuses the database of a newer arx. It is for a command that
// reads the database without Open.
func CheckVersion(ctx context.Context, db *sql.DB) error {
	var version int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	if err == nil {
		err = newer(version)
	}
	return err
}

// uri is the name of the file at path for SQLite, where the characters
// ? # % have a meaning.
func uri(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath()
}

// Open opens the database at path and creates it when it does not exist.
// Only the owner can read the file: SQLite gives the same permissions to
// the -wal and -shm files.
func Open(path string) (*sql.DB, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	// secure_delete writes zeros over deleted data: a deleted secret does not
	// stay in a free part of the file.
	db, err := sql.Open("sqlite", uri(path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)")
	if err == nil {
		// Before the first write: SQLite copies the permissions then.
		err = errors.Join(file.Chmod(0o600), file.Close())
	}
	if err == nil {
		if err = migrate(db, path); err != nil {
			db.Close()
		}
	}
	if err != nil {
		return nil, err
	}
	// Keep the connections open: to open one is slow. In a load test, 4 gave
	// 3 times more requests than no limit, and more than 4 used only memory.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	// At rest they close: each one keeps 0.25 MB and its copy of the pages
	// that it read. The next request then waits about 5 ms more.
	db.SetConnMaxIdleTime(time.Minute)
	return db, nil
}

// EmptyWAL moves the changes to the database file and empties the WAL file.
// Call it after the deletion of a secret: secure_delete cleans the database
// file, but the old pages in the WAL file have the secret until later
// writes take their place or all connections close. It never fails the
// caller. When another connection uses the database for longer than
// busy_timeout, or on an error, the WAL file stays and the log tells why.
func EmptyWAL(ctx context.Context, db *sql.DB) {
	var busy, pages, moved int
	err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &pages, &moved)
	if err == nil && busy != 0 {
		err = errors.New("the database is in use")
	}
	if err != nil {
		log.Printf("the WAL file of the database keeps its old pages: %v", err)
	}
}
