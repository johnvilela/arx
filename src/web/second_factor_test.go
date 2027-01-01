package web

import (
	"bytes"
	"database/sql"
	"encoding/base32"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"arx/src/auth"
)

// codeIn returns the code that the app of the admin shows in some steps of
// 30 seconds from now.
func codeIn(secret []byte, steps int64) string {
	return auth.Code(secret, time.Now().Unix()/30+steps)
}

// withSecondFactor creates the admin, turns the second factor on and
// returns the secret that the app of the admin has.
func withSecondFactor(t *testing.T, db *sql.DB) []byte {
	t.Helper()
	login(t, db)
	secret := auth.NewSecret()
	if err := auth.New(db).SecondFactorOn(t.Context(), secret, codeIn(secret, 0)); err != nil {
		t.Fatal(err)
	}
	return secret
}

var visitors atomic.Int64

// codeRequest is a login with a code, each time from another address: no
// address comes near its own limit.
func codeRequest(password, code string) *http.Request {
	form := url.Values{"email": {email}, "password": {password}, "code": {code}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = fmt.Sprintf("[2001:db8:0:%x::1]:5", visitors.Add(1))
	return req
}

// The form asks for a code only when the second factor is on. It is in the
// page itself: the login works without JavaScript.
func TestLoginAsksForACodeOnlyWithASecondFactor(t *testing.T) {
	db := openDB(t)
	login(t, db)
	pages := func() []string {
		failed := send(db, codeRequest("a wrong password", ""))
		if failed.Code != http.StatusUnauthorized {
			t.Fatalf("a login with a wrong password = %d, want 401", failed.Code)
		}
		return []string{request(db, "GET", "/login").Body.String(), failed.Body.String()}
	}
	for _, page := range pages() {
		if strings.Contains(page, "code") || strings.Contains(page, "Code") {
			t.Errorf("the login without a second factor asks for a code:\n%s", page)
		}
	}
	if failed := pages()[1]; !strings.Contains(failed, "The email or the password is wrong.") {
		t.Errorf("a failed login without a second factor has another text:\n%s", failed)
	}

	withSecondFactor(t, db)
	for _, page := range pages() {
		for _, want := range []string{`<label for="code">`, `id="code" name="code"`, `inputmode="numeric"`, `autocomplete="one-time-code"`, " required"} {
			if !strings.Contains(page, want) {
				t.Errorf("the login with a second factor does not contain %q:\n%s", want, page)
			}
		}
	}
}

// The regression test of the audit (ARX-04), on the page: the correct
// password without the code opens nothing, and a code works one time. The
// answer to a wrong code is the answer to a wrong password, byte for byte: a
// stranger does not learn that a password is correct.
func TestLoginWithASecondFactor(t *testing.T) {
	db := openDB(t)
	secret := withSecondFactor(t, db)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var pages strings.Builder
	answer := func(password, code string) *httptest.ResponseRecorder {
		rec := send(db, codeRequest(password, code))
		pages.WriteString(rec.Body.String())
		return rec
	}

	wrongPassword := answer("a wrong password", codeIn(secret, 0))
	if body := wrongPassword.Body.String(); wrongPassword.Code != http.StatusUnauthorized || !strings.Contains(body, "The email, the password or the code is wrong.") || !strings.Contains(body, `value="`+email+`"`) {
		t.Errorf("a login with a wrong password = %d, want 401 with the reason and the email:\n%s", wrongPassword.Code, body)
	}
	good := codeIn(secret, 0)
	for name, code := range map[string]string{"no code": "", "5 digits": good[:5], "an old code": codeIn(secret, -3), "the code of another secret": codeIn(auth.NewSecret(), 0)} {
		rec := answer(password, code)
		if rec.Code != wrongPassword.Code || rec.Body.String() != wrongPassword.Body.String() || !reflect.DeepEqual(rec.Header(), wrongPassword.Header()) {
			t.Errorf("a login with the correct password and %s = %d %v, want the answer of a wrong password:\n%s", name, rec.Code, rec.Header(), rec.Body)
		}
	}
	if rec := answer(password, good); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || len(rec.Result().Cookies()) != 1 {
		t.Errorf("a login with the password and the code = %d, %v, want a redirect to / with one cookie", rec.Code, rec.Header())
	}
	// The attack: the same code again.
	if rec := answer(password, good); rec.Code != wrongPassword.Code || rec.Body.String() != wrongPassword.Body.String() || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a second login with the same code = %d, want the answer of a wrong password:\n%s", rec.Code, rec.Body)
	}

	// Without the key file nobody logs in. The secret is in no page and in
	// no log, and the codes of the requests are not there too.
	var path string
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".key"); err != nil {
		t.Fatal(err)
	}
	if rec := answer(password, codeIn(secret, 1)); rec.Code != http.StatusInternalServerError || rec.Body.String() != "internal error\n" {
		t.Errorf("a login without the key file = %d %q, want 500 without details", rec.Code, rec.Body)
	}
	if output.Len() == 0 {
		t.Error("the log does not have the problem of the key file")
	}
	for _, private := range []string{string(secret), base32.StdEncoding.EncodeToString(secret), good, "a wrong password"} {
		if strings.Contains(pages.String(), private) || strings.Contains(output.String(), private) {
			t.Errorf("a page or the log has a secret of the login:\n%s", &output)
		}
	}
}

// The attack: a person who knows the password tries codes from many
// addresses. After 5 wrong codes no code opens a session. Only a login with
// the correct password and a correct code, which is the admin, gets a page
// that tells why and what to do. Every other login gets the page of a wrong
// password, as before.
func TestLoginTellsOnlyTheAdminThatTheCodesAreClosed(t *testing.T) {
	db := openDB(t)
	secret := withSecondFactor(t, db)
	events, first := hear(t), visitors.Load()
	wrongPassword := send(db, codeRequest("a wrong password", codeIn(secret, 0)))
	guess := func() {
		t.Helper()
		if rec := send(db, codeRequest(password, codeIn(secret, 3))); rec.Code != wrongPassword.Code || rec.Body.String() != wrongPassword.Body.String() {
			t.Fatalf("a login with a wrong code = %d, want the answer of a wrong password:\n%s", rec.Code, rec.Body)
		}
	}
	for range 5 {
		guess()
	}
	rec := send(db, codeRequest(password, codeIn(secret, 0)))
	body := rec.Body.String()
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a login with the code after 5 wrong codes = %d, %v, want 403 without a cookie", rec.Code, rec.Header())
	}
	for _, want := range []string{"Too many wrong codes", "24 hours", "new password", `action="/login"`, `name="code"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page after 5 wrong codes does not contain %q:\n%s", want, body)
		}
	}
	guess()
	if rec := send(db, codeRequest("a wrong password", codeIn(secret, 1))); rec.Code != wrongPassword.Code || rec.Body.String() != wrongPassword.Body.String() {
		t.Errorf("a login with a wrong password while the codes are closed = %d, want the same answer as before:\n%s", rec.Code, rec.Body)
	}

	// The journal tells the admin what the answers do not tell the visitor:
	// somebody has the password. It has no code and no secret.
	from := func(visitor int64) string { return fmt.Sprintf("login from 2001:db8:0:%x::/64: ", first+visitor) }
	const guessed = "correct password, wrong code of the second factor, 1 of 5"
	events.want(t, []string{
		from(1) + "wrong email or password, 1 of 5",
		from(2) + guessed, from(3) + guessed, from(4) + guessed, from(5) + guessed, from(6) + guessed,
		"the login is closed for all addresses: 5 wrong codes of the second factor in 24 hours",
		from(7) + "correct password and code, refused: the login is closed",
		from(8) + guessed,
		from(9) + "wrong email or password, 1 of 5",
	}, codeIn(secret, 3), codeIn(secret, 0), codeIn(secret, 1), string(secret), base32.StdEncoding.EncodeToString(secret), password)
}

// The password and the code come only from the body of the request. The
// address of a request is in the log of the proxy and in the history of the
// browser: what is there must never open a session.
func TestLoginTakesNothingFromTheAddress(t *testing.T) {
	db := openDB(t)
	secret := withSecondFactor(t, db)
	code := codeIn(secret, 0)
	all := url.Values{"email": {email}, "password": {password}, "code": {code}}
	for field, body := range map[string]url.Values{
		"email":                               {"password": {password}, "code": {code}},
		"password":                            {"email": {email}, "code": {code}},
		"code":                                {"email": {email}, "password": {password}},
		"code, and an empty one in the body,": {"email": {email}, "password": {password}, "code": {""}},
	} {
		req := httptest.NewRequest("POST", "/login?"+all.Encode(), strings.NewReader(body.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = fmt.Sprintf("[2001:db8:1:%x::1]:5", visitors.Add(1))
		if rec := send(db, req); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
			t.Errorf("a login with the %s only in the address = %d, %v, want 401 without a cookie", field, rec.Code, rec.Header())
		}
	}
	// The code was correct, and no login used it.
	if rec := send(db, codeRequest(password, code)); rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) != 1 {
		t.Errorf("a login with the same code in the body = %d, want a redirect with a session", rec.Code)
	}
}
