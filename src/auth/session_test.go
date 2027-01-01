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

// flood starts n logins with a wrong password, each one from its own
// address, and returns their results.
func flood(t *testing.T, a *Auth, n int) <-chan error {
	results := make(chan error, n)
	for i := range n {
		go func() {
			_, err := a.Login(t.Context(), fmt.Sprintf("198.51.100.%d", i), email, "wrong")
			results <- err
		}()
	}
	return results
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

// atOnce returns the next result. A login that waits fails the test.
func atOnce(t *testing.T, results <-chan error) error {
	t.Helper()
	select {
	case err := <-results:
		return err
	case <-time.After(time.Second):
		t.Fatal("no answer in 1 second: the login waits")
		return nil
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

// Many requests at the same time must not pass the limit.
func TestLoginLimitHoldsForParallelRequests(t *testing.T) {
	a := withAdmin(t)
	a.login.Lock() // They all pass the count of the failures before the first hash.
	results := make(chan error, 12)
	for range cap(results) {
		go func() {
			_, err := a.Login(t.Context(), ip, email, "wrong")
			results <- err
		}()
	}
	for range cap(results) - strangerWaiting {
		if err := atOnce(t, results); !errors.Is(err, ErrBusy) {
			t.Fatalf("a login without a place = %v, want ErrBusy", err)
		}
	}
	a.login.Unlock()
	wrong, tooMany := 0, 0
	for range strangerWaiting {
		switch err := <-results; {
		case errors.Is(err, ErrWrong):
			wrong++
		case errors.Is(err, ErrTooMany):
			tooMany++
		}
	}
	if wrong != 5 || tooMany != strangerWaiting-5 {
		t.Errorf("%d passwords were checked and %d logins were refused after the wait, want 5 and %d", wrong, tooMany, strangerWaiting-5)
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
	results := make(chan error, 2)
	for _, input := range [][2]string{{"", password}, {email, ""}} {
		go func() {
			_, err := a.Login(t.Context(), ip, input[0], input[1])
			results <- err
		}()
		if err := atOnce(t, results); !errors.Is(err, ErrWrong) {
			t.Errorf("Login(%q) = %v, want ErrWrong", input, err)
		}
	}
}

// The attack: many addresses, each one below its own limit. Only some logins
// wait for the hash, the others get the answer at once. The last places are
// only for the addresses of good logins: the admin is not kept out.
func TestLoginRefusesAtOnceWhenThePlacesAreTaken(t *testing.T) {
	a := withAdmin(t)
	login(t, a)    // The address of the admin is known now.
	a.login.Lock() // A hash that does not end.
	const extra = 40
	strangers := flood(t, a, strangerWaiting+extra)
	for range extra {
		if err := atOnce(t, strangers); !errors.Is(err, ErrBusy) {
			t.Fatalf("a login without a place = %v, want ErrBusy", err)
		}
	}
	// The correct password opens no place.
	admin := make(chan error, 1+maxWaiting-strangerWaiting+1)
	go func() {
		_, err := a.Login(t.Context(), "203.0.113.1", email, password)
		admin <- err
	}()
	if err := atOnce(t, admin); !errors.Is(err, ErrBusy) {
		t.Errorf("the correct password from a new address = %v, want ErrBusy", err)
	}
	// The address of the admin has its places, and not more.
	for range maxWaiting - strangerWaiting + 1 {
		go func() {
			_, err := a.Login(t.Context(), ip, email, password)
			admin <- err
		}()
	}
	if err := atOnce(t, admin); !errors.Is(err, ErrBusy) {
		t.Errorf("a login of the known address without a place = %v, want ErrBusy", err)
	}

	a.login.Unlock()
	for range maxWaiting - strangerWaiting {
		if err := <-admin; err != nil {
			t.Errorf("the login of the admin during the flood = %v, want nil", err)
		}
	}
	for range strangerWaiting {
		if err := <-strangers; !errors.Is(err, ErrWrong) {
			t.Errorf("a login of the flood that had a place = %v, want ErrWrong", err)
		}
	}
}

// The attack without a queue: many addresses, one after the other. They get
// a part of the hashes of one minute. The rest is for the addresses of good
// logins, and nobody gets more than the hashes of one minute.
func TestLoginLimitsTheHashesOfOneMinute(t *testing.T) {
	a := withAdmin(t)
	login(t, a) // The address of the admin is known now.
	checked := 0
	for i := range 2 * maxHashes {
		_, err := a.Login(t.Context(), fmt.Sprintf("198.51.100.%d", i), email, "wrong")
		if errors.Is(err, ErrWrong) {
			checked++
		} else if !errors.Is(err, ErrBusy) {
			t.Fatalf("a login of the flood = %v, want ErrWrong or ErrBusy", err)
		}
	}
	// One hash was the login of the admin.
	if checked != strangerHashes-1 {
		t.Errorf("%d passwords of the flood were checked, want %d", checked, strangerHashes-1)
	}
	// Nobody checked the other passwords, so they are no failures.
	var failures int
	if err := a.db.QueryRow("SELECT count(*) FROM login_failures").Scan(&failures); err != nil || failures != checked {
		t.Errorf("failures = %d, %v, want %d", failures, err, checked)
	}
	// A wrong password does not make an address known, and the correct
	// password from a new address gets no hash.
	for _, address := range []string{"198.51.100.0", "203.0.113.1"} {
		if _, err := a.Login(t.Context(), address, email, password); !errors.Is(err, ErrBusy) {
			t.Errorf("the correct password from %s = %v, want ErrBusy", address, err)
		}
	}

	for range maxHashes - strangerHashes {
		login(t, a)
	}
	if _, err := a.Login(t.Context(), ip, email, password); !errors.Is(err, ErrBusy) {
		t.Errorf("a login of the known address after the hashes of the minute = %v, want ErrBusy", err)
	}

	a.since = a.since.Add(-time.Minute) // A minute later.
	if _, err := a.Login(t.Context(), "203.0.113.1", email, password); err != nil {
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
