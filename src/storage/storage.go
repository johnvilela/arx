// Package storage opens the SQLite database.
package storage

import (
	"database/sql"
	"errors"
	"net/url"
	"os"

	_ "modernc.org/sqlite"
)

// Every start runs the schema, so each statement must accept a database
// that already has it.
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

// Open opens the database at path and creates it when it does not exist.
// Only the owner can read the file: SQLite gives the same permissions to
// the -wal and -shm files.
func Open(path string) (*sql.DB, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err == nil {
		// Before the first write: SQLite copies the permissions then.
		err = errors.Join(file.Chmod(0o600), file.Close())
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err != nil {
		return nil, err
	}
	// Keep the connections open: to open one is slow. In a load test, 4 gave
	// 3 times more requests than no limit, and more than 4 used only memory.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	return db, nil
}
