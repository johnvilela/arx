// Package auth keeps the admin of arx and the sessions.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"runtime/debug"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Auth reads and changes the admin in the database.
type Auth struct {
	db    *sql.DB
	login sync.Mutex
}

func New(db *sql.DB) *Auth { return &Auth{db: db} }

// CheckEmail accepts only a plain address, without a name.
func CheckEmail(email string) error {
	if address, err := mail.ParseAddress(email); err != nil || address.Address != email {
		return errors.New("write a valid email")
	}
	return nil
}

// CheckPassword returns an error that names everything that is missing.
func CheckPassword(password string) error {
	var missing []string
	if utf8.RuneCountInString(password) < 8 {
		missing = append(missing, "at least 8 characters")
	}
	for _, rule := range []struct {
		name string
		is   func(rune) bool
	}{
		{"a number", unicode.IsDigit},
		{"a lower case letter", unicode.IsLower},
		{"an upper case letter", unicode.IsUpper},
		{"a symbol", func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }},
	} {
		if !strings.ContainsFunc(password, rule.is) {
			missing = append(missing, rule.name)
		}
	}
	if missing != nil {
		return errors.New("the password needs " + strings.Join(missing, ", "))
	}
	return nil
}

// SetAdmin creates the admin, or replaces it and ends its sessions. Arx has
// only one admin.
func (a *Auth) SetAdmin(ctx context.Context, email, password string) error {
	if err := errors.Join(CheckEmail(email), CheckPassword(password)); err != nil {
		return err
	}
	salt := make([]byte, 16)
	rand.Read(salt) // It never returns an error.
	_, err := a.db.ExecContext(ctx, `INSERT INTO admin (id, email, password) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET email = excluded.email, password = excluded.password`, email, hash(password, salt))
	return err
}

func (a *Auth) HasAdmin(ctx context.Context) (has bool, err error) {
	err = a.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM admin)").Scan(&has)
	return has, err
}

// hash returns the Argon2id hash of a password in the standard text format.
// The cost is the second recommendation of RFC 9106: 64 MB of memory, 3
// passes and 4 threads.
// shortcut: a new cost makes the old hash invalid, read the cost from the
// stored hash when it must change.
func hash(password string, salt []byte) string {
	const memory, passes, threads = 64 * 1024, 3, 4
	key := argon2.IDKey([]byte(password), salt, passes, memory, threads, 32)
	debug.FreeOSMemory() // Without this, arx keeps the memory for minutes.
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, memory, passes, threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

// matches takes the same time when there is no stored hash, so the time
// does not tell if an admin exists.
func matches(stored, password string) bool {
	var salt []byte
	if fields := strings.Split(stored, "$"); len(fields) == 6 {
		salt, _ = base64.RawStdEncoding.DecodeString(fields[4])
	}
	return subtle.ConstantTimeCompare([]byte(hash(password, salt)), []byte(stored)) == 1
}
