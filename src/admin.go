package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"arx/src/auth"

	"golang.org/x/sys/unix"
)

// admin asks for the email and the password of the admin and saves them.
// With ifMissing, it does nothing when there is an admin.
func admin(ctx context.Context, db *sql.DB, in *os.File, out io.Writer, ifMissing bool) error {
	accounts := auth.New(db)
	if ifMissing {
		if has, err := accounts.HasAdmin(ctx); has || err != nil {
			return err
		}
	}

	lines := bufio.NewReader(in)
	readLine := func() (string, error) {
		line, err := lines.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}
	readHidden := readLine
	fd := int(in.Fd())
	if normal, err := unix.IoctlGetTermios(fd, unix.TCGETS); err == nil {
		hidden := *normal
		hidden.Lflag = hidden.Lflag&^unix.ECHO | unix.ECHONL
		show := func() { unix.IoctlSetTermios(fd, unix.TCSETS, normal) }
		readHidden = func() (password string, err error) {
			defer show()
			if err = unix.IoctlSetTermios(fd, unix.TCSETS, &hidden); err == nil {
				password, err = readLine()
			}
			return password, err
		}
		// Without this, Ctrl+C leaves a terminal that hides what the user types.
		defer context.AfterFunc(ctx, func() {
			show()
			exit(130)
		})()
	}

	// ask repeats the question until the answer is good.
	ask := func(question string, read func() (string, error), check func(string) error) (string, error) {
		for {
			fmt.Fprintf(out, "  %s: ", question)
			answer, err := read()
			if err != nil {
				return "", fmt.Errorf("read the answer: %w", err)
			}
			if err := check(answer); err != nil {
				fmt.Fprintf(out, "  %v\n", err)
				continue
			}
			return answer, nil
		}
	}

	fmt.Fprint(out, "\n  Create the admin of arx. Use at least 15 characters for the password.\n\n")
	email, err := ask("Email", readLine, auth.CheckEmail)
	if err != nil {
		return err
	}
	password, err := ask("Password", readHidden, auth.CheckPassword)
	if err != nil {
		return err
	}
	if _, err := ask("Repeat the password", readHidden, func(repeated string) error {
		if repeated != password {
			return errors.New("the passwords are not the same")
		}
		return nil
	}); err != nil {
		return err
	}
	err = accounts.SetAdmin(ctx, email, password)
	if err == nil {
		fmt.Fprintln(out, "\n  The admin is ready.")
	}
	return err
}

// secondFactor turns the second factor of the admin on or off. Only this
// command does it, on the server: a stolen session cannot turn it off, and
// the admin who lost the phone can.
func secondFactor(ctx context.Context, db *sql.DB, in io.Reader, out io.Writer, on bool) error {
	accounts := auth.New(db)
	if !on {
		err := accounts.SecondFactorOff(ctx)
		if err == nil {
			fmt.Fprintln(out, "\n  The second factor is off: the password is enough to log in.")
		}
		return err
	}

	secret := auth.NewSecret()
	// The text form that the apps take. The link is for a tool that draws a
	// QR code: it has the values that every app uses, SHA-1, 6 digits and 30
	// seconds.
	fmt.Fprintf(out, `
  Add this secret to an authenticator app. arx shows it only now:

    %[1]s

  The same secret as a link, for a tool that draws a QR code on your own
  computer. Give it to no web site: who has the link has the secret.

    otpauth://totp/arx?secret=%[1]s&issuer=arx

  The second factor starts with a correct code of the app.

`, base32.StdEncoding.EncodeToString(secret))
	// Without this, Ctrl+C ends nothing: the command waits for a line.
	defer context.AfterFunc(ctx, func() { exit(130) })()
	lines := bufio.NewReader(in)
	for {
		fmt.Fprint(out, "  Code of the app: ")
		line, err := lines.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		// Some apps show the code in two parts.
		err = accounts.SecondFactorOn(ctx, secret, strings.Join(strings.Fields(line), ""))
		if errors.Is(err, auth.ErrCode) {
			fmt.Fprintln(out, "  This is not the code of this moment. Check the secret in the app and the clock of the server.")
			continue
		}
		if err == nil {
			fmt.Fprintln(out, "\n  The second factor is on. All sessions ended: log in with the password and a code.")
		}
		return err
	}
}
