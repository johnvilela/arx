package auth

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"arx/src/storage"
)

const (
	email    = "admin@example.com"
	password = "Corr3ct-horse"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestCheckPassword(t *testing.T) {
	for password, want := range map[string]string{
		"Abcdef1!":   "",
		"Ábcdéf1€":   "",
		"Abcde1!":    "8 characters",
		"Ábcdé1!":    "8 characters", // 7 characters in 9 bytes
		"Abcdefg!":   "a number",
		"ABCDEF1!":   "a lower case letter",
		"abcdef1!":   "an upper case letter",
		"Abcdefg1":   "a symbol",
		"Abc def 1":  "a symbol",
		"":           "8 characters",
		"abcdefghij": "a number, an upper case letter, a symbol",
	} {
		err := CheckPassword(password)
		if want == "" && err != nil {
			t.Errorf("CheckPassword(%q) = %v, want nil", password, err)
		}
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("CheckPassword(%q) = %v, want %q", password, err, want)
		}
	}
}

func TestCheckEmail(t *testing.T) {
	for email, ok := range map[string]bool{
		"admin@example.com":       true,
		"":                        false,
		"admin":                   false,
		"admin@":                  false,
		"Ana <admin@example.com>": false,
		"a@example.com, b@b.com":  false,
	} {
		if err := CheckEmail(email); (err == nil) != ok {
			t.Errorf("CheckEmail(%q) = %v, want ok = %v", email, err, ok)
		}
	}
}

func TestHashIsStrongArgon2id(t *testing.T) {
	// The command argon2, the reference tool, made this value.
	const want = "$argon2id$v=19$m=65536,t=3,p=4$AQEBAQEBAQEBAQEBAQEBAQ$ehh7DRGLkxmy9ZVIJZ8FTfCT9wYV8q81B/i2XASKSLo"
	stored := hash(password, bytes.Repeat([]byte{1}, 16))
	if stored != want {
		t.Errorf("hash = %q, want %q", stored, want)
	}
	if !matches(stored, password) {
		t.Error("the correct password does not match")
	}
	for _, stored := range []string{stored + "A", stored[:len(stored)-1], "", "$$$$$"} {
		if matches(stored, password) {
			t.Errorf("the password matches %q", stored)
		}
	}
	if matches(stored, password+"x") {
		t.Error("a wrong password matches")
	}
}

// Go keeps free memory for minutes, and a hash uses 64 MB.
func TestHashGivesTheMemoryBack(t *testing.T) {
	hash(password, nil)
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if kept := (m.HeapSys - m.HeapReleased) >> 20; kept > 20 {
		t.Errorf("the program keeps %d MB after a hash, want 20 MB or less", kept)
	}
}

func TestSetAdmin(t *testing.T) {
	db := openDB(t)
	a := New(db)
	if has, err := a.HasAdmin(t.Context()); has || err != nil {
		t.Errorf("HasAdmin of a new database = %v, %v, want false", has, err)
	}

	stored := map[string]bool{}
	// The second call replaces the admin, also with the same password.
	for _, email := range []string{email, "new@example.com"} {
		if err := a.SetAdmin(t.Context(), email, password); err != nil {
			t.Fatal(err)
		}
		var gotEmail, gotPassword string
		if err := db.QueryRow("SELECT email, password FROM admin").Scan(&gotEmail, &gotPassword); err != nil {
			t.Fatal(err)
		}
		if gotEmail != email || !matches(gotPassword, password) {
			t.Errorf("admin = %q, %q, want %q and the hash of the password", gotEmail, gotPassword, email)
		}
		stored[gotPassword] = true
	}
	if len(stored) != 2 {
		t.Error("the same password has the same hash two times: the salt is not random")
	}
	if has, err := a.HasAdmin(t.Context()); !has || err != nil {
		t.Errorf("HasAdmin = %v, %v, want true", has, err)
	}
}

func TestSetAdminRefusesBadInput(t *testing.T) {
	a := New(openDB(t))
	for _, input := range [][2]string{{"admin", password}, {email, "weak"}} {
		if err := a.SetAdmin(t.Context(), input[0], input[1]); err == nil {
			t.Errorf("SetAdmin(%q) = nil, want an error", input)
		}
	}
	if has, _ := a.HasAdmin(t.Context()); has {
		t.Error("the admin was created")
	}
}

func TestErrorsOfTheDatabase(t *testing.T) {
	db := openDB(t)
	a := New(db)
	db.Close()
	if err := a.SetAdmin(t.Context(), email, password); err == nil {
		t.Error("SetAdmin: want an error")
	}
	if _, err := a.HasAdmin(t.Context()); err == nil {
		t.Error("HasAdmin: want an error")
	}
}
