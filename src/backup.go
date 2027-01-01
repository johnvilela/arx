package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"arx/src/catalog"
	"arx/src/storage"
)

// The encrypted stream holds a header, a key length (zero or 32), the
// key, and one complete SQLite database with no WAL.
const configHeader = "arx config 1\n"

func verifyBackup(ctx context.Context, file string) error {
	dir, err := os.MkdirTemp("", ".arx-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return readBackup(ctx, file, func(r io.Reader) error {
		stream := bufio.NewReader(r)
		header, _ := stream.Peek(len(configHeader))
		if string(header) != configHeader {
			return extractVolume(stream, dir, "")
		}
		stage := filepath.Join(dir, "arx.db")
		if err := unpackConfig(stream, stage); err != nil {
			return err
		}
		// unpackConfig has authenticated the entire stream before SQLite opens it.
		_, err := checkSnapshot(ctx, stage, stage+".key")
		return err
	})
}

func configuration(ctx context.Context, action, path, file string) error {
	dir, err := os.MkdirTemp(filepath.Dir(path), ".arx-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	stage := dir + "/arx.db"
	if action == "backup" {
		return snapshot(ctx, path, stage, file)
	}
	lock, err := storage.Lock(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, suffix := range []string{"", ".key", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("restore needs a new database path with no key or journal files")
		}
	}
	if err := readBackup(ctx, file, func(r io.Reader) error { return unpackConfig(r, stage) }); err != nil {
		return err
	}

	// Only open SQLite after authentication of the entire stream.
	return installConfig(ctx, stage, path)
}

func databaseURI(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath()
}

// VACUUM INTO includes committed changes still in the WAL. Never create
// or migrate the source database, even if the operator mistypes its name.
func snapshot(ctx context.Context, path, stage, file string) error {
	src, err := sql.Open("sqlite", databaseURI(path)+"?mode=ro")
	if err == nil {
		defer src.Close()
		_, err = src.ExecContext(ctx, "VACUUM INTO ?", databaseURI(stage))
	}
	if err != nil {
		return err
	}
	key, err := checkSnapshot(ctx, stage, path+".key")
	if err != nil {
		return err
	}
	f, err := os.Open(stage)
	if err == nil {
		defer f.Close()
		err = writeBackup(ctx, file, func(w io.Writer) error {
			header := append([]byte(configHeader), byte(len(key)))
			_, err := io.Copy(w, io.MultiReader(bytes.NewReader(append(header, key...)), f))
			return err
		})
	}
	return err
}

func checkSnapshot(ctx context.Context, stage, keyPath string) ([]byte, error) {
	var key []byte
	db, err := sql.Open("sqlite", databaseURI(stage)+"?mode=ro")
	if err == nil {
		if err = storage.CheckBackup(ctx, db); err == nil {
			key, err = catalog.BackupKey(ctx, db, keyPath)
		}
		err = errors.Join(err, db.Close())
	}
	return key, err
}

func unpackConfig(r io.Reader, stage string) error {
	var header [len(configHeader) + 1]byte
	_, err := io.ReadFull(r, header[:])
	size := header[len(configHeader)]
	if err != nil || string(header[:len(configHeader)]) != configHeader || size != 0 && size != 32 {
		return errors.New("invalid configuration backup")
	}
	if size != 0 {
		var key [32]byte
		if _, err = io.ReadFull(r, key[:]); err == nil {
			err = stageFile(stage+".key", bytes.NewReader(key[:]))
		}
	}
	if err == nil {
		err = stageFile(stage, r)
	}
	return err
}

func stageFile(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		_, err = io.Copy(f, r)
		err = errors.Join(err, f.Sync(), f.Close())
	}
	return err
}

func installConfig(ctx context.Context, stage, path string) error {
	var key []byte
	db, err := sql.Open("sqlite", databaseURI(stage)+"?mode=rw")
	if err == nil {
		if err = storage.CheckBackup(ctx, db); err == nil {
			key, err = catalog.BackupKey(ctx, db, stage+".key")
		}
		if err == nil {
			// A fresh host has no deployed services. Do not replay a job,
			// accept an old cookie or route traffic to a reused port.
			_, err = db.ExecContext(ctx, `PRAGMA journal_mode=DELETE;
				PRAGMA secure_delete=ON;
				BEGIN;
				DELETE FROM sessions; DELETE FROM login_failures; DELETE FROM jobs;
				DELETE FROM aliases; DELETE FROM held_ports;
				UPDATE services SET published=0,state='Draft',resolved=NULL;
				COMMIT`)
		}
		err = errors.Join(err, db.Close())
	}
	if err != nil {
		return err
	}
	// Link never replaces a file. Make the database visible last.
	if key != nil {
		if err := os.Link(stage+".key", path+".key"); err != nil {
			return err
		}
	}
	err = os.Link(stage, path)
	if err != nil && key != nil {
		os.Remove(path + ".key")
	}
	return err
}
