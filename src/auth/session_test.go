package auth

import (
	"database/sql"
	"errors"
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
	if token, err := New(openDB(t)).Login(t.Context(), ip, "", ""); token != "" || !errors.Is(err, ErrWrong) {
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
	results := make(chan error)
	for range 12 {
		go func() {
			_, err := a.Login(t.Context(), ip, email, "wrong")
			results <- err
		}()
	}
	wrong := 0
	for range 12 {
		if errors.Is(<-results, ErrWrong) {
			wrong++
		}
	}
	if wrong != 5 {
		t.Errorf("%d passwords were checked, want 5", wrong)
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
