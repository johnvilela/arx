package storage

import (
	"context"
	"database/sql"
	"errors"
)

// CheckBackup requires a sound database with the schema this release uses.
func CheckBackup(ctx context.Context, db *sql.DB) error {
	var valid bool
	err := db.QueryRowContext(ctx, `SELECT user_version=? AND
		(SELECT quick_check FROM pragma_quick_check)='ok' FROM pragma_user_version`, len(migrations)).Scan(&valid)
	if err == nil && !valid {
		return errors.New("damaged database or incompatible schema version")
	}
	return err
}
