package main

import (
	"bufio"
	"context"
	"database/sql"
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

	fmt.Fprint(out, "\n  Create the admin of arx. The password needs at least 8 characters, with a\n"+
		"  number, a lower case letter, an upper case letter and a symbol.\n\n")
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
