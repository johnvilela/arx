package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

var separators = regexp.MustCompile("[^a-z0-9]+")

// Slug is the DNS label of a service on its project network.
func Slug(name string) string {
	label := separators.ReplaceAllString(strings.ToLower(name), "-")
	return strings.Trim(label[:min(len(label), 63)], "-")
}

// Check after a write, while the transaction excludes concurrent edits.
// Include the aliases Docker can still answer for after a rename.
func checkAlias(ctx context.Context, tx *sql.Tx, s Service) error {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM services WHERE project_id=? AND id<>?
		UNION ALL SELECT slug FROM aliases JOIN services ON services.id=service_id WHERE project_id=? AND service_id<>?`, s.ProjectID, s.ID, s.ProjectID, s.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	slug := Slug(s.Name)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if slug == Slug(name) {
			return fmt.Errorf("%w. Two services of a project cannot have names that give the same address. Rename one of them. A renamed service keeps its old address until its next deployment.", ErrInvalid)
		}
	}
	return rows.Err()
}

// Reserve before contacting Docker. A failed or interrupted deployment
// can leave either version of the container on the network.
func PrepareNetwork(ctx context.Context, db *sql.DB, s Service) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `UPDATE projects SET run_id=coalesce(run_id,abs(random()))
		WHERE id=? AND EXISTS(SELECT 1 FROM services WHERE id=? AND project_id=projects.id AND name=?) RETURNING run_id`, s.ProjectID, s.ID, s.Name).Scan(&id)
	if err == nil {
		err = checkAlias(ctx, tx, s)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO aliases(service_id,slug) VALUES(?,?) ON CONFLICT DO NOTHING`, s.ID, Slug(s.Name))
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func ReleaseAliases(ctx context.Context, db *sql.DB, s Service) error {
	_, err := db.ExecContext(ctx, "DELETE FROM aliases WHERE service_id=? AND slug<>?", s.ID, Slug(s.Name))
	return err
}
