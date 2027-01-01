package catalog

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
)

// Bind the ciphertext to its row and its use, so a secret that is moved to
// another row or column fails authentication. The variables have the use "".
func bound(use string, id int64) []byte {
	return append(binary.BigEndian.AppendUint64(nil, uint64(id)), use...)
}

// seal encrypts a secret before it goes to the database.
func seal(ctx context.Context, q queryer, use string, id int64, plain []byte) ([]byte, error) {
	aead, err := envCipher(ctx, q, true)
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, plain, bound(use, id)), nil
}

// open decrypts a secret for the same use and row that seal had.
func open(ctx context.Context, q queryer, use string, id int64, data []byte) ([]byte, error) {
	aead, err := envCipher(ctx, q, false)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nil, data, bound(use, id))
}

func saveEnv(ctx context.Context, tx *sql.Tx, s Service) error {
	var names []string
	var data []byte
	if s.Env != "" {
		// NUL cannot occur in a variable. Authenticate this marker with the
		// text to keep literal $docker. values from earlier versions literal.
		env := s.Env
		if strings.Contains(env, marker) {
			env = "\x00" + env
		}
		var err error
		if data, err = seal(ctx, tx, "", s.ID, []byte(env)); err != nil {
			return err
		}
		for _, pair := range strings.Split(s.Env, "\n") {
			name, _, _ := strings.Cut(pair, "=")
			names = append(names, name)
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE services SET env=?,env_names=?,resolved=NULL WHERE id=?", data, strings.Join(names, ", "), s.ID)
	return err
}

// SetSecret keeps a setting that only the key file can open, bound to its
// name and to the row 0, which no service has. An empty value removes it.
func SetSecret(ctx context.Context, db *sql.DB, name, value string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The removal comes first: seal needs a write transaction to make the key.
	_, err = tx.ExecContext(ctx, "DELETE FROM secrets WHERE name=?", name)
	if err == nil && value != "" {
		var data []byte
		if data, err = seal(ctx, tx, name, 0, []byte(value)); err == nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO secrets(name,value) VALUES (?,?)", name, data)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Secret returns an empty text when the setting is not there. Never render
// or log the result.
func Secret(ctx context.Context, db *sql.DB, name string) (string, error) {
	var data []byte
	err := db.QueryRowContext(ctx, "SELECT value FROM secrets WHERE name=?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	plain, err := open(ctx, db, name, 0, data)
	return string(plain), err
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The database and its key are separate files. Only create a key inside a
// write transaction, before the first secret. Never replace a lost key.
func envCipher(ctx context.Context, q queryer, create bool) (cipher.AEAD, error) {
	var path string
	if err := q.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		return nil, err
	}
	path += ".key"
	var key [32]byte
	err := loadKey(path, &key)
	if create && errors.Is(err, os.ErrNotExist) {
		var used bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM services WHERE env IS NOT NULL OR hook IS NOT NULL) OR EXISTS(SELECT 1 FROM secrets)").Scan(&used); err != nil {
			return nil, err
		}
		if !used {
			rand.Read(key[:])
			f, openErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if openErr != nil {
				return nil, openErr
			}
			_, err = f.Write(key[:])
			err = errors.Join(err, f.Sync(), f.Close())
		}
	}
	if err != nil {
		return nil, err
	}
	return keyCipher(key)
}

func keyCipher(key [32]byte) (cipher.AEAD, error) {
	block, _ := aes.NewCipher(key[:]) // Always a valid 256-bit key length.
	return cipher.NewGCMWithRandomNonce(block)
}

func loadKey(path string, key *[32]byte) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != int64(len(key)) {
		return errors.New("expected a private 32-byte key file")
	}
	_, err = io.ReadFull(f, key[:])
	return err
}
