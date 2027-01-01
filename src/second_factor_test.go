package main

import (
	"context"
	"database/sql"
	"encoding/base32"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"arx/src/auth"
	"arx/src/storage"
)

// shownSecret waits for the question of the command and returns the secret
// on the screen, as text and as the bytes that an authenticator app keeps.
func shownSecret(t *testing.T, seen *screen) (string, []byte) {
	t.Helper()
	seen.waitFor(t, "Code of the app: ")
	text := regexp.MustCompile(`\b[A-Z2-7]{32}\b`).FindString(seen.String())
	secret, err := base32.StdEncoding.DecodeString(text)
	if err != nil || len(secret) != 20 {
		t.Fatalf("the secret on the screen = %q, %v, want 160 bits in base32:\n%s", text, err, seen)
	}
	return text, secret
}

// codeIn returns the code that the app shows in some steps of 30 seconds
// from now.
func codeIn(secret []byte, steps int64) string {
	return auth.Code(secret, time.Now().Unix()/30+steps)
}

// turnOn runs the command that turns the second factor on, and returns what
// the admin types and sees, and the result of the command.
func turnOn(t *testing.T, settings func(string) string) (keyboard *os.File, seen *screen, done chan error) {
	t.Helper()
	input, keyboard, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close(); keyboard.Close() })
	seen, done = &screen{}, make(chan error, 1)
	go func() { done <- run(t.Context(), []string{"admin", "second-factor", "on"}, settings, input, seen) }()
	return keyboard, seen, done
}

func TestSecondFactorCommand(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "arx.db")
	settings := env(map[string]string{"ARX_DB": path})
	if err := run(ctx, []string{"admin"}, settings, pipeOf(t, answers), io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts := auth.New(db)
	on := func() bool {
		t.Helper()
		on, err := accounts.HasSecondFactor(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	session, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, "")
	if err != nil {
		t.Fatal(err)
	}

	keyboard, seen, done := turnOn(t, settings)
	text, secret := shownSecret(t, seen)
	// A tool that makes a QR code takes the link. It has the values that
	// every app uses when a link does not name them: SHA-1, 6 digits, 30
	// seconds.
	if link := "otpauth://totp/arx?secret=" + text + "&issuer=arx"; !strings.Contains(seen.String(), link) {
		t.Errorf("the screen does not show the link %s:\n%s", link, seen)
	}
	// A typing error in the app, or a wrong clock: the command asks again,
	// and the admin is not kept out.
	for _, wrong := range []string{"", "12345", codeIn(secret, -3), codeIn(auth.NewSecret(), 0)} {
		before := strings.Count(seen.String(), "not the code of this moment")
		io.WriteString(keyboard, wrong+"\n")
		for range 500 {
			if strings.Count(seen.String(), "not the code of this moment") > before {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if count := strings.Count(seen.String(), "Code of the app: "); count != 5 {
		t.Errorf("the command asked for the code %d times, want 5:\n%s", count, seen)
	}
	if valid, err := accounts.Valid(ctx, session); on() || !valid || err != nil {
		t.Fatalf("after wrong codes: the second factor is on: %t, the session is valid: %t, %v", on(), valid, err)
	}
	// Some apps show the code in two parts.
	code := codeIn(secret, 0)
	io.WriteString(keyboard, code[:3]+" "+code[3:]+"\r\n")
	if err := <-done; err != nil {
		t.Fatalf("%v\n%s", err, seen)
	}
	seen.waitFor(t, "The second factor is on")
	// It ends every session: they had only the password.
	if valid, err := accounts.Valid(ctx, session); !on() || valid || err != nil {
		t.Errorf("after the correct code: the second factor is on: %t, the old session is valid: %t, %v", on(), valid, err)
	}
	if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, ""); !errors.Is(err, auth.ErrWrong) {
		t.Errorf("Login without a code = %v, want ErrWrong", err)
	}
	if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, codeIn(secret, 0)); err != nil {
		t.Errorf("Login with the code of the app = %v, want nil", err)
	}

	// A second time makes another secret: nothing shows the first one again.
	keyboard, again, done := turnOn(t, settings)
	if next, _ := shownSecret(t, again); next == text {
		t.Error("the command showed the same secret a second time")
	}
	keyboard.Close() // The admin goes away.
	if err := <-done; err == nil || !strings.Contains(err.Error(), "read the answer") {
		t.Errorf("the command without an answer = %v, want an error", err)
	}
	if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, codeIn(secret, 1)); err != nil {
		t.Errorf("Login with the first secret after a command without an answer = %v, want nil", err)
	}

	// A lost phone: the admin turns the second factor off on the server.
	var out strings.Builder
	if err := run(ctx, []string{"admin", "second-factor", "off"}, settings, pipeOf(t, ""), &out); err != nil {
		t.Fatal(err)
	}
	if on() || !strings.Contains(out.String(), "The second factor is off") || strings.Contains(out.String(), text) {
		t.Errorf("after the command off: the second factor is on: %t, output %q", on(), out.String())
	}
	if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, ""); err != nil {
		t.Errorf("Login without a code after the command off = %v, want nil", err)
	}

	for _, args := range [][]string{{"admin", "second-factor"}, {"admin", "second-factor", "maybe"}, {"admin", "second-factor", "on", "x"}, {"second-factor", "on"}} {
		if err := run(ctx, args, settings, pipeOf(t, ""), io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("run %q = %v, want the usage", args, err)
		}
	}
}

func TestSecondFactorCommandFailsWithoutTheDatabase(t *testing.T) {
	closed := func() *sql.DB {
		db := openDB(t)
		db.Close()
		return db
	}
	var out strings.Builder
	if err := secondFactor(t.Context(), closed(), pipeOf(t, ""), &out, false); err == nil || out.Len() != 0 {
		t.Errorf("off with a closed database = %v, output %q, want an error", err, out.String())
	}

	input, keyboard, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer keyboard.Close()
	var seen screen
	done := make(chan error, 1)
	go func() { done <- secondFactor(t.Context(), closed(), input, &seen, true) }()
	text, secret := shownSecret(t, &seen)
	io.WriteString(keyboard, codeIn(secret, 0)+"\n")
	// The error goes to the log of the server: it must not have the secret.
	if err := <-done; err == nil || strings.Contains(err.Error(), text) || strings.Contains(err.Error(), string(secret)) || strings.Contains(seen.String(), "The second factor is on") {
		t.Errorf("on with a closed database = %v, want an error without the secret:\n%s", err, &seen)
	}
}

// A restored server keeps its second factor: the secret, which the key in
// the backup opens, the code that a login used before the backup, and the
// count of the wrong codes. A restore must not give new guesses.
func TestBackupKeepsTheSecondFactor(t *testing.T) {
	backupPassword(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts, secret := auth.New(db), auth.NewSecret()
	used := codeIn(secret, 0)
	if err := errors.Join(accounts.SetAdmin(ctx, adminEmail, adminPassword), accounts.SecondFactorOn(ctx, secret, used)); err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, used); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, codeIn(secret, 3)); !errors.Is(err, auth.ErrWrong) {
			t.Fatalf("Login with a wrong code = %v, want ErrWrong", err)
		}
	}
	state := func(db *sql.DB) (state string) {
		t.Helper()
		if err := db.QueryRow("SELECT concat_ws(' ', step, wrong, since) FROM second_factor").Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := state(db)
	if !strings.Contains(before, " 2 ") {
		t.Fatalf("step, wrong codes and their start = %q, want 2 wrong codes", before)
	}

	file, dest := filepath.Join(t.TempDir(), "backup"), filepath.Join(t.TempDir(), "arx.db")
	for _, command := range [][]string{{"backup", file}, {"verify", file}, {"restore", file}} {
		settings := env(map[string]string{"ARX_DB": path})
		if command[0] == "restore" {
			settings = env(map[string]string{"ARX_DB": dest})
		}
		if err := run(ctx, command, settings, nil, io.Discard); err != nil {
			t.Fatalf("%s: %v", command[0], err)
		}
	}
	restored, err := storage.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	accounts = auth.New(restored)
	if on, err := accounts.HasSecondFactor(ctx); !on || err != nil {
		t.Fatalf("the second factor of the restored server is on: %t, %v, want true", on, err)
	}
	if after := state(restored); after != before {
		t.Errorf("step, wrong codes and their start on the restored server = %q, want %q", after, before)
	}
	for code, want := range map[string]error{"": auth.ErrWrong, used: auth.ErrWrong, codeIn(secret, 1): nil} {
		if _, err := accounts.Login(ctx, "192.0.2.1", adminEmail, adminPassword, code); !errors.Is(err, want) {
			t.Errorf("Login on the restored server with the code %q = %v, want %v", code, err, want)
		}
	}
}

func TestSecondFactorCommandEndsAfterCtrlC(t *testing.T) {
	db := openDB(t)
	input, keyboard, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	codes := make(chan int, 1)
	defer func(old func(int)) { exit = old }(exit)
	exit = func(code int) { codes <- code }
	ctx, cancel := context.WithCancel(t.Context())
	var seen screen
	done := make(chan error, 1)
	go func() { done <- secondFactor(ctx, db, input, &seen, true) }()

	seen.waitFor(t, "Code of the app: ")
	cancel()
	if code := <-codes; code != 130 {
		t.Errorf("exit code = %d, want 130", code)
	}
	// The real exit stops the program here. End the input to stop it now.
	keyboard.Close()
	<-done
	if on, err := auth.New(db).HasSecondFactor(t.Context()); on || err != nil {
		t.Errorf("the second factor after Ctrl+C is on: %t, %v, want false", on, err)
	}
}
