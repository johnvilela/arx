package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"

	"arx/src/catalog"
)

// SessionTime is how long a session lives after the login.
const SessionTime = 24 * time.Hour

const (
	maxFailures = 5
	failureTime = 15 * time.Minute

	// The limits for all addresses together: an attacker with many addresses
	// stays below the limit of each one. A part is only for the known
	// addresses, the ones of the good logins of the last 30 days, and for
	// Local: a flood from other addresses does not keep the admin out.
	//
	// The owner kept the 15 hashes of the other addresses on 2027-01-01.
	// Review this number if admins get "Too many logins" from a new address
	// in normal use. A higher number makes it cost an attacker more to keep
	// such an admin out, and it protects the CPU of a small VPS less.
	maxWaiting, strangerWaiting = 8, 6   // logins that wait for the hash or run it
	maxHashes, strangerHashes   = 20, 15 // in one minute
	knownTime                   = 30 * 24 * time.Hour
)

// Local is the name, in the place of an address, of a login that came to this
// server itself and not through the proxy: the SSH tunnel that the installer
// shows. It always has the part of the known addresses, so this way in stays
// open during a flood. It is no address: no visitor of the proxy can have it.
const Local = "local"

var (
	ErrWrong   = errors.New("the email or the password is wrong")
	ErrTooMany = errors.New("too many failed logins")
	ErrBusy    = errors.New("too many logins at the same time")
)

// unchanged is true in SQL while the admin and the second factor are the ones
// that state read: the same hash of the password, ?1, and the same sealed
// secret, ?3, or none. Each seal is new, so a secret that comes back is a
// change too.
const unchanged = `EXISTS (SELECT 1 FROM admin WHERE password = ?1)
	AND (SELECT value FROM secrets WHERE name = ?2) IS ?3`

// Login returns the token of a new session. After 5 failures in 15 minutes
// it refuses the address ip, also with the correct password. It waits for 7
// hashes at the most: without a place it returns ErrBusy at once. The code
// is the one of the second factor: without a second factor it counts for
// nothing.
// The journal gets a line for each password that Login checked, also when
// the visitor went away: the hashes of a minute limit them. A login that it
// refused before makes no line here, because anybody can send such logins
// without an end. The SSH tunnel has its name, Local, in the lines. With a
// second factor, the lines tell when the password was correct and the code
// was not: this is how the admin sees that somebody has the password. Only
// the correct password makes these lines, and they never have a code.
func (a *Auth) Login(ctx context.Context, ip, email, password, code string) (string, error) {
	// Before the wait, the checks that cost little. Nobody has an empty email
	// or an empty password.
	if email == "" || password == "" {
		return "", ErrWrong
	}
	s, err := a.state(ctx, ip)
	if err != nil {
		return "", err
	}
	if !a.enter(s.known || ip == Local) {
		return "", ErrBusy
	}
	defer a.leave()
	// The login has its hash of this minute: it must get its result, also
	// when the visitor goes away. Without this, a visitor who closes each
	// connection uses the hashes and never has a failure.
	ctx = context.WithoutCancel(ctx)

	// One at a time: only one hash uses its 64 MB of memory. The logins that
	// waited together read the failures again here, so parallel requests
	// cannot pass the limit of the address.
	a.login.Lock()
	defer a.login.Unlock()
	if s, err = a.state(ctx, ip); err != nil {
		return "", err
	}

	// Before the password: an error of the key file does not tell if the
	// password is right. The state has the sealed secret from before this
	// one: a new secret between the two is a change, see unchanged.
	secret, err := catalog.Secret(ctx, a.db, factorName)
	if err != nil {
		return "", err
	}

	now := time.Now()
	codesSince := now.Add(-wrongCodeTime).Unix()
	// Always check the password: the time must not tell if the email is right.
	correct := matches(s.password, password) && strings.EqualFold(email, s.email)
	// The command arx admin is another program: during the hash it can set a
	// new password, or turn the second factor on or off. The login checked
	// another admin then: it uses no code and opens no session, also when
	// the password is enough after the change. This is no good login and no
	// failure of the address, and the line says what it is.
	overtaken := func() (string, error) {
		a.Note("login from %s: refused, the admin or its second factor changed while arx checked the password", ip)
		return "", ErrWrong
	}
	// The second factor. Nobody must learn which one was wrong, the password
	// or the code: the answer is the same, and a wrong password does the same
	// work in the database as a wrong code. Only the journal has the problem.
	problem := "wrong email or password"
	var guess, closed bool
	if secret != "" {
		var step int64 // 0: no code is good.
		if correct {
			step = codeStep([]byte(secret), code, now)
			// Only a guess counts for the limit of all addresses: 6 digits
			// that are the code of no step near now. Another form is never a
			// code. And a code of a step that is not newer than the last one
			// of a login is a second use, or the clock went back. So the
			// admin cannot close the login alone.
			guess = step == 0 && len(code) == 6 && strings.Trim(code, "0123456789") == ""
			// No code, not 6 digits, or a code that a login used before.
			problem = "correct password without a new code of the second factor"
			if guess {
				problem = "correct password, wrong code of the second factor"
			}
		}
		// A code works one time: of the logins with one code, also when they
		// come together, only the first one finds an older step. The code
		// counts as used also when the login is closed: a person who guessed
		// it then cannot keep it for later. The step is used before the
		// session is there, and not together with it: when arx cannot write
		// the session, the code is used and the admin waits for the next
		// one. No session is ever there without its used step.
		var used bool
		err := a.db.QueryRowContext(ctx, `UPDATE second_factor SET step = iif(`+unchanged+`, ?4, step) WHERE step < ?4
			RETURNING step = ?4, wrong >= ?5 AND since > ?6`, s.password, factorName, s.sealed, step, maxWrongCodes, codesSince).Scan(&used, &closed)
		if errors.Is(err, sql.ErrNoRows) {
			correct = false
		} else if err != nil {
			return "", err
		} else if !used {
			return overtaken()
		}
	}
	if !correct {
		// The 24 hours of the wrong codes start with the first one, and the
		// next 24 hours with the first one after them.
		if _, err := a.db.ExecContext(ctx, `DELETE FROM login_failures WHERE at <= ?1;
			INSERT INTO login_failures (ip, at) VALUES (?2, ?3);
			UPDATE second_factor SET wrong = iif(since > ?4, wrong, 0) + ?5, since = iif(since > ?4 OR NOT ?5, since, ?3)`,
			now.Add(-failureTime).Unix(), ip, now.Unix(), codesSince, guess); err != nil {
			return "", err
		}
		a.Note("login from %s: %s, %d of %d", ip, problem, s.failures+1, maxFailures)
		if guess && s.wrong+1 == maxWrongCodes {
			a.Note("the login is closed for all addresses: %d wrong codes of the second factor in 24 hours", maxWrongCodes)
		}
		// The block ends when the first of these failures is 15 minutes old:
		// that can be soon, so the line names no time.
		if s.failures+1 == maxFailures {
			a.Note("%s is blocked: %d wrong logins in 15 minutes", ip, maxFailures)
		}
		return "", ErrWrong
	}
	// Only the correct password with a correct code gets this answer: it
	// tells a stranger nothing.
	if closed {
		a.Note("login from %s: correct password and code, refused: the login is closed", ip)
		return "", ErrClosed
	}

	token := rand.Text()
	// The numbers are necessary: each statement counts a plain ? from 1.
	// A new password and a new secret delete the sessions and the known
	// addresses, and the last two statements write nothing after a change:
	// they need the admin and the second factor that this login checked.
	result, err := a.db.ExecContext(ctx, `DELETE FROM login_failures WHERE ip = ?4;
		DELETE FROM sessions WHERE expires_at <= ?5;
		DELETE FROM login_successes WHERE at <= ?8;
		REPLACE INTO login_successes (ip, at) SELECT ?4, ?5 WHERE `+unchanged+`;
		INSERT INTO sessions (token, expires_at) SELECT ?6, ?7 WHERE `+unchanged,
		s.password, factorName, s.sealed, ip, now.Unix(), digest(token), now.Add(SessionTime).Unix(), now.Add(-knownTime).Unix())
	if err != nil {
		return "", err
	}
	if sessions, _ := result.RowsAffected(); sessions == 0 {
		return overtaken()
	}
	// The command `arx admin` is another program, and systemd does not keep
	// what it writes. It forgets the addresses and ends the sessions: the
	// next good login is here, and its line tells the change. The update to
	// the first version with the table of the good logins gives the same
	// line one time, with the same admin: the line names the two causes.
	line := "ok"
	if s.first {
		line = "ok, the first good login that arx knows: the admin is new or changed, or arx had no record of logins before its update"
	}
	a.Note("login from %s: %s", ip, line)
	return token, nil
}

// state is what a login needs.
type state struct {
	failures int  // The failures of the address in the last 15 minutes.
	known    bool // The address had a good login in the last 30 days.
	first    bool // arx knows no good login: see the line of Login.
	// The admin, with the hash of its password.
	email, password string
	sealed          []byte // The secret of the second factor as it is in the database. nil: it is off.
	wrong           int    // The wrong codes of the second factor in their 24 hours.
}

// state reads what a login needs. After 5 failures in 15 minutes the error
// is ErrTooMany.
func (a *Auth) state(ctx context.Context, ip string) (s state, err error) {
	now := time.Now()
	err = a.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM login_failures WHERE ip = ?1 AND at > ?2),
		EXISTS (SELECT 1 FROM login_successes WHERE ip = ?1 AND at > ?3),
		NOT EXISTS (SELECT 1 FROM login_successes),
		coalesce((SELECT email FROM admin), ''),
		coalesce((SELECT password FROM admin), ''),
		(SELECT value FROM secrets WHERE name = ?4),
		coalesce((SELECT wrong FROM second_factor WHERE since > ?5), 0)`,
		ip, now.Add(-failureTime).Unix(), now.Add(-knownTime).Unix(), factorName, now.Add(-wrongCodeTime).Unix()).Scan(
		&s.failures, &s.known, &s.first, &s.email, &s.password, &s.sealed, &s.wrong)
	if err == nil && s.failures >= maxFailures {
		err = ErrTooMany
	}
	return s, err
}

// enter takes a place and one hash of this minute for a login. When there is
// none, it returns false and the login must not wait. The minute starts with
// a login: no timer runs at rest.
func (a *Auth) enter(known bool) bool {
	a.places.Lock()
	defer a.places.Unlock()
	if now := time.Now(); now.Sub(a.since) >= time.Minute {
		a.since, a.hashes = now, 0
	}
	waiting, hashes := maxWaiting, maxHashes
	if !known {
		waiting, hashes = strangerWaiting, strangerHashes
	}
	if a.waiting >= waiting || a.hashes >= hashes {
		return false
	}
	a.waiting++
	a.hashes++
	return true
}

func (a *Auth) leave() {
	a.places.Lock()
	a.waiting--
	a.places.Unlock()
}

// Login is what the home page shows of the logins of one address.
type Login struct {
	Address  string
	At       int64 // The last one, in seconds since 1970.
	Failures int   // The wrong logins of the last 15 minutes. 0: a good login.
}

// When returns the time of the login. The server does not know the time
// zone of the reader.
func (l Login) When() string { return time.Unix(l.At, 0).UTC().Format("2006-01-02 15:04 UTC") }

// Blocked tells that arx refuses the logins of the address now.
func (l Login) Blocked() bool { return l.Failures >= maxFailures }

// Logins returns what arx keeps of the logins, from the newest: the last
// good login of each address of the last 30 days, and the wrong logins of
// each address of the last 15 minutes. It returns 10 of each kind at the
// most: a flood of wrong logins does not push the good ones out.
func Logins(ctx context.Context, db *sql.DB) (logins []Login, err error) {
	now := time.Now()
	rows, err := db.QueryContext(ctx, `SELECT * FROM (SELECT ip, at, 0 FROM login_successes WHERE at > ?1 ORDER BY at DESC LIMIT 10)
		UNION ALL SELECT * FROM (SELECT ip, max(at), count(*) FROM login_failures WHERE at > ?2 GROUP BY ip ORDER BY 2 DESC LIMIT 10)
		ORDER BY 2 DESC`, now.Add(-knownTime).Unix(), now.Add(-failureTime).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var login Login
		if err := rows.Scan(&login.Address, &login.At, &login.Failures); err != nil {
			return nil, err
		}
		logins = append(logins, login)
	}
	return logins, rows.Err()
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
