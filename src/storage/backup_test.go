package storage

import (
	"testing"
)

func TestCheckBackup(t *testing.T) {
	db, err := Open(t.TempDir() + "/arx.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := CheckBackup(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version=0"); err != nil {
		t.Fatal(err)
	}
	if err := CheckBackup(t.Context(), db); err == nil {
		t.Fatal("accepted incompatible backup")
	}
}
