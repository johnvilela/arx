package catalog

import (
	"os"
	"testing"
)

func TestBackupKey(t *testing.T) {
	ctx := t.Context()
	db, path := database(t)
	key := path + ".key"
	if got, err := BackupKey(ctx, db, key); err != nil || got != nil {
		t.Fatalf("empty database: %v", err)
	}
	ids, _ := twoServices(t, db)
	if _, err := NewHook(ctx, db, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(ctx, db, "test", "secret"); err != nil {
		t.Fatal(err)
	}
	if got, err := BackupKey(ctx, db, key); err != nil || len(got) != 32 {
		t.Fatalf("valid key: %v", err)
	}
	if _, err := db.Exec("UPDATE services SET hook=x'00' WHERE id=?", ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := BackupKey(ctx, db, key); err == nil {
		t.Fatal("accepted damaged webhook secret")
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := BackupKey(ctx, db, key); !os.IsNotExist(err) {
		t.Fatalf("missing key: %v", err)
	}
	db.Close()
	if _, err := BackupKey(ctx, db, key); err == nil {
		t.Fatal("accepted closed database")
	}
}
