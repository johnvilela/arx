package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// backupPassword makes the password of the command in the README:
// openssl rand -base64 32.
func backupPassword(t *testing.T) {
	t.Helper()
	random := make([]byte, 32)
	rand.Read(random)
	passwordFile(t, base64.StdEncoding.EncodeToString(random)+"\n")
}

func passwordFile(t *testing.T, content string) {
	t.Helper()
	path := t.TempDir() + "/password"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", path)
}

// An older arx made archives with a password from 16 bytes. Each one stays
// readable with its password, and a new archive needs 24 bytes.
func TestOldPassword(t *testing.T) {
	ctx := t.Context()
	backupPassword(t)
	// A backup leaves a WAL file beside the database of a stopped arx, and a
	// volume command refuses that: the two get a database each.
	path, stopped := volumeDB(t), volumeDB(t)
	dir := t.TempDir() + "/" + volumeName + "/_data"
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sock := volumeSocket(t, dir, "[]", "local")
	arx := func(db string, args ...string) error {
		return run(ctx, args, env(map[string]string{"ARX_DB": db, "ARX_DOCKER_SOCKET": sock}), nil, io.Discard)
	}
	file := t.TempDir() + "/archive"
	var config []byte
	if err := errors.Join(arx(path, "backup", file), readBackup(ctx, file, func(r io.Reader) (err error) {
		config, err = io.ReadAll(r)
		return err
	})); err != nil {
		t.Fatal(err)
	}
	// The older arx encrypted in the same way.
	const old = "0123456789abcdef"
	passwordFile(t, old)
	if err := errors.Join(
		encryptBackup(ctx, file+".config", old, func(w io.Writer) error { _, err := w.Write(config); return err }),
		encryptBackup(ctx, file+".volume", old, func(w io.Writer) error { return archiveVolume(w, dir, volumeName) }),
	); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{
		{path, "verify", file + ".config"}, {path, "verify", file + ".volume"},
		{t.TempDir() + "/arx.db", "restore", file + ".config"}, {stopped, "volume", "restore", "1", "data", file + ".volume"},
	} {
		if err := arx(command[0], command[1:]...); err != nil {
			t.Fatalf("%v with a password of 16 bytes: %v", command[1:], err)
		}
	}
	// The refusal is the same for two passwords that share no byte: it shows
	// no part of a password.
	var refusal string
	for _, pass := range []string{old, "ghijklmnopqrstuvwxyz,.-"} {
		passwordFile(t, pass)
		for _, command := range [][]string{{path, "backup", file + ".new"}, {stopped, "volume", "backup", "1", "data", file + ".new"}} {
			err := arx(command[0], command[1:]...)
			if err == nil || !strings.Contains(err.Error(), "24 bytes") || refusal != "" && err.Error() != refusal {
				t.Fatalf("%v with a password of %d bytes = %v, want a refusal that tells the 24 bytes", command[1:], len(pass), err)
			}
			refusal = err.Error()
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(file)); err != nil || len(entries) != 3 {
		t.Fatal("a refused backup left files", entries, err)
	}
	passwordFile(t, strings.Repeat("p", 24))
	if err := arx(path, "backup", file+".new"); err != nil {
		t.Fatalf("backup with a password of 24 bytes: %v", err)
	}
}

func TestEncryptedArchive(t *testing.T) {
	backupPassword(t)
	file := t.TempDir() + "/backup"
	payload := bytes.Repeat([]byte("private data"), 12000)
	if err := writeBackup(t.Context(), file, func(w io.Writer) error { _, err := w.Write(payload); return err }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	data, err := os.ReadFile(file)
	if err != nil || bytes.Contains(data, payload[:128]) {
		t.Fatal("unprotected backup", err)
	}
	read := func() error {
		return readBackup(t.Context(), file, func(r io.Reader) error {
			b, err := io.ReadAll(r)
			if err == nil && !bytes.Equal(payload, b) {
				t.Fatal("changed data")
			}
			return err
		})
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	for i, bad := range [][]byte{data[:10], data[:len(data)-1], append(bytes.Clone(data), 1), bytes.Clone(data)} {
		if i == 3 {
			bad[len(bad)/2] ^= 1
		}
		if err := os.WriteFile(file, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if read() == nil {
			t.Fatal("accepted damaged backup")
		}
	}
}

func TestArchiveFailures(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	file := dir + "/archive"
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", "")
	if writeBackup(ctx, file, nil) == nil || readBackup(ctx, file, nil) == nil {
		t.Fatal("missing password")
	}
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", dir)
	if _, err := archivePassword(); err == nil {
		t.Fatal("directory")
	}
	if err := os.WriteFile(file, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", file)
	if _, err := archivePassword(); err == nil || !strings.Contains(err.Error(), "24 bytes") {
		t.Fatal("short password", err)
	}
	backupPassword(t)
	if readBackup(ctx, file+"missing", nil) == nil || writeBackup(ctx, file+"/file", nil) == nil {
		t.Fatal("invalid paths")
	}
	if writeBackup(ctx, file, func(io.Writer) error { return io.ErrUnexpectedEOF }) == nil {
		t.Fatal("lost failure")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary file", entries, err)
	}
}

func TestBackupFilesMustBeRegular(t *testing.T) {
	backupPassword(t)
	link := t.TempDir() + "/link"
	if err := os.Symlink(os.Getenv("ARX_BACKUP_PASSWORD_FILE"), link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(os.Getenv("ARX_BACKUP_PASSWORD_FILE"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := archivePassword(); err == nil {
		t.Fatal("accepted readable password")
	}
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", link)
	if _, err := archivePassword(); err == nil {
		t.Fatal("followed a password symlink")
	}
	pipe := t.TempDir() + "/pipe"
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openBackupFile(pipe); err == nil {
		t.Fatal("accepted a pipe")
	}
}

func TestCancelVolumeTransfer(t *testing.T) {
	backupPassword(t)
	path := t.TempDir() + "/archive"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := writeBackup(ctx, path, func(w io.Writer) error {
		cancel()
		_, err := w.Write([]byte("more"))
		if !errors.Is(err, context.Canceled) {
			t.Errorf("write after cancel = %v", err)
		}
		return err
	}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := writeBackup(t.Context(), path, func(w io.Writer) error { _, err := w.Write([]byte("more")); return err }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	err := readBackup(ctx, path, func(r io.Reader) error {
		cancel()
		_, err := io.ReadAll(r)
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel = %v", err)
	}
}
