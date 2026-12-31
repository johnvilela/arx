package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
)

const removeHook = "UPDATE services SET hook=NULL WHERE id=? RETURNING id"

// NewHook gives the service a new webhook secret, in place of the old one,
// and returns it: 32 random bytes as text. Only now can somebody read it.
func NewHook(ctx context.Context, db *sql.DB, serviceID int64) (string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// The removal comes first: seal needs a write transaction to make the key.
	if _, err := result(tx.QueryRowContext(ctx, removeHook, serviceID)); err != nil {
		return "", err
	}
	var random [32]byte
	rand.Read(random[:])
	secret := hex.EncodeToString(random[:])
	data, err := seal(ctx, tx, "hook", serviceID, []byte(secret))
	if err == nil {
		_, err = tx.ExecContext(ctx, "UPDATE services SET hook=? WHERE id=?", data, serviceID)
	}
	if err != nil {
		return "", err
	}
	return secret, tx.Commit()
}

// RemoveHook turns the webhook of the service off.
func RemoveHook(ctx context.Context, db *sql.DB, serviceID int64) error {
	_, err := result(db.QueryRowContext(ctx, removeHook, serviceID))
	return err
}

// Hook returns the service with this Docker ID, its branch and the secret
// of its webhook, to check a request. The secret is empty when there is no
// such service or it has no webhook. Never render or log the secret.
func Hook(ctx context.Context, db *sql.DB, runID int64) (serviceID int64, branch, secret string, err error) {
	var data []byte
	err = db.QueryRowContext(ctx, "SELECT id,branch,hook FROM services WHERE run_id=? AND hook IS NOT NULL", runID).Scan(&serviceID, &branch, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", nil
	}
	if err != nil {
		return 0, "", "", err
	}
	plain, err := open(ctx, db, "hook", serviceID, data)
	return serviceID, branch, string(plain), err
}
