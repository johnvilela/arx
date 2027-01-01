package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const ip = "192.0.2.1"

// withAdmin returns an Auth that has the admin.
func withAdmin(t *testing.T) *Auth {
	t.Helper()
	a := New(openDB(t))
	if err := a.SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}
	return a
}

func login(t *testing.T, a *Auth) string {
	t.Helper()
	token, err := a.Login(t.Context(), ip, email, password, "")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func wantValid(t *testing.T, a *Auth, token string, want bool) {
	t.Helper()
	if got, err := a.Valid(t.Context(), token); got != want || err != nil {
		t.Errorf("Valid = %v, %v, want %v", got, err, want)
	}
}

// journal returns the lines that Login writes for the journal of arx.
func journal(a *Auth) *[]string {
	lines := new([]string)
	a.Note = func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }
	return lines
}

// start begins a login and returns when the login has a place or an answer.
// The channel gives the answer. While the test holds the lock of the hash, a
// login with a place waits there: the channel stays empty.
func start(ctx context.Context, a *Auth, address, password string) <-chan error {
	return startWithCode(ctx, a, address, password, "")
}

// startWithCode is start with a code of the second factor.
func startWithCode(ctx context.Context, a *Auth, address, password, code string) <-chan error {
	a.places.Lock()
	before := a.waiting
	a.places.Unlock()
	result := make(chan error, 1)
	go func() {
		_, err := a.Login(ctx, address, email, password, code)
		result <- err
	}()
	for {
		a.places.Lock()
		waiting := a.waiting
		a.places.Unlock()
		if waiting > before || len(result) == 1 {
			return result
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSessionLivesUntilLogout(t *testing.T) {
	a := withAdmin(t)
	first, second := login(t, a), login(t, a)
	if first == second || len(first) < 26 {
		t.Errorf("tokens = %q, %q, want two long random values", first, second)
	}
	wantValid(t, a, first, true)
	wantValid(t, a, "", false)
	wantValid(t, a, first+"x", false)

	if err := a.Logout(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	wantValid(t, a, first, false)
	wantValid(t, a, second, true)
}

func TestSessionTokenIsNotInTheDatabase(t *testing.T) {
	a := withAdmin(t)
	token := login(t, a)
	var stored string
	if err := a.db.QueryRow("SELECT hex(token) || token FROM sessions").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, token) {
		t.Error("a copy of the database gives a valid session")
	}
}

func TestSessionEnds(t *testing.T) {
	a := withAdmin(t)
	token := login(t, a)
	var left int64
	if err := a.db.QueryRow("SELECT expires_at - ? FROM sessions", time.Now().Unix()).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left < 86390 || left > 86400 {
		t.Errorf("the session ends in %d seconds, want 24 hours", left)
	}
	if _, err := a.db.Exec("UPDATE sessions SET expires_at = ?", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	wantValid(t, a, token, false)

	login(t, a) // It deletes the old session.
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("sessions = %d, want 1", count)
	}
}

// A change that makes the sessions unsafe ends them in its own transaction:
// all of them end with the change, or none. The session that makes the change
// stays.
func TestEndOthersKeepsOnlyOneSession(t *testing.T) {
	a := withAdmin(t)
	kept, other := login(t, a), login(t, a)
	end := func(finish func(*sql.Tx) error) {
		t.Helper()
		tx, err := a.db.BeginTx(t.Context(), nil)
		if err == nil {
			err = EndOthers(t.Context(), tx, kept)
		}
		if err == nil {
			err = finish(tx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	end((*sql.Tx).Rollback) // The change failed.
	wantValid(t, a, other, true)
	end((*sql.Tx).Commit)
	wantValid(t, a, kept, true)
	wantValid(t, a, other, false)

	tx, err := a.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if err := EndOthers(t.Context(), tx, kept); err == nil {
		t.Error("EndOthers after the end of the transaction: want an error")
	}
}

func TestNewPasswordEndsTheSessions(t *testing.T) {
	a := withAdmin(t)
	token := login(t, a)
	if err := a.SetAdmin(t.Context(), email, "a different long phrase"); err != nil {
		t.Fatal(err)
	}
	wantValid(t, a, token, false)
	if _, err := a.Login(t.Context(), ip, email, password, ""); !errors.Is(err, ErrWrong) {
		t.Errorf("Login with the old password = %v, want ErrWrong", err)
	}
}

// The command arx admin is another program: it can set a new password while
// a login with the old one is in its hash. The new password ends the sessions
// of the old one, so this login gets none, and its address is not known.
func TestLoginRefusesAnOldPasswordAfterTheChange(t *testing.T) {
	a := withAdmin(t)
	lines := journal(a)
	// The change comes after the hash and before the new session: the login
	// deletes this old session first, and the trigger changes the admin then.
	if _, err := a.db.Exec(`INSERT INTO sessions (token, expires_at) VALUES (x'00', 1);
		CREATE TRIGGER change AFTER DELETE ON sessions WHEN old.token = x'00' BEGIN
			UPDATE admin SET password = 'the hash of a new password';
		END`); err != nil {
		t.Fatal(err)
	}
	if token, err := a.Login(t.Context(), ip, email, password, ""); token != "" || !errors.Is(err, ErrWrong) {
		t.Errorf("Login with the old password = %q, %v, want ErrWrong", token, err)
	}
	var sessions, known int
	if err := a.db.QueryRow("SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM login_successes)").Scan(&sessions, &known); err != nil || sessions != 0 || known != 0 {
		t.Errorf("sessions and known addresses after the change = %d, %d, %v, want 0 and 0", sessions, known, err)
	}
	// The journal has what it is: not a good login, and not a wrong password.
	if want := []string{"login from 192.0.2.1: refused, the admin or its second factor changed while arx checked the password"}; !slices.Equal(*lines, want) {
		t.Errorf("the journal = %q, want %q", *lines, want)
	}
}

func TestLoginRefusesWrongInput(t *testing.T) {
	for _, input := range [][2]string{{email, "Wr0ng-password"}, {"other@example.com", password}, {"", ""}} {
		a := withAdmin(t)
		if token, err := a.Login(t.Context(), ip, input[0], input[1], ""); token != "" || !errors.Is(err, ErrWrong) {
			t.Errorf("Login(%q) = %q, %v, want ErrWrong", input, token, err)
		}
	}
	// A server without an admin accepts nobody.
	if token, err := New(openDB(t)).Login(t.Context(), ip, email, password, ""); token != "" || !errors.Is(err, ErrWrong) {
		t.Errorf("Login without an admin = %q, %v, want ErrWrong", token, err)
	}
	// Email addresses do not depend on the case.
	if _, err := withAdmin(t).Login(t.Context(), ip, "Admin@Example.com", password, ""); err != nil {
		t.Errorf("Login with another case = %v, want nil", err)
	}
}

func TestLoginStopsAfterFiveFailures(t *testing.T) {
	a := withAdmin(t)
	fail := func(times int) {
		for range times {
			if _, err := a.Login(t.Context(), ip, email, "wrong", ""); !errors.Is(err, ErrWrong) {
				t.Fatalf("Login = %v, want ErrWrong", err)
			}
		}
	}
	fail(4)
	login(t, a) // A good login starts the count again.
	fail(5)
	if _, err := a.Login(t.Context(), ip, email, password, ""); !errors.Is(err, ErrTooMany) {
		t.Errorf("Login after 5 failures = %v, want ErrTooMany", err)
	}
	if _, err := a.Login(t.Context(), "192.0.2.2", email, password, ""); err != nil {
		t.Errorf("Login from another address = %v, want nil", err)
	}

	if _, err := a.db.Exec("UPDATE login_failures SET at = at - 900"); err != nil {
		t.Fatal(err)
	}
	fail(1) // It deletes the old failures.
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM login_failures").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("failures = %d, want 1", count)
	}
	login(t, a)
}

// Many requests at the same time must not pass the limit. The SSH tunnel has
// the most places, and the same limit of failures as every address.
func TestLoginLimitHoldsForParallelRequests(t *testing.T) {
	a := withAdmin(t)
	a.login.Lock() // They all pass the count of the failures before the first hash.
	var results [8]<-chan error
	for i := range results {
		results[i] = start(t.Context(), a, Local, "wrong")
	}
	a.login.Unlock()
	wrong, tooMany := 0, 0
	for _, result := range results {
		switch err := <-result; {
		case errors.Is(err, ErrWrong):
			wrong++
		case errors.Is(err, ErrTooMany):
			tooMany++
		}
	}
	if wrong != 5 || tooMany != 3 {
		t.Errorf("%d passwords were checked and %d logins were refused after the wait, want 5 and 3", wrong, tooMany)
	}
	if _, err := a.Login(t.Context(), Local, email, password, ""); !errors.Is(err, ErrTooMany) {
		t.Errorf("Login through the tunnel after 5 failures = %v, want ErrTooMany", err)
	}
}

// The attack of one address: it closes each connection after the login has
// its place. The hash counts for the minute, so the failure must count for
// the address. Without this, the address never has 5 failures and uses the
// hashes of all the others.
func TestLoginCountsAVisitorWhoWentAway(t *testing.T) {
	a := withAdmin(t)
	lines := journal(a)
	a.since = time.Now().Add(time.Hour) // The minute does not end in this test.
	for range 5 {
		a.login.Lock()
		ctx, cancel := context.WithCancel(t.Context())
		result := start(ctx, a, ip, "wrong")
		cancel() // The visitor goes away while the login waits for the hash.
		a.login.Unlock()
		if err := <-result; !errors.Is(err, ErrWrong) {
			t.Fatalf("the login of a visitor who went away = %v, want ErrWrong", err)
		}
	}
	// The journal has each of these logins too, and the block.
	if want := []string{
		"login from 192.0.2.1: wrong email or password, 1 of 5",
		"login from 192.0.2.1: wrong email or password, 2 of 5",
		"login from 192.0.2.1: wrong email or password, 3 of 5",
		"login from 192.0.2.1: wrong email or password, 4 of 5",
		"login from 192.0.2.1: wrong email or password, 5 of 5",
		"192.0.2.1 is blocked: 5 wrong logins in 15 minutes",
	}; !slices.Equal(*lines, want) {
		t.Errorf("the journal:\n%s\nwant:\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}
	// After its 5 failures the address gets no place and no hash.
	for range 2 * maxHashes {
		if _, err := a.Login(t.Context(), ip, email, password, ""); !errors.Is(err, ErrTooMany) {
			t.Fatalf("Login after 5 failures = %v, want ErrTooMany", err)
		}
	}
	if _, err := a.Login(t.Context(), "192.0.2.2", email, password, ""); err != nil {
		t.Errorf("Login from another address = %v, want nil", err)
	}
}

// Nobody has an empty email or an empty password: the answer needs no hash,
// no place and no database.
func TestLoginWithAnEmptyFieldDoesNotWait(t *testing.T) {
	a := withAdmin(t)
	a.login.Lock() // A hash that does not end.
	a.db.Close()
	for _, input := range [][2]string{{"", password}, {email, ""}} {
		if _, err := a.Login(t.Context(), ip, input[0], input[1], ""); !errors.Is(err, ErrWrong) {
			t.Errorf("Login(%q) = %v, want ErrWrong", input, err)
		}
	}
}

// The attack: many addresses, each one below its own limit. 6 logins wait
// for the hash, and every other login gets the answer at once. 2 more places
// are only for the addresses of good logins and for the SSH tunnel: the
// admin is not kept out.
func TestLoginRefusesAtOnceWhenThePlacesAreTaken(t *testing.T) {
	a := withAdmin(t)
	login(t, a)    // The address of the admin is known now.
	a.login.Lock() // A hash that does not end.
	// The answer comes while the hash of another login runs, so no timer is
	// necessary: a login that waits has a place.
	refused := func(address, password string) {
		t.Helper()
		select {
		case err := <-start(t.Context(), a, address, password):
			if !errors.Is(err, ErrBusy) {
				t.Errorf("the login from %s = %v, want ErrBusy", address, err)
			}
		default:
			t.Errorf("the login from %s has a place and waits, want ErrBusy", address)
		}
	}
	var waiting []<-chan error
	for i := range 6 {
		waiting = append(waiting, start(t.Context(), a, fmt.Sprintf("198.51.100.%d", i), "wrong"))
	}
	for i := range 10 {
		refused(fmt.Sprintf("203.0.113.%d", i), "wrong")
	}
	// The correct password opens no place, and the loopback address is an
	// address like the others: only the name Local is the tunnel.
	refused("203.0.113.10", password)
	refused("127.0.0.1", password)
	for _, address := range []string{ip, Local} {
		waiting = append(waiting, start(t.Context(), a, address, password))
	}
	refused(ip, password)
	refused(Local, password)

	a.login.Unlock()
	for i, result := range waiting {
		if err := <-result; i < 6 && !errors.Is(err, ErrWrong) {
			t.Errorf("login %d of the flood, which had a place = %v, want ErrWrong", i+1, err)
		} else if i >= 6 && err != nil {
			t.Errorf("a login of the admin during the flood = %v, want nil", err)
		}
	}
}

// The attack without a queue: many addresses, one after the other. They get
// 15 of the 20 hashes of one minute. The other 5 are only for the addresses
// of good logins and for the SSH tunnel, and nobody gets hash 21.
func TestLoginLimitsTheHashesOfOneMinute(t *testing.T) {
	a := withAdmin(t)
	login(t, a) // The address of the admin is known now.
	lines := journal(a)
	// The minute started 30 seconds ago and had n hashes. A slow test does
	// not end the minute: each step starts from here.
	used := func(n int) { a.since, a.hashes = time.Now().Add(-30*time.Second), n }
	try := func(address, password string) error {
		_, err := a.Login(t.Context(), address, email, password, "")
		return err
	}
	used(14)
	if err := try("198.51.100.1", "wrong"); !errors.Is(err, ErrWrong) {
		t.Fatalf("hash 15 of the minute, for the flood = %v, want ErrWrong", err)
	}
	// A wrong password does not make an address known, and the correct
	// password from a new address gets no hash. The loopback address is an
	// address like the others: only the name Local is the tunnel.
	used(a.hashes)
	for address, password := range map[string]string{"198.51.100.2": "wrong", "198.51.100.1": password, "203.0.113.1": password, "127.0.0.1": password} {
		if err := try(address, password); !errors.Is(err, ErrBusy) {
			t.Errorf("hash 16 of the minute, for %s = %v, want ErrBusy", address, err)
		}
	}
	// Nobody checked these passwords, so they are no failures.
	var failures int
	if err := a.db.QueryRow("SELECT count(*) FROM login_failures").Scan(&failures); err != nil || failures != 1 {
		t.Errorf("failures = %d, %v, want 1", failures, err)
	}

	// Nobody logged in through the tunnel before: it needs no good login.
	if err := try(Local, password); err != nil {
		t.Errorf("hash 16 of the minute, for the tunnel = %v, want nil", err)
	}
	used(19)
	login(t, a)
	used(a.hashes)
	for _, address := range []string{ip, Local} {
		if err := try(address, password); !errors.Is(err, ErrBusy) {
			t.Errorf("hash 21 of the minute, for %s = %v, want ErrBusy", address, err)
		}
	}

	a.since = time.Now().Add(-time.Minute) // The minute is over.
	if err := try("203.0.113.1", password); err != nil {
		t.Errorf("a login from a new address in the next minute = %v, want nil", err)
	}
	// Only the passwords that arx checked are in the journal: the logins
	// without a hash do not fill it. The tunnel has its name there.
	if want := []string{
		"login from 198.51.100.1: wrong email or password, 1 of 5",
		"login from local: ok",
		"login from 192.0.2.1: ok",
		"login from 203.0.113.1: ok",
	}; !slices.Equal(*lines, want) {
		t.Errorf("the journal:\n%s\nwant:\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}
}

// Only a good login makes an address known, for 30 days. A new password
// starts from zero: the known addresses can be the ones of an attacker.
func TestKnownAddress(t *testing.T) {
	a := withAdmin(t)
	known := func(address string) bool {
		t.Helper()
		state, err := a.state(t.Context(), address)
		if err != nil {
			t.Fatal(err)
		}
		return state.known
	}
	if _, err := a.Login(t.Context(), ip, email, "wrong", ""); !errors.Is(err, ErrWrong) {
		t.Fatalf("Login = %v, want ErrWrong", err)
	}
	if known(ip) {
		t.Error("a failed login made the address known")
	}
	login(t, a)
	if !known(ip) || known("192.0.2.2") {
		t.Errorf("known after a good login: %v, and another address: %v, want true and false", known(ip), known("192.0.2.2"))
	}

	if _, err := a.db.Exec("UPDATE login_successes SET at = at - 30 * 86400"); err != nil {
		t.Fatal(err)
	}
	if known(ip) {
		t.Error("the address is known 30 days after its last good login")
	}
	// A good login deletes the old addresses.
	for _, want := range []string{"192.0.2.2", "192.0.2.1,192.0.2.2"} {
		address, _, _ := strings.Cut(want, ",")
		if _, err := a.Login(t.Context(), address, email, password, ""); err != nil {
			t.Fatal(err)
		}
		var addresses string
		if err := a.db.QueryRow("SELECT group_concat(ip ORDER BY ip) FROM login_successes").Scan(&addresses); err != nil || addresses != want {
			t.Errorf("the known addresses = %q, %v, want %q", addresses, err, want)
		}
	}

	if err := a.SetAdmin(t.Context(), email, "a different long phrase"); err != nil {
		t.Fatal(err)
	}
	if known(ip) || known("192.0.2.2") {
		t.Error("an address is known after a new password")
	}
}

func TestLoginFailsWhenItCannotWrite(t *testing.T) {
	a := withAdmin(t)
	if _, err := a.db.Exec(`
		CREATE TRIGGER a BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'full'); END;
		CREATE TRIGGER b BEFORE INSERT ON login_failures BEGIN SELECT RAISE(ABORT, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	if token, err := a.Login(t.Context(), ip, email, password, ""); token != "" || err == nil {
		t.Errorf("Login = %q, %v, want an error", token, err)
	}
	// Without the count of the failures there is no limit.
	if _, err := a.Login(t.Context(), ip, email, "wrong", ""); err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %v, want the error of the database", err)
	}
}

func TestSessionErrorsOfTheDatabase(t *testing.T) {
	a := New(openDB(t))
	a.db.Close()
	if _, err := a.Login(t.Context(), ip, email, password, ""); err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %v, want the error of the database", err)
	}
	if ok, err := a.Valid(t.Context(), "x"); ok || err == nil {
		t.Error("Valid: want an error")
	}
	if err := a.Logout(t.Context(), "x"); err == nil {
		t.Error("Logout: want an error")
	}
}

// The journal has the address and the result of each login that checked the
// password, and the block of an address. It has no text of the form: the
// email of a stranger can be a password, or the start of a false line.
func TestLoginWritesTheJournal(t *testing.T) {
	a := withAdmin(t)
	lines := journal(a)
	tokens := []string{login(t, a), login(t, a)}
	const stranger, evil = "198.51.100.1", "mallory@example.com\n2027/01/01 00:00:00 login from 203.0.113.9: ok"
	for range maxFailures {
		if _, err := a.Login(t.Context(), stranger, evil, "Wr0ng-password", ""); !errors.Is(err, ErrWrong) {
			t.Fatalf("Login = %v, want ErrWrong", err)
		}
	}
	// Anybody can send these without an end, and arx checks no password for
	// them: they make no line here. The server counts the refused logins.
	if _, err := a.Login(t.Context(), stranger, email, password, ""); !errors.Is(err, ErrTooMany) {
		t.Fatalf("Login from a blocked address = %v, want ErrTooMany", err)
	}
	if _, err := a.Login(t.Context(), ip, evil, "", ""); !errors.Is(err, ErrWrong) {
		t.Fatalf("Login without a password = %v, want ErrWrong", err)
	}
	// The line is true after the update too: the table of the good logins is
	// new and empty then, and the admin is the same.
	const first = ": ok, the first good login that arx knows: the admin is new or changed, or arx had no record of logins before its update"
	if want := []string{
		"login from 192.0.2.1" + first,
		"login from 192.0.2.1: ok",
		"login from 198.51.100.1: wrong email or password, 1 of 5",
		"login from 198.51.100.1: wrong email or password, 2 of 5",
		"login from 198.51.100.1: wrong email or password, 3 of 5",
		"login from 198.51.100.1: wrong email or password, 4 of 5",
		"login from 198.51.100.1: wrong email or password, 5 of 5",
		// The block ends when the first of the 5 is 15 minutes old: the line
		// does not say how long it is.
		"198.51.100.1 is blocked: 5 wrong logins in 15 minutes",
	}; !slices.Equal(*lines, want) {
		t.Errorf("the journal:\n%s\nwant:\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}

	// The command `arx admin` is another program: it does not write to the
	// journal of the server. It ends the sessions, so a login comes next, and
	// that line tells the change.
	const changed = "a different long phrase"
	if err := a.SetAdmin(t.Context(), email, changed); err != nil {
		t.Fatal(err)
	}
	token, err := a.Login(t.Context(), "192.0.2.2", email, changed, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := (*lines)[len(*lines)-1]; got != "login from 192.0.2.2"+first {
		t.Errorf("the login after a change of the admin = %q, want the line that tells the change", got)
	}
	// An admin that comes back after more than 30 days is not a new one.
	if _, err := a.db.Exec("UPDATE login_successes SET at = at - 31 * 86400"); err != nil {
		t.Fatal(err)
	}
	again, err := a.Login(t.Context(), "192.0.2.2", email, changed, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := (*lines)[len(*lines)-1]; got != "login from 192.0.2.2: ok" {
		t.Errorf("the login after 31 days = %q, want a usual line", got)
	}
	for _, secret := range append(tokens, token, again, password, changed, "Wr0ng-password", "mallory", "203.0.113.9", "$argon2id") {
		if text := strings.Join(*lines, "\n"); strings.Contains(text, secret) {
			t.Errorf("the journal has %q, a secret or a text of the form:\n%s", secret, text)
		}
	}
}

// The home page shows the logins: the last good login of each address of the
// last 30 days, and the wrong logins of the last 15 minutes, from the newest.
func TestLogins(t *testing.T) {
	a := New(openDB(t))
	if logins, err := Logins(t.Context(), a.db); err != nil || len(logins) != 0 {
		t.Errorf("Logins of a new database = %v, %v, want none", logins, err)
	}
	now := time.Now().Unix()
	if _, err := a.db.Exec(`INSERT INTO login_successes (ip, at) VALUES ('192.0.2.1', ?1 - 60), ('2001:db8:1:2::/64', ?1 - 30 * 86400 + 60), ('192.0.2.3', ?1 - 30 * 86400);
		INSERT INTO login_failures (ip, at) VALUES ('198.51.100.1', ?1 - 50), ('198.51.100.1', ?1 - 40), ('198.51.100.2', ?1 - 900),
			('198.51.100.3', ?1 - 34), ('198.51.100.3', ?1 - 33), ('198.51.100.3', ?1 - 32), ('198.51.100.3', ?1 - 31), ('198.51.100.3', ?1 - 30)`, now); err != nil {
		t.Fatal(err)
	}
	logins, err := Logins(t.Context(), a.db)
	if want := []Login{
		{"198.51.100.3", now - 30, 5},
		{"198.51.100.1", now - 40, 2},
		{"192.0.2.1", now - 60, 0},
		{"2001:db8:1:2::/64", now - 30*86400 + 60, 0},
	}; err != nil || !slices.Equal(logins, want) {
		t.Fatalf("Logins = %v, %v, want %v", logins, err, want)
	}
	if !logins[0].Blocked() || logins[1].Blocked() || logins[2].Blocked() {
		t.Error("Blocked: want it only for the address with 5 wrong logins")
	}
	if got := (Login{At: 1798761600}).When(); got != "2027-01-01 00:00 UTC" {
		t.Errorf("When = %q, want the time in UTC", got)
	}

	// The attack: wrong logins from many addresses. They do not push the good
	// logins out of the list, and the list stays short.
	for i := range 40 {
		if _, err := a.db.Exec(`INSERT INTO login_failures (ip, at) VALUES (?1, ?3 - ?2); INSERT INTO login_successes (ip, at) VALUES (?1, ?3 - 100 - ?2)`,
			fmt.Sprintf("203.0.113.%d", i), i, now); err != nil {
			t.Fatal(err)
		}
	}
	logins, err = Logins(t.Context(), a.db)
	good, wrong := 0, 0
	for _, login := range logins {
		if login.Failures == 0 {
			good++
		} else {
			wrong++
		}
	}
	if err != nil || good != 10 || wrong != 10 || logins[0] != (Login{"203.0.113.0", now, 1}) || !slices.Contains(logins, Login{"192.0.2.1", now - 60, 0}) {
		t.Errorf("Logins during a flood = %v, %v, want the 10 newest of each kind", logins, err)
	}

	// A row that arx cannot read, then no table.
	if _, err := a.db.Exec("DROP TABLE login_failures; CREATE TABLE login_failures (ip, at); INSERT INTO login_failures VALUES (NULL, ?)", now); err != nil {
		t.Fatal(err)
	}
	if _, err := Logins(t.Context(), a.db); err == nil {
		t.Error("Logins with a row without an address: want an error")
	}
	a.db.Close()
	if _, err := Logins(t.Context(), a.db); err == nil {
		t.Error("Logins without a database: want an error")
	}
}
