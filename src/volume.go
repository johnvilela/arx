package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"arx/src/deploy"
	"arx/src/docker"
	"arx/src/storage"
)

func volumeID(service, name string) (int64, bool) {
	id, _ := strconv.ParseInt(service, 10, 64)
	return id, id > 0 && strconv.FormatInt(id, 10) == service && deploy.ValidSettings("", name+":/data", "") && !strings.ContainsAny(name, "\n:")
}

func volumeCommand(ctx context.Context, path, socket string, args []string) error {
	if len(args) != 4 || args[0] != "backup" && args[0] != "restore" {
		return errors.New("usage: arx volume backup|restore SERVICE_ID NAME FILE")
	}
	name, file := args[2], args[3]
	id, ok := volumeID(args[1], name)
	if !ok {
		return errors.New("invalid service or volume")
	}
	// As root, never create a lock or SQLite sidecar that the server user
	// cannot open. Require a clean shutdown before reading immutable data.
	lock, err := os.Open(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("stop arx first")
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("start arx and shut it down cleanly first")
		}
	}
	var runID int64
	var volumes string
	db, err := sql.Open("sqlite", databaseURI(path)+"?mode=ro&immutable=1")
	if err == nil {
		// Before any other read: a newer arx can give another meaning to the
		// tables.
		if err = storage.CheckVersion(ctx, db); err != nil {
			db.Close()
			return err
		}
		err = db.QueryRowContext(ctx, "SELECT run_id,volumes FROM services WHERE id=?", id).Scan(&runID, &volumes)
		db.Close()
	}
	if err != nil || runID <= 0 || !deploy.ValidSettings("", volumes, "") || !strings.Contains("\n"+volumes, "\n"+name+":") {
		return errors.New("cannot find this volume on the service")
	}
	project := fmt.Sprintf("arx-s%d", runID)
	restore := args[0] == "restore"
	dir, err := docker.VolumePath(ctx, socket, project, name, restore)
	if err != nil {
		return err
	}
	volume := project + "_" + name
	if !restore {
		return writeBackup(ctx, file, func(w io.Writer) error { return archiveVolume(w, dir, volume) })
	}

	// Stage beside the Docker data directory. Linux rename atomically
	// replaces an empty directory and refuses a non-empty one.
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".arx-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	err = readBackup(ctx, file, func(r io.Reader) error { return extractVolume(r, stage, volume) })
	if err != nil {
		return err
	}
	return syscall.Rename(stage, dir)
}
