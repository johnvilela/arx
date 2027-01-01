package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	token, err := a.Login(t.Context(), ip, email, password)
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

// start begins a login and returns when the login has a place or an answer.
// The channel gives the answer. While the test holds the lock of the hash, a
// login with a place waits there: the channel stays empty.
func start(ctx context.Context, a *Auth, address, password string) <-chan error {
	a.places.Lock()
	before := a.waiting
	a.places.Unlock()
	result := make(chan error, 1)
	go func() {
		_, err := a.Login(ctx, address, email, password)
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
	if _, err := a.Login(t.Context(), ip, email, password); !errors.Is(err, ErrWrong) {
		t.Errorf("Login with the old password = %v, want ErrWrong", err)
	}
}

// The command arx admin is another program: it can set a new password while
// a login with the old one is in its hash. The new password ends the sessions
// of the old one, so this login gets none, and its address is not known.
func TestLoginRefusesAnOldPasswordAfterTheChange(t *testing.T) {
	a := withAdmin(t)
	// The change comes after the hash and before the new session: the login
	// deletes this old session first, and the trigger changes the admin then.
	if _, err := a.db.Exec(`INSERT INTO sessions (token, expires_at) VALUES (x'00', 1);
		CREATE TRIGGER change AFTER DELETE ON sessions WHEN old.token = x'00' BEGIN
			UPDATE admin SET password = 'the hash of a new password';
		END`); err != nil {
		t.Fatal(err)
	}
	if token, err := a.Login(t.Context(), ip, email, password); token != "" || !errors.Is(err, ErrWrong) {
		t.Errorf("Login with the old password = %q, %v, want ErrWrong", token, err)
	}
	var sessions, known int
	if err := a.db.QueryRow("SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM login_successes)").Scan(&sessions, &known); err != nil || sessions != 0 || known != 0 {
		t.Errorf("sessions and known addresses after the change = %d, %d, %v, want 0 and 0", sessions, known, err)
	}
}

func TestLoginRefusesWrongInput(t *testing.T) {
	for _, input := range [][2]string{{email, "Wr0ng-password"}, {"other@example.com", password}, {"", ""}} {
		a := withAdmin(t)
		if token, err := a.Login(t.Context(), ip, input[0], input[1]); token != "" || !errors.Is(err, ErrWrong) {
			t.Errorf("Login(%q) = %q, %v, want ErrWrong", input, token, err)
		}
	}
	// A server without an admin accepts nobody.
	if token, err := New(openDB(t)).Login(t.Context(), ip, email, password); token != "" || !errors.Is(err, ErrWrong) {
		t.Errorf("Login without an admin = %q, %v, want ErrWrong", token, err)
	}
	// Email addresses do not depend on the case.
	if _, err := withAdmin(t).Login(t.Context(), ip, "Admin@Example.com", password); err != nil {
		t.Errorf("Login with another case = %v, want nil", err)
	}
}

func TestLoginStopsAfterFiveFailures(t *testing.T) {
	a := withAdmin(t)
	fail := func(times int) {
		for range times {
			if _, err := a.Login(t.Context(), ip, email, "wrong"); !errors.Is(err, ErrWrong) {
				t.Fatalf("Login = %v, want ErrWrong", err)
			}
		}
	}
	fail(4)
	login(t, a) // A good login starts the count again.
	fail(5)
	if _, err := a.Login(t.Context(), ip, email, password); !errors.Is(err, ErrTooMany) {
		t.Errorf("Login after 5 failures = %v, want ErrTooMany", err)
	}
	if _, err := a.Login(t.Context(), "192.0.2.2", email, password); err != nil {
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
	if _, err := a.Login(t.Context(), Local, email, password); !errors.Is(err, ErrTooMany) {
		t.Errorf("Login through the tunnel after 5 failures = %v, want ErrTooMany", err)
	}
}

// The attack of one address: it closes each connection after the login has
// its place. The hash counts for the minute, so the failure must count for
// the address. Without this, the address never has 5 failures and uses the
// hashes of all the others.
func TestLoginCountsAVisitorWhoWentAway(t *testing.T) {
	a := withAdmin(t)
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
	// After its 5 failures the address gets no place and no hash.
	for range 2 * maxHashes {
		if _, err := a.Login(t.Context(), ip, email, password); !errors.Is(err, ErrTooMany) {
			t.Fatalf("Login after 5 failures = %v, want ErrTooMany", err)
		}
	}
	if _, err := a.Login(t.Context(), "192.0.2.2", email, password); err != nil {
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
		if _, err := a.Login(t.Context(), ip, input[0], input[1]); !errors.Is(err, ErrWrong) {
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
	// The minute started 30 seconds ago and had n hashes. A slow test does
	// not end the minute: each step starts from here.
	used := func(n int) { a.since, a.hashes = time.Now().Add(-30*time.Second), n }
	try := func(address, password string) error {
		_, err := a.Login(t.Context(), address, email, password)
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
}

// Only a good login makes an address known, for 30 days. A new password
// starts from zero: the known addresses can be the ones of an attacker.
func TestKnownAddress(t *testing.T) {
	a := withAdmin(t)
	known := func(address string) bool {
		t.Helper()
		known, _, _, err := a.state(t.Context(), address)
		if err != nil {
			t.Fatal(err)
		}
		return known
	}
	if _, err := a.Login(t.Context(), ip, email, "wrong"); !errors.Is(err, ErrWrong) {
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
		if _, err := a.Login(t.Context(), address, email, password); err != nil {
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
	if token, err := a.Login(t.Context(), ip, email, password); token != "" || err == nil {
		t.Errorf("Login = %q, %v, want an error", token, err)
	}
	// Without the count of the failures there is no limit.
	if _, err := a.Login(t.Context(), ip, email, "wrong"); err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %v, want the error of the database", err)
	}
}

func TestSessionErrorsOfTheDatabase(t *testing.T) {
	a := New(openDB(t))
	a.db.Close()
	if _, err := a.Login(t.Context(), ip, email, password); err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %v, want the error of the database", err)
	}
	if ok, err := a.Valid(t.Context(), "x"); ok || err == nil {
		t.Error("Valid: want an error")
	}
	if err := a.Logout(t.Context(), "x"); err == nil {
		t.Error("Logout: want an error")
	}
}
