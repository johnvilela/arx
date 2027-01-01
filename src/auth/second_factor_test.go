package auth

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"arx/src/storage"
)

// codeIn returns the code that the app of the admin shows in some steps of
// 30 seconds from now. A login is slow, and the next step can start before
// its check. So the tests log in with the code of this step, which is the
// step before then, and with the code of the next step.
func codeIn(secret []byte, steps int64) string {
	return Code(secret, time.Now().Unix()/30+steps)
}

// wrongCode returns a code that the secret does not make near this moment.
func wrongCode(secret []byte) string {
	var near []string
	for steps := range int64(5) {
		near = append(near, codeIn(secret, steps-2))
	}
	for n := 0; ; n++ {
		if code := fmt.Sprintf("%06d", n); !slices.Contains(near, code) {
			return code
		}
	}
}

var addresses atomic.Int64

// newAddress returns an address without failures: no address of these tests
// comes near its own limit.
func newAddress() string {
	return fmt.Sprintf("2001:db8:0:%x::/64", addresses.Add(1))
}

// withSecondFactor returns an Auth that has the admin with the second
// factor on, and the secret that the app of the admin has.
func withSecondFactor(t *testing.T) (*Auth, []byte) {
	t.Helper()
	a, secret := withAdmin(t), NewSecret()
	if err := a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)); err != nil {
		t.Fatal(err)
	}
	return a, secret
}

// wantLogin logs in with the correct password and this code, from a new
// address, and checks the error.
func wantLogin(t *testing.T, a *Auth, code string, want error) {
	t.Helper()
	if token, err := a.Login(t.Context(), newAddress(), email, password, code); !errors.Is(err, want) || (token != "") != (want == nil) {
		t.Errorf("Login with the code %q = %q, %v, want %v", code, token, err, want)
	}
}

// wrongCodes returns how many wrong codes count for the limit.
func wrongCodes(t *testing.T, a *Auth) (count int) {
	t.Helper()
	if err := a.db.QueryRow("SELECT wrong FROM second_factor").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// during makes a change come while the next login is in its hash: after
// Login read the database, and before it writes. The command arx admin is
// another program, and it can change the database at this moment.
func during(t *testing.T, change func() error) {
	t.Helper()
	hash := matches
	t.Cleanup(func() { matches = hash })
	matches = func(stored, password string) bool {
		matches = hash
		correct := hash(stored, password)
		if err := change(); err != nil {
			t.Error(err)
		}
		return correct
	}
}

// The test values of RFC 6238, appendix B, for SHA-1: their last 6 digits.
func TestCodeIsTheOneOfRFC6238(t *testing.T) {
	secret := []byte("12345678901234567890")
	for at, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471",
		1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got := Code(secret, at/30); got != want {
			t.Errorf("the code at the second %d = %q, want %q", at, got, want)
		}
	}
}

func TestNewSecretIsRandom(t *testing.T) {
	first, second := NewSecret(), NewSecret()
	if len(first) != 20 || bytes.Equal(first, second) || bytes.Equal(first, make([]byte, 20)) {
		t.Errorf("secrets = %x, %x, want two random values of 160 bits", first, second)
	}
}

// The clock of a phone can be some seconds wrong: the code of the step
// before and the code of the step after are good. Not more: each step that
// arx accepts is one more chance for a guess.
func TestCodeStepAcceptsOneStepBeforeAndAfter(t *testing.T) {
	// Not random: two codes of a random secret are the same one time in a
	// million.
	secret := []byte("12345678901234567890")
	const step = 50_000_000
	now := time.Unix(step*30+29, 0)
	for steps, want := range map[int64]int64{-3: 0, -2: 0, -1: step - 1, 0: step, 1: step + 1, 2: 0, 3: 0} {
		if got := codeStep(secret, Code(secret, step+steps), now); got != want {
			t.Errorf("the step of the code of %d steps from now = %d, want %d", steps, got, want)
		}
	}
	for _, code := range []string{"", "12345", "1234567", "abcdef", Code(secret, step)[:5], Code(secret, step) + "0", " " + Code(secret, step), Code([]byte("the secret of another"), step)} {
		if got := codeStep(secret, code, now); got != 0 {
			t.Errorf("the step of the code %q = %d, want none", code, got)
		}
	}
}

// The regression test of the audit (ARX-04): the correct password without
// the code of this moment opens nothing, and the failure counts for the
// address like a wrong password.
func TestLoginNeedsTheCodeOfTheSecondFactor(t *testing.T) {
	a, secret := withSecondFactor(t)
	for name, code := range map[string]string{
		"no code":                    "",
		"a wrong code":               wrongCode(secret),
		"an old code":                codeIn(secret, -3),
		"the code of another secret": codeIn(NewSecret(), 0),
	} {
		address := newAddress()
		if token, err := a.Login(t.Context(), address, email, password, code); token != "" || !errors.Is(err, ErrWrong) {
			t.Errorf("Login with the correct password and %s = %q, %v, want ErrWrong", name, token, err)
		}
		var failures int
		if err := a.db.QueryRow("SELECT count(*) FROM login_failures WHERE ip = ?", address).Scan(&failures); err != nil || failures != 1 {
			t.Errorf("the failures of the address after %s = %d, %v, want 1", name, failures, err)
		}
	}
	// The code does not help a wrong password.
	if _, err := a.Login(t.Context(), newAddress(), email, "a wrong password", codeIn(secret, 0)); !errors.Is(err, ErrWrong) {
		t.Errorf("Login with a wrong password and the code = %v, want ErrWrong", err)
	}
	wantLogin(t, a, codeIn(secret, 0), nil)
}

// The regression test of the audit (ARX-04): a code works one time, also
// after a restart of arx.
func TestACodeWorksOneTime(t *testing.T) {
	a, secret := withSecondFactor(t)
	code := codeIn(secret, 0)
	wantLogin(t, a, code, nil)
	// The attack: a person who saw the code of the admin sends it again.
	wantLogin(t, a, code, ErrWrong)

	var path string
	if err := a.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	a.db.Close()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := New(db)
	wantLogin(t, restarted, code, ErrWrong)
	// A code from before the last one that a login used, which no login
	// used: it is old.
	wantLogin(t, restarted, codeIn(secret, -1), ErrWrong)
	wantLogin(t, restarted, codeIn(secret, 1), nil)
}

// Two requests with one code come together, each one to its own Auth: no
// mutex puts them in a row, and only one gets a session.
func TestOneCodeOpensOneOfTheLoginsThatComeTogether(t *testing.T) {
	a, secret := withSecondFactor(t)
	code := codeIn(secret, 0)
	results := make(chan error, 4)
	for range cap(results) {
		other := New(a.db)
		go func() {
			_, err := other.Login(t.Context(), newAddress(), email, password, code)
			results <- err
		}()
	}
	good := 0
	for range cap(results) {
		if err := <-results; err == nil {
			good++
		} else if !errors.Is(err, ErrWrong) {
			t.Errorf("a login with the code of another login = %v, want ErrWrong", err)
		}
	}
	var sessions int
	if err := a.db.QueryRow("SELECT count(*) FROM sessions").Scan(&sessions); err != nil || good != 1 || sessions != 1 {
		t.Errorf("%d logins passed with one code and there are %d sessions, %v, want 1 and 1", good, sessions, err)
	}
}

// The attack: a person who knows the password tries codes from many
// addresses, each one below its own limit. After 5 guesses no code opens a
// session, from no address, until 24 hours after the first of them. The
// answer stays the one of a wrong password: only the correct password with a
// correct code gets ErrClosed, so only the admin learns it.
func TestWrongCodesCloseTheLoginForAllAddresses(t *testing.T) {
	a, secret := withSecondFactor(t)
	// A wrong password is no wrong code: a stranger cannot close the login.
	for range 2 {
		if _, err := a.Login(t.Context(), newAddress(), email, "a wrong password", codeIn(secret, 0)); !errors.Is(err, ErrWrong) {
			t.Fatalf("Login with a wrong password = %v, want ErrWrong", err)
		}
	}
	if count := wrongCodes(t, a); count != 0 {
		t.Fatalf("wrong codes after the wrong passwords = %d, want 0", count)
	}

	for _, code := range []string{wrongCode(secret), wrongCode(secret), codeIn(secret, 3), codeIn(secret, -3), codeIn(NewSecret(), 0)} {
		wantLogin(t, a, code, ErrWrong)
	}
	if count := wrongCodes(t, a); count != maxWrongCodes {
		t.Fatalf("wrong codes = %d, want %d", count, maxWrongCodes)
	}
	code := codeIn(secret, 0)
	wantLogin(t, a, code, ErrClosed)
	var sessions int
	if err := a.db.QueryRow("SELECT count(*) FROM sessions").Scan(&sessions); err != nil || sessions != 0 {
		t.Errorf("sessions = %d, %v, want 0", sessions, err)
	}
	// The other answers do not change: they do not tell that the password is
	// correct, or that the login is closed.
	wantLogin(t, a, wrongCode(secret), ErrWrong)
	if _, err := a.Login(t.Context(), newAddress(), email, "a wrong password", code); !errors.Is(err, ErrWrong) {
		t.Errorf("Login with a wrong password while the login is closed = %v, want ErrWrong", err)
	}

	// 24 hours after the first wrong code.
	if _, err := a.db.Exec("UPDATE second_factor SET since = since - 86400"); err != nil {
		t.Fatal(err)
	}
	a.since = a.since.Add(-time.Minute)
	wantLogin(t, a, codeIn(secret, 1), nil)
	// The count starts again.
	wantLogin(t, a, wrongCode(secret), ErrWrong)
	if count := wrongCodes(t, a); count != 1 {
		t.Errorf("wrong codes after 24 hours and one more = %d, want 1", count)
	}
}

// The 24 hours start with the first wrong code, and not again with each one:
// the login opens 24 hours after the first, also when the last one is new.
func TestTheLoginOpens24HoursAfterTheFirstWrongCode(t *testing.T) {
	a, secret := withSecondFactor(t)
	later := func(seconds int) {
		t.Helper()
		if _, err := a.db.Exec("UPDATE second_factor SET since = since - ?", seconds); err != nil {
			t.Fatal(err)
		}
	}
	wantLogin(t, a, wrongCode(secret), ErrWrong)
	later(24*3600 - 300) // 5 minutes before the end of the 24 hours.
	for range maxWrongCodes - 1 {
		wantLogin(t, a, wrongCode(secret), ErrWrong)
	}
	wantLogin(t, a, codeIn(secret, 0), ErrClosed)
	later(600) // 5 minutes after it.
	wantLogin(t, a, codeIn(secret, 1), nil)
}

// The admin cannot close the login alone. Only a guess counts for the limit
// of all addresses: 6 digits that are the code of no step near now. A code
// that is empty or has another form is never correct, so it is no guess. A
// code that is correct for its step, but not newer than the last one of a
// login, is a second use, or the clock of the server went back. They all
// fail like a wrong password and count for the address. A good login does
// not start the count again.
func TestOnlyAGuessCountsAsAWrongCode(t *testing.T) {
	a, secret := withSecondFactor(t)
	first, second := codeIn(secret, 0), codeIn(secret, 1)
	noGuess := func(name, code string) {
		t.Helper()
		address := newAddress()
		if token, err := a.Login(t.Context(), address, email, password, code); token != "" || !errors.Is(err, ErrWrong) {
			t.Errorf("Login with %s = %q, %v, want ErrWrong", name, token, err)
		}
		var failures int
		if err := a.db.QueryRow("SELECT count(*) FROM login_failures WHERE ip = ?", address).Scan(&failures); err != nil || failures != 1 {
			t.Errorf("the failures of the address after %s = %d, %v, want 1", name, failures, err)
		}
		if count := wrongCodes(t, a); count != 1 {
			t.Errorf("wrong codes after %s = %d, want 1: only the guess", name, count)
		}
	}
	wantLogin(t, a, wrongCode(secret), ErrWrong)
	wantLogin(t, a, first, nil)
	noGuess("a good login before", first) // The second use of a code.
	noGuess("no code", "")
	noGuess("5 digits", second[:5])
	noGuess("7 digits", second+"0")
	noGuess("letters", "abcdef")
	noGuess("a code with a space", second[:5]+" ")

	a.since = a.since.Add(-time.Minute) // A minute later: new hashes.
	// The clock of the server went back: the last code of a login is from
	// the future, and every code of now is older.
	if _, err := a.db.Exec("UPDATE second_factor SET step = step + 1000"); err != nil {
		t.Fatal(err)
	}
	noGuess("the code of now after the clock went back", second)
	if _, err := a.db.Exec("UPDATE second_factor SET step = step - 1000"); err != nil {
		t.Fatal(err)
	}
	// After 7 failures that are no guess, the login is open.
	wantLogin(t, a, second, nil)
	noGuess("an older code than the last one of a login", first)
	noGuess("the second use of the last code", second)
}

// The two ways out on the server, where only the admin is: a new password,
// because the person who tried the codes knew the old one, and a new secret.
func TestANewPasswordOrANewSecretOpensTheLogin(t *testing.T) {
	a, secret := withSecondFactor(t)
	closeLogin := func() {
		t.Helper()
		for range maxWrongCodes {
			wantLogin(t, a, wrongCode(secret), ErrWrong)
		}
		if count := wrongCodes(t, a); count != maxWrongCodes {
			t.Fatalf("wrong codes = %d, want %d", count, maxWrongCodes)
		}
		a.since = a.since.Add(-time.Minute) // A minute later: new hashes.
	}
	closeLogin()
	code := codeIn(secret, 0)
	wantLogin(t, a, code, ErrClosed)
	const newPassword = "a different long phrase"
	if err := a.SetAdmin(t.Context(), email, newPassword); err != nil {
		t.Fatal(err)
	}
	// The attack: a guess was correct while the login was closed, and the
	// person keeps the code for the moment that the login opens again. The
	// code counts as used.
	if _, err := a.Login(t.Context(), newAddress(), email, newPassword, code); !errors.Is(err, ErrWrong) {
		t.Errorf("Login with the new password and the code of the closed login = %v, want ErrWrong", err)
	}
	if _, err := a.Login(t.Context(), newAddress(), email, newPassword, codeIn(secret, 1)); err != nil {
		t.Errorf("Login with the new password and a new code = %v, want nil", err)
	}
	if err := a.SetAdmin(t.Context(), email, password); err != nil {
		t.Fatal(err)
	}

	closeLogin()
	secret = NewSecret()
	if err := a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)); err != nil {
		t.Fatal(err)
	}
	wantLogin(t, a, codeIn(secret, 0), nil)
}

// The journal is how the admin sees that somebody has the password: it
// tells when the password was correct and the code was not. The visitor gets
// the same answer as for a wrong password. A stranger without the password
// cannot make these lines, and the journal never has a code or the secret.
func TestLoginWritesTheWrongCodesToTheJournal(t *testing.T) {
	a, secret := withSecondFactor(t)
	lines := journal(a)
	const stranger, thief, other = "198.51.100.1", "203.0.113.1", "203.0.113.2"
	codes := []string{wrongCode(secret), codeIn(secret, 0)}
	try := func(address, password, code string, want error) {
		t.Helper()
		if token, err := a.Login(t.Context(), address, email, password, code); !errors.Is(err, want) || token != "" {
			t.Fatalf("Login from %s with the code %q = %q, %v, want %v", address, code, token, err, want)
		}
	}
	// Without the password, a wrong code and a correct one make the line of
	// a wrong password.
	for _, code := range codes {
		try(stranger, "Wr0ng-password", code, ErrWrong)
	}
	try(thief, password, "", ErrWrong)
	try(thief, password, "12345", ErrWrong)
	for range 3 {
		try(thief, password, codes[0], ErrWrong)
	}
	// Arx checks no password of a blocked address, and none after the hashes
	// of the minute: a flood of them makes no line and is no wrong code.
	try(thief, password, codes[0], ErrTooMany)
	hashes := a.hashes
	a.hashes = strangerHashes
	for range 3 {
		try(newAddress(), password, codes[0], ErrBusy)
	}
	a.hashes = hashes
	try(other, password, codes[0], ErrWrong)
	// A wrong password after 4 wrong codes does not close the login.
	try(stranger, "Wr0ng-password", codes[0], ErrWrong)
	for range 2 {
		try(other, password, codes[0], ErrWrong)
	}
	// The admin, with the code of this moment, then with the same code again.
	a.since = a.since.Add(-time.Minute) // A minute later: new hashes.
	try(ip, password, codes[1], ErrClosed)
	try(ip, password, codes[1], ErrWrong)
	// 4 wrong codes, and one more after their 24 hours: it is the first of
	// the next 5, and it closes nothing.
	if _, err := a.db.Exec("UPDATE second_factor SET wrong = 4, since = ?", time.Now().Add(-wrongCodeTime).Unix()); err != nil {
		t.Fatal(err)
	}
	try(other, password, codes[0], ErrWrong)

	const guess, none = ": correct password, wrong code of the second factor", ": correct password without a new code of the second factor"
	if want := []string{
		"login from " + stranger + ": wrong email or password, 1 of 5",
		"login from " + stranger + ": wrong email or password, 2 of 5",
		"login from " + thief + none + ", 1 of 5",
		"login from " + thief + none + ", 2 of 5",
		"login from " + thief + guess + ", 3 of 5",
		"login from " + thief + guess + ", 4 of 5",
		"login from " + thief + guess + ", 5 of 5",
		thief + " is blocked: 5 wrong logins in 15 minutes",
		"login from " + other + guess + ", 1 of 5",
		"login from " + stranger + ": wrong email or password, 3 of 5",
		"login from " + other + guess + ", 2 of 5",
		// The login closes one time, with the 5th wrong code.
		"the login is closed for all addresses: 5 wrong codes of the second factor in 24 hours",
		"login from " + other + guess + ", 3 of 5",
		"login from " + ip + ": correct password and code, refused: the login is closed",
		"login from " + ip + none + ", 1 of 5",
		"login from " + other + guess + ", 4 of 5",
	}; !slices.Equal(*lines, want) {
		t.Errorf("the journal:\n%s\nwant:\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}
	for _, hidden := range append(codes, "12345", string(secret), base32.StdEncoding.EncodeToString(secret), password, "Wr0ng-password") {
		if text := strings.Join(*lines, "\n"); strings.Contains(text, hidden) {
			t.Errorf("the journal has %q, a secret or a text of the form:\n%s", hidden, text)
		}
	}
}

// The attack: a person who knows the password sends a guess and closes the
// connection, so that the guess does not count. A login that has its hash
// gets its result also when the visitor goes away: the wrong code counts, for
// the address and for all addresses, and a correct code is used.
func TestLoginRecordsTheCodeOfAVisitorWhoWentAway(t *testing.T) {
	a, secret := withSecondFactor(t)
	gone := func(address, code string) error {
		a.login.Lock()
		ctx, cancel := context.WithCancel(t.Context())
		result := startWithCode(ctx, a, address, password, code)
		cancel() // The visitor goes away while the login waits for the hash.
		a.login.Unlock()
		return <-result
	}
	address := newAddress()
	if err := gone(address, wrongCode(secret)); !errors.Is(err, ErrWrong) {
		t.Fatalf("the wrong code of a visitor who went away = %v, want ErrWrong", err)
	}
	var failures int
	if err := a.db.QueryRow("SELECT count(*) FROM login_failures WHERE ip = ?", address).Scan(&failures); err != nil || failures != 1 {
		t.Errorf("the failures of the address = %d, %v, want 1", failures, err)
	}
	if got := wrongCodes(t, a); got != 1 {
		t.Errorf("wrong codes = %d, want 1", got)
	}

	// Nobody gets the session of this login, and nobody uses its code again.
	code := codeIn(secret, 0)
	if err := gone(newAddress(), code); err != nil {
		t.Fatalf("the correct code of a visitor who went away = %v, want nil", err)
	}
	wantLogin(t, a, code, ErrWrong)
}

// The code is used before the session is there. When arx cannot write the
// session, the code stays used and the admin waits for the next one: the
// other order gives a session whose code works a second time.
func TestACodeIsUsedAlsoWithoutItsSession(t *testing.T) {
	a, secret := withSecondFactor(t)
	if _, err := a.db.Exec("CREATE TRIGGER full BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
		t.Fatal(err)
	}
	code := codeIn(secret, 0)
	if token, err := a.Login(t.Context(), newAddress(), email, password, code); token != "" || err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %q, %v, want the error of the database", token, err)
	}
	if _, err := a.db.Exec("DROP TRIGGER full"); err != nil {
		t.Fatal(err)
	}
	wantLogin(t, a, code, ErrWrong)
	wantLogin(t, a, codeIn(secret, 1), nil)
}

// The attack of the review: a person who knows the password keeps logins in
// their hash while the admin turns the second factor on. Such a login read
// the database before the change: it must get nothing. The same holds for
// each change of the second factor or of the password during the hash.
func TestLoginRefusesWhatAChangeOfTheSecondFactorOvertakes(t *testing.T) {
	const changed = "a different long phrase"
	// refused logs in with the correct password and this code while the
	// change comes. The login opens no session and makes no address known.
	// It is no failure and no wrong code: the answer was for another admin.
	refused := func(t *testing.T, a *Auth, code string, change func() error) {
		t.Helper()
		lines, address := journal(a), newAddress()
		during(t, change)
		if token, err := a.Login(t.Context(), address, email, password, code); token != "" || !errors.Is(err, ErrWrong) {
			t.Errorf("the login that the change overtakes = %q, %v, want ErrWrong", token, err)
		}
		var sessions, known, failures int
		if err := a.db.QueryRow(`SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM login_successes),
			(SELECT count(*) FROM login_failures)`).Scan(&sessions, &known, &failures); err != nil || sessions != 0 || known != 0 || failures != 0 {
			t.Errorf("sessions, known addresses and failures after the change = %d, %d, %d, %v, want none", sessions, known, failures, err)
		}
		if want := []string{"login from " + address + ": refused, the admin or its second factor changed while arx checked the password"}; !slices.Equal(*lines, want) {
			t.Errorf("the journal = %q, want %q", *lines, want)
		}
	}

	t.Run("on", func(t *testing.T) {
		a, secret := withAdmin(t), NewSecret()
		refused(t, a, "", func() error { return a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)) })
		wantLogin(t, a, "", ErrWrong)
		wantLogin(t, a, codeIn(secret, 0), nil)
	})
	t.Run("off and on with a new secret", func(t *testing.T) {
		a, old := withSecondFactor(t)
		secret := NewSecret()
		refused(t, a, codeIn(old, 0), func() error {
			return errors.Join(a.SecondFactorOff(t.Context()), a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)))
		})
		// The login with the old secret used no code of the new one.
		wantLogin(t, a, codeIn(secret, 0), nil)
	})
	// The password is enough after the change, but this login did not know
	// it: arx refuses each login that a change overtakes, and the visitor
	// tries again.
	t.Run("off", func(t *testing.T) {
		a, secret := withSecondFactor(t)
		refused(t, a, codeIn(secret, 0), func() error { return a.SecondFactorOff(t.Context()) })
		wantLogin(t, a, "", nil)
	})
	t.Run("a new password", func(t *testing.T) {
		a, secret := withSecondFactor(t)
		refused(t, a, codeIn(secret, 0), func() error { return a.SetAdmin(t.Context(), email, changed) })
		// The code is not used: the admin logs in with it and the new password.
		if _, err := a.Login(t.Context(), newAddress(), email, changed, codeIn(secret, 0)); err != nil {
			t.Errorf("the login with the new password and the same code = %v, want nil", err)
		}
	})
}

func TestSecondFactorOnAndOff(t *testing.T) {
	a := withAdmin(t)
	has := func() bool {
		t.Helper()
		has, err := a.HasSecondFactor(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return has
	}
	token := login(t, a)
	secret := NewSecret()
	// A typing error in the app, or a wrong clock: the second factor stays
	// off, and the admin is not kept out.
	for _, code := range []string{"", wrongCode(secret), codeIn(secret, -3), codeIn(NewSecret(), 0)} {
		if err := a.SecondFactorOn(t.Context(), secret, code); !errors.Is(err, ErrCode) {
			t.Errorf("SecondFactorOn with the code %q = %v, want ErrCode", code, err)
		}
	}
	if has() {
		t.Fatal("the second factor is on after wrong codes")
	}
	wantValid(t, a, token, true)
	// Without a second factor, a login takes no code and needs none.
	wantLogin(t, a, "", nil)
	wantLogin(t, a, "123456", nil)

	if err := a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)); err != nil {
		t.Fatal(err)
	}
	if !has() {
		t.Fatal("the second factor is off after the correct code")
	}
	// The sessions from before had only the password, and the known
	// addresses too.
	wantValid(t, a, token, false)
	if state, err := a.state(t.Context(), ip); state.known || err != nil {
		t.Errorf("the address of a login with the password only is known: %v, %v", state.known, err)
	}
	wantLogin(t, a, "", ErrWrong)
	// No login used the code that turned the second factor on.
	token, err := a.Login(t.Context(), ip, email, password, codeIn(secret, 0))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.SecondFactorOff(t.Context()); err != nil {
		t.Fatal(err)
	}
	if has() {
		t.Error("the second factor is on after SecondFactorOff")
	}
	wantValid(t, a, token, true)
	wantLogin(t, a, "", nil)
	// A second time changes nothing.
	if err := a.SecondFactorOff(t.Context()); err != nil {
		t.Errorf("SecondFactorOff a second time = %v, want nil", err)
	}
}

// Only the key file opens the secret: a copy of the database makes no code.
// Without the key file nobody logs in, and the error does not depend on the
// password.
func TestTheSecretOfTheSecondFactorIsSealed(t *testing.T) {
	a, secret := withSecondFactor(t)
	var stored, all []byte
	var path string
	if err := a.db.QueryRow("SELECT value, file FROM secrets, pragma_database_list WHERE secrets.name = 'second-factor' AND pragma_database_list.name = 'main'").Scan(&stored, &path); err != nil {
		t.Fatal(err)
	}
	text := base32.StdEncoding.EncodeToString(secret)
	for _, suffix := range []string{"", "-wal"} {
		content, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, content...)
	}
	for name, data := range map[string][]byte{"the row": stored, "the files of the database": all} {
		if len(data) == 0 || bytes.Contains(data, secret) || bytes.Contains(data, []byte(text)) {
			t.Errorf("%s: %d bytes that have the secret, or nothing", name, len(data))
		}
	}

	if err := os.Remove(path + ".key"); err != nil {
		t.Fatal(err)
	}
	for _, try := range []string{password, "a wrong password"} {
		token, err := a.Login(t.Context(), newAddress(), email, try, codeIn(secret, 0))
		if token != "" || err == nil || errors.Is(err, ErrWrong) {
			t.Errorf("Login without the key file = %q, %v, want the error of the key file", token, err)
		} else if strings.Contains(err.Error(), text) || strings.Contains(err.Error(), string(secret)) {
			t.Error("the error has the secret")
		}
	}
	// The way out on the server needs no key.
	if err := a.SecondFactorOff(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantLogin(t, a, "", nil)
}

func TestSecondFactorErrorsOfTheDatabase(t *testing.T) {
	a, secret := withSecondFactor(t)
	if _, err := a.db.Exec("CREATE TRIGGER c BEFORE UPDATE OF step ON second_factor BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
		t.Fatal(err)
	}
	// Without the note that a code is used, it could work again.
	if token, err := a.Login(t.Context(), newAddress(), email, password, codeIn(secret, 0)); token != "" || err == nil || errors.Is(err, ErrWrong) {
		t.Errorf("Login = %q, %v, want the error of the database", token, err)
	}

	a.db.Close()
	if on, err := a.HasSecondFactor(t.Context()); on || err == nil {
		t.Error("HasSecondFactor: want an error")
	}
	if err := a.SecondFactorOn(t.Context(), secret, codeIn(secret, 0)); err == nil || errors.Is(err, ErrCode) {
		t.Errorf("SecondFactorOn = %v, want the error of the database", err)
	}
	if err := a.SecondFactorOff(t.Context()); err == nil {
		t.Error("SecondFactorOff: want an error")
	}
}
