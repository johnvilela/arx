package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// SessionTime is how long a session lives after the login.
const SessionTime = 24 * time.Hour

const (
	maxFailures = 5
	failureTime = 15 * time.Minute
)

var (
	ErrWrong   = errors.New("the email or the password is wrong")
	ErrTooMany = errors.New("too many failed logins")
)

// Login returns the token of a new session. After 5 failures in 15 minutes
// it refuses the address ip, also with the correct password.
func (a *Auth) Login(ctx context.Context, ip, email, password string) (string, error) {
	// One at a time: parallel requests cannot pass the limit, and only one
	// hash uses its 64 MB of memory.
	a.login.Lock()
	defer a.login.Unlock()

	now := time.Now()
	oldest := now.Add(-failureTime).Unix()
	var failures int
	var adminEmail, stored string
	if err := a.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM login_failures WHERE ip = ? AND at > ?),
		coalesce((SELECT email FROM admin), ''),
		coalesce((SELECT password FROM admin), '')`, ip, oldest).Scan(&failures, &adminEmail, &stored); err != nil {
		return "", err
	}
	if failures >= maxFailures {
		return "", ErrTooMany
	}

	// Always check the password: the time must not tell if the email is right.
	if correct := matches(stored, password); !correct || !strings.EqualFold(email, adminEmail) {
		if _, err := a.db.ExecContext(ctx, `DELETE FROM login_failures WHERE at <= ?1;
			INSERT INTO login_failures (ip, at) VALUES (?2, ?3)`, oldest, ip, now.Unix()); err != nil {
			return "", err
		}
		return "", ErrWrong
	}

	token := rand.Text()
	// The numbers are necessary: each statement counts a plain ? from 1.
	if _, err := a.db.ExecContext(ctx, `DELETE FROM login_failures WHERE ip = ?1;
		DELETE FROM sessions WHERE expires_at <= ?2;
		INSERT INTO sessions (token, expires_at) VALUES (?3, ?4)`,
		ip, now.Unix(), digest(token), now.Add(SessionTime).Unix()); err != nil {
		return "", err
	}
	return token, nil
}

// Valid tells if token has a session that did not end.
func (a *Auth) Valid(ctx context.Context, token string) (valid bool, err error) {
	err = a.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE token = ? AND expires_at > ?)",
		digest(token), time.Now().Unix()).Scan(&valid)
	return valid, err
}

func (a *Auth) Logout(ctx context.Context, token string) error {
	_, err := a.db.ExecContext(ctx, "DELETE FROM sessions WHERE token = ?", digest(token))
	return err
}

// EndOthers ends every session except the one of token. It works in the
// transaction of a change that makes the other sessions unsafe: they end
// with the change, or the change does not happen.
func EndOthers(ctx context.Context, tx *sql.Tx, token string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE token <> ?", digest(token))
	return err
}

// digest hides the token: a copy of the database gives no session. The
// token is random, so it does not need a slow hash.
func digest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
