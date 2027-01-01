package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
)

func backupPassword(t *testing.T) {
	t.Helper()
	path := t.TempDir() + "/password"
	if err := os.WriteFile(path, []byte(rand.Text()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARX_BACKUP_PASSWORD_FILE", path)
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
	if _, err := archivePassword(); err == nil {
		t.Fatal("short password")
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
