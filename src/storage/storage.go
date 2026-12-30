// Package storage opens the SQLite database.
package storage

import (
	"database/sql"
	"errors"
	"net/url"
	"os"

	_ "modernc.org/sqlite"
)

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
		err = errors.Join(file.Chmod(0o600), file.Close(), db.Ping())
	}
	if err != nil {
		return nil, err
	}
	return db, nil
}
