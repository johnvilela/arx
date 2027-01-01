package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arx/src/storage"
)

const volumeName = "arx-s42_data"

func volumeDB(t *testing.T) string {
	t.Helper()
	path := t.TempDir() + "/arx.db"
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("INSERT INTO projects(id,name) VALUES (1,'app'); INSERT INTO services(id,run_id,project_id,name,kind,source,volumes,ports) VALUES (1,42,1,'db','image','db','data:/var/lib','')")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err := storage.Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	return path
}

func volumeSocket(t *testing.T, dir, containers, driver string) string {
	t.Helper()
	sock := t.TempDir() + "/docker.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("expected all containers")
			}
			io.WriteString(w, containers)
		case "POST /volumes/create", "GET /volumes/" + volumeName:
			if r.Method == "POST" {
				var spec struct {
					Name   string
					Labels map[string]string
				}
				if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec.Name != volumeName || spec.Labels["com.docker.compose.project"] != "arx-s42" || spec.Labels["com.docker.compose.volume"] != "data" {
					t.Errorf("volume create = %v, %v", spec, err)
				}
				w.WriteHeader(201)
			}
			fmt.Fprintf(w, `{"Name":%q,"Driver":%q,"Mountpoint":%q,"Labels":{"com.docker.compose.project":"arx-s42","com.docker.compose.volume":"data"}}`, volumeName, driver, dir)
		default:
			t.Error(r.URL)
			w.WriteHeader(404)
		}
	}))
	return sock
}

func TestVolumeCommand(t *testing.T) {
	backupPassword(t)
	path := volumeDB(t)
	parent := t.TempDir() + "/" + volumeName
	dir := parent + "/_data"
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sock := volumeSocket(t, dir, `[{"State":"exited","Mounts":[{"Name":"arx-s42_data"}]}]`, "local")
	file := t.TempDir() + "/backup"
	run := func(action string) error {
		return volumeCommand(t.Context(), path, sock, []string{action, "1", "data", file})
	}
	data := []byte(strings.Repeat("secret rows", 10000))
	if err := os.WriteFile(dir+"/db", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("backup"); err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(file)
	if err != nil || bytes.Contains(sealed, []byte("secret rows")) {
		t.Fatalf("backup %v", err)
	}
	if err := run("restore"); err == nil {
		t.Fatal("would overwrite volume")
	}
	got, err := os.ReadFile(dir + "/db")
	if err != nil || !bytes.Equal(data, got) {
		t.Fatal("lost file")
	}
	if err := os.Remove(dir + "/db"); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, int64(len(sealed)-1)); err != nil {
		t.Fatal(err)
	}
	if err := run("restore"); err == nil {
		t.Fatal("accepted truncated archive")
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 {
		t.Fatal("left temporary files")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("partial volume")
	}
	if err := os.WriteFile(file, sealed, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("restore"); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(dir + "/db")
	if err != nil || !bytes.Equal(data, got) {
		t.Fatal("failed to restore file")
	}
}

// A newer arx can give another meaning to the tables. The older arx reads
// none of them, and asks Docker for nothing.
func TestVolumeRefusesTheDatabaseOfANewerArx(t *testing.T) {
	path := volumeDB(t)
	db, err := sql.Open("sqlite", databaseURI(path))
	if err == nil {
		_, err = db.Exec("PRAGMA user_version = 99")
		err = errors.Join(err, db.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	// The second service is not there: the refusal comes before that read.
	for _, args := range [][]string{{"backup", "1", "data", "file"}, {"restore", "1", "data", "file"}, {"backup", "2", "data", "file"}} {
		if err := volumeCommand(t.Context(), path, t.TempDir()+"/missing.sock", args); err == nil || !strings.Contains(err.Error(), "the database is from a newer arx") {
			t.Errorf("%v: %v, want a refusal of the database", args, err)
		}
	}
}

func TestVolumeRefused(t *testing.T) {
	path := volumeDB(t)
	dir := filepath.Join(t.TempDir(), volumeName, "_data")
	normal := []string{"backup", "1", "data", "file"}
	test := func(path, sock string, args []string) {
		t.Helper()
		if err := volumeCommand(t.Context(), path, sock, args); err == nil {
			t.Fatal("accepted", args)
		}
	}
	for _, args := range [][]string{nil, {"rm", "1", "data", "file"}, {"backup", "2", "data", "file"}, {"backup", "1", "other", "file"}, {"backup", "1", "../data", "file"}, {"backup", "1;", "data", "file"}} {
		test(path, "", args)
	}
	test(path+"/missing", "", normal)
	test(path, t.TempDir()+"/missing.sock", normal)
	for _, containers := range []string{`[{"State":"running","Mounts":[{"Name":"arx-s42_data"}]}]`, `[{"State":"paused","Labels":{"com.docker.compose.project":"arx-s42"}}]`, "invalid"} {
		test(path, volumeSocket(t, dir, containers, "local"), normal)
	}
	test(path, volumeSocket(t, dir, "[]", "remote"), normal)
	test(path, volumeSocket(t, dir, "[]", "local"), []string{"restore", "1", "data", "file"})
	if err := os.WriteFile(path+"-wal", []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	test(path, "", normal)
	lock, err := storage.Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	test(path, "", normal)
}
