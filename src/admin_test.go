package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"arx/src/auth"
	"arx/src/storage"

	"golang.org/x/sys/unix"
)

const (
	adminEmail    = "admin@example.com"
	adminPassword = "garden river lantern"
	answers       = adminEmail + "\n" + adminPassword + "\n" + adminPassword + "\n"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func pipeOf(t *testing.T, text string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	io.WriteString(w, text)
	w.Close()
	return r
}

func hasAdmin(t *testing.T, db *sql.DB) bool {
	t.Helper()
	has, err := auth.New(db).HasAdmin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return has
}

func TestAdminAsksAgainUntilTheAnswersAreGood(t *testing.T) {
	db := openDB(t)
	var out strings.Builder
	in := pipeOf(t, "admin\n"+adminEmail+"\nweak\nPasswordPassword\n"+adminPassword+"\ndifferent\n"+adminPassword+"\n")
	if err := admin(t.Context(), db, in, &out, false); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !hasAdmin(t, db) {
		t.Error("the admin was not created")
	}
	for _, want := range []string{"valid email", "Use at least 15 characters", "too common", "not the same"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not contain %q:\n%s", want, out.String())
		}
	}
}

func TestAdminFailsWhenTheInputEnds(t *testing.T) {
	for _, input := range []string{"", adminEmail + "\n", adminEmail + "\n" + adminPassword + "\n"} {
		db := openDB(t)
		if err := admin(t.Context(), db, pipeOf(t, input), io.Discard, false); err == nil {
			t.Errorf("admin with input %q = nil, want an error", input)
		}
		if hasAdmin(t, db) {
			t.Errorf("the admin was created with input %q", input)
		}
	}
}

func TestAdminIfMissingKeepsTheAdmin(t *testing.T) {
	db := openDB(t)
	if err := admin(t.Context(), db, pipeOf(t, answers), io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if !hasAdmin(t, db) {
		t.Fatal("the admin was not created")
	}
	var out strings.Builder
	if err := admin(t.Context(), db, pipeOf(t, ""), &out, true); err != nil || out.Len() > 0 {
		t.Errorf("admin with an admin = %v, output %q, want silence", err, out.String())
	}
	db.Close()
	if err := admin(t.Context(), db, pipeOf(t, ""), &out, true); err == nil {
		t.Error("admin with a closed database: want an error")
	}
}

// terminal returns the two sides of a new terminal: what the user types
// and sees, and the input of the program.
func terminal(t *testing.T) (user, program *os.File) {
	t.Helper()
	user, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { user.Close() })
	fd := int(user.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	program, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { program.Close() })
	return user, program
}

// screen keeps what the user sees.
type screen struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.Write(p)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

func (s *screen) waitFor(t *testing.T, text string) {
	t.Helper()
	for range 500 {
		if strings.Contains(s.String(), text) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the screen does not show %q:\n%s", text, s)
}

// waitForHidden returns when the terminal does not show what the user types.
func waitForHidden(t *testing.T, program *os.File) {
	t.Helper()
	for range 500 {
		state, err := unix.IoctlGetTermios(int(program.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		if state.Lflag&unix.ECHO == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the terminal shows the password")
}

func TestAdminHidesThePasswordInATerminal(t *testing.T) {
	db := openDB(t)
	user, program := terminal(t)
	var seen screen
	go io.Copy(&seen, user)
	done := make(chan error, 1)
	go func() { done <- admin(t.Context(), db, program, program, false) }()

	seen.waitFor(t, "Email: ")
	io.WriteString(user, adminEmail+"\n")
	seen.waitFor(t, "Password: ")
	waitForHidden(t, program)
	io.WriteString(user, adminPassword+"\n")
	seen.waitFor(t, "Repeat the password: ")
	waitForHidden(t, program)
	io.WriteString(user, adminPassword+"\n")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(seen.String(), adminPassword) {
		t.Errorf("the screen shows the password:\n%s", &seen)
	}
}

func TestAdminGivesTheTerminalBackAfterCtrlC(t *testing.T) {
	db := openDB(t)
	user, program := terminal(t)
	before, err := unix.IoctlGetTermios(int(program.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	var seen screen
	go io.Copy(&seen, user)
	codes := make(chan int, 1)
	exit = func(code int) { codes <- code }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- admin(ctx, db, program, program, false) }()

	seen.waitFor(t, "Email: ")
	io.WriteString(user, adminEmail+"\n")
	waitForHidden(t, program)
	cancel()
	if code := <-codes; code != 130 {
		t.Errorf("exit code = %d, want 130", code)
	}
	after, err := unix.IoctlGetTermios(int(program.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if *after != *before {
		t.Error("the terminal still hides what the user types")
	}
	// The real exit stops the program here. End the input to stop it now.
	io.WriteString(user, "\x04")
	<-done
}

func TestRunAdmin(t *testing.T) {
	// No time limit of its own: under load, the hash of a password is slow.
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "arx.db")
	// The server runs at the same time: a command must keep its routes.
	routes := filepath.Join(t.TempDir(), "dashboard.yml")
	if err := os.WriteFile(routes, []byte("the routes of the server"), 0o640); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(routes); err != nil {
			t.Errorf("the routes after the commands: %v, want the file", err)
		}
	}()
	settings := env(map[string]string{"ARX_DB": path, "ARX_ROUTES": filepath.Dir(routes)})
	if err := run(ctx, []string{"admin"}, settings, pipeOf(t, answers), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"admin", "--if-missing"}, settings, pipeOf(t, ""), io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"other"}, {"admin", "--other"}, {"admin", "--if-missing", "x"}} {
		if err := run(ctx, args, settings, pipeOf(t, answers), io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("run %q = %v, want the usage", args, err)
		}
	}
}
