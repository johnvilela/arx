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

// Check after a write, as checkAlias. A host port has one service: in the
// settings, and on the containers that Docker has. A stopped container
// takes the port of its deployment again at the next start, also after an
// edit: another service with that port and a public domain would send its
// visitors there.
func checkPort(ctx context.Context, tx *sql.Tx, s Service) error {
	if s.Ports == "" {
		return nil
	}
	var settings, held bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM services WHERE id<>? AND cast(ports AS INTEGER)=cast(? AS INTEGER)),
		EXISTS(SELECT 1 FROM held_ports WHERE service_id<>? AND port=cast(? AS INTEGER))`, s.ID, s.Ports, s.ID, s.Ports).Scan(&settings, &held)
	if settings {
		return fmt.Errorf("%w. Another service uses that host port. Use another host port: each service needs its own.", ErrInvalid)
	}
	if held {
		return fmt.Errorf("%w. The containers of another service still have that host port, from its last deployment. Deploy that service again, or use another host port.", ErrInvalid)
	}
	return err
}

// Reserve before contacting Docker. A failed or interrupted deployment
// can leave either version of the container on the network, and on either
// host port.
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
		err = checkPort(ctx, tx, s)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO aliases(service_id,slug) VALUES(?,?) ON CONFLICT DO NOTHING`, s.ID, Slug(s.Name))
	}
	if err == nil && s.Ports != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO held_ports(service_id,port) VALUES(?,cast(? AS INTEGER)) ON CONFLICT DO NOTHING`, s.ID, s.Ports)
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// ReleaseAliases frees the addresses and the host ports that only the old
// containers of the service had, after a deployment that ended well.
func ReleaseAliases(ctx context.Context, db *sql.DB, s Service) error {
	_, err := db.ExecContext(ctx, "DELETE FROM aliases WHERE service_id=? AND slug<>?", s.ID, Slug(s.Name))
	if err == nil {
		_, err = db.ExecContext(ctx, "DELETE FROM held_ports WHERE service_id=? AND port<>cast(? AS INTEGER)", s.ID, s.Ports)
	}
	return err
}
