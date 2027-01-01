package catalog

import (
	"context"
	"database/sql"
	"errors"
)

// BackupKey checks that the key opens every encrypted setting in the
// snapshot. Before the first secret there is no key to back up.
func BackupKey(ctx context.Context, db *sql.DB, path string) ([]byte, error) {
	rows, err := db.QueryContext(ctx, `SELECT name,0,value FROM secrets
		UNION ALL SELECT '',id,env FROM services WHERE env IS NOT NULL
		UNION ALL SELECT 'hook',id,hook FROM services WHERE hook IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var key [32]byte
	if err := loadKey(path, &key); err != nil {
		return nil, err
	}
	aead, err := keyCipher(key)
	for err == nil {
		var use string
		var id int64
		var data []byte
		if err = rows.Scan(&use, &id, &data); err == nil {
			_, err = aead.Open(nil, nil, data, bound(use, id))
		}
		if !rows.Next() {
			break
		}
	}
	if err != nil {
		return nil, errors.New("cannot open the settings with this key")
	}
	return key[:], rows.Err()
}
