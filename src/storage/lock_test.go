package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLockKeepsASecondOwnerAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arx.db")
	first, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + ".lock"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file of the lock: %v, %v, want the permissions 600", info, err)
	}
	if second, err := Lock(path); !errors.Is(err, ErrLocked) || second != nil {
		t.Errorf("a second lock = %v, %v, want ErrLocked", second, err)
	}
	// The end of the first owner frees the lock: the file can stay.
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Lock(path)
	if err != nil {
		t.Fatalf("a lock after the end of the first = %v, want nil", err)
	}
	second.Close()
}

// This is not the lock of another owner: the caller must see the difference.
func TestLockFailsWhenFolderIsMissing(t *testing.T) {
	if _, err := Lock(filepath.Join(t.TempDir(), "missing", "arx.db")); err == nil || errors.Is(err, ErrLocked) {
		t.Errorf("Lock = %v, want an error that is not ErrLocked", err)
	}
}
