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

// Bind the ciphertext to its service so swapping two rows fails authentication.
func serviceID(id int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(id)) }

func saveEnv(ctx context.Context, tx *sql.Tx, s Service) error {
	var names []string
	var data []byte
	if s.Env != "" {
		aead, err := envCipher(ctx, tx, true)
		if err != nil {
			return err
		}
		data = aead.Seal(nil, nil, []byte(s.Env), serviceID(s.ID))
		for _, pair := range strings.Split(s.Env, "\n") {
			name, _, _ := strings.Cut(pair, "=")
			names = append(names, name)
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE services SET env=?,env_names=? WHERE id=?", data, strings.Join(names, ", "), s.ID)
	return err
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
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM services WHERE env IS NOT NULL)").Scan(&used); err != nil {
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
