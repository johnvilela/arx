package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"filippo.io/age"
)

func openBackupFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err == nil {
		if info, e := f.Stat(); e != nil || !info.Mode().IsRegular() {
			f.Close()
			return nil, errors.New("expected a regular file")
		}
	}
	return f, err
}

// Keep passwords out of command lines and the environment. The same file
// works for a local operator and for unattended backups.
func archivePassword() (string, error) {
	f, err := openBackupFile(os.Getenv("ARX_BACKUP_PASSWORD_FILE"))
	if err != nil {
		return "", errors.New("set ARX_BACKUP_PASSWORD_FILE to a private password file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Perm()&0077 != 0 || info.Size() > 1024 {
		return "", errors.New("use a regular backup password file with mode 0600, at most 1024 bytes")
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	pass := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if err != nil || len(data) > 1024 || len(pass) < 16 || strings.ContainsAny(pass, "\r\n") {
		return "", errors.New("use one random backup password of at least 24 bytes, or of at least 16 bytes to read an older archive")
	}
	return pass, nil
}

// Stop long transfers on SIGINT or SIGTERM, between chunks.
type backupWriter struct {
	ctx context.Context
	dst io.Writer
}

func (w backupWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.dst.Write(p)
}

type backupReader struct {
	ctx context.Context
	src io.Reader
}

func (r backupReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// Bound scrypt to 64 MiB, including when the input header is untrusted. The
// default of age, 18, needs 256 MiB in each backup, verification and restore:
// too much for a small VPS, where the daily backup runs by itself.
const backupWorkFactor = 16

func writeBackup(ctx context.Context, file string, write func(io.Writer) error) error {
	pass, err := archivePassword()
	// The lower work factor asks for a longer password in a new archive. Reading
	// accepts the 16 bytes of an older arx, so that every archive stays readable.
	if err == nil && len(pass) < 24 {
		err = errors.New("a new backup needs a password of at least 24 bytes: make a new random one with the command of the README, and keep this one for the older archives")
	}
	if err != nil {
		return err
	}
	return encryptBackup(ctx, file, pass, write)
}

func encryptBackup(ctx context.Context, file, pass string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), ".arx-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	recipient, _ := age.NewScryptRecipient(pass) // nonempty
	recipient.SetWorkFactor(backupWorkFactor)
	w, err := age.Encrypt(tmp, recipient)
	if err == nil {
		err = write(backupWriter{ctx, w})
	}
	if err == nil {
		err = w.Close()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close(), ctx.Err()); err != nil {
		return err
	}
	// Publish the complete archive only if the destination is still unused.
	return os.Link(tmp.Name(), file)
}

// The caller must read to EOF before installing anything. Only then has
// age verified the final chunk and checked for trailing bytes.
func readBackup(ctx context.Context, file string, read func(io.Reader) error) error {
	pass, err := archivePassword()
	if err != nil {
		return err
	}
	f, err := openBackupFile(file)
	if err != nil {
		return err
	}
	defer f.Close()
	identity, _ := age.NewScryptIdentity(pass)
	identity.SetMaxWorkFactor(backupWorkFactor)
	r, err := age.Decrypt(f, identity)
	if err != nil || ctx.Err() != nil {
		return errors.New("cannot open backup, check the file and password")
	}
	return errors.Join(read(backupReader{ctx, r}), ctx.Err())
}
