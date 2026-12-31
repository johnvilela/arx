// Package catalog stores projects and their deployment settings.
package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"arx/src/deploy"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type Project struct {
	ID       int64
	Name     string
	Services []Service
}

type Service struct {
	ID, ProjectID, RunID                                                 int64
	Name, Kind, Source, Branch, Env, Volumes, Ports, CPUs, Memory, State string
}

// Spec returns what Docker needs to run the service, under its Docker ID.
func (s Service) Spec() deploy.Spec {
	return deploy.Spec{ID: s.RunID, Kind: s.Kind, Source: s.Source, Branch: s.Branch, Env: s.Env, Volumes: s.Volumes, Ports: s.Ports, CPUs: s.CPUs, Memory: s.Memory}
}

// Errors wrapping ErrInvalid are safe to display without revealing user input.
var ErrInvalid = errors.New("Invalid settings")
var missingProject = fmt.Errorf("%w. Project not found.", ErrInvalid)
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

func invalidName() error {
	return fmt.Errorf("%w. Use 1–64 letters, digits, spaces, dots, hyphens or underscores. Start with a letter or digit.", ErrInvalid)
}

func result(row *sql.Row) (int64, error) {
	var id int64
	err := row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w. Project or service not found.", ErrInvalid)
	}
	if e, ok := errors.AsType[*sqlite.Error](err); ok {
		switch e.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE:
			return 0, fmt.Errorf("%w. That name is already in use.", ErrInvalid)
		case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			return 0, missingProject
		}
	}
	return id, err
}

func SaveProject(ctx context.Context, db *sql.DB, p Project) (int64, error) {
	p.Name = strings.TrimSpace(p.Name)
	if !validName.MatchString(p.Name) {
		return 0, invalidName()
	}
	if p.ID == 0 {
		return result(db.QueryRowContext(ctx, "INSERT INTO projects(name) VALUES (?) RETURNING id", p.Name))
	}
	return result(db.QueryRowContext(ctx, "UPDATE projects SET name=? WHERE id=? RETURNING id", p.Name, p.ID))
}

func DeleteProject(ctx context.Context, db *sql.DB, id int64) error {
	_, err := result(db.QueryRowContext(ctx, "DELETE FROM projects WHERE id=? RETURNING id", id))
	if errors.Is(err, missingProject) { // The foreign key blocks deleting a nonempty project.
		return fmt.Errorf("%w. Project is not empty. Remove its services first.", ErrInvalid)
	}
	return err
}

// Projects returns variable names only, never their values.
func Projects(ctx context.Context, db *sql.DB) ([]Project, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT p.id,p.name,coalesce(s.id,0),coalesce(s.name,''),coalesce(s.kind,''),
		       coalesce(s.source,''),coalesce(s.branch,''),coalesce(s.env_names,''),coalesce(s.volumes,''),coalesce(s.ports,''),
		       coalesce(s.cpus,''),coalesce(s.memory,''),coalesce(s.state,'')
		FROM projects p LEFT JOIN services s ON p.id=s.project_id ORDER BY p.name,s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Project
	for rows.Next() {
		var p Project
		var s Service
		if err := rows.Scan(&p.ID, &p.Name, &s.ID, &s.Name, &s.Kind, &s.Source, &s.Branch, &s.Env, &s.Volumes, &s.Ports, &s.CPUs, &s.Memory, &s.State); err != nil {
			return nil, err
		}
		if len(list) == 0 || list[len(list)-1].ID != p.ID {
			list = append(list, p)
		}
		if s.ID != 0 {
			s.ProjectID = p.ID
			project := &list[len(list)-1]
			project.Services = append(project.Services, s)
		}
	}
	return list, rows.Err()
}

func lines(s string) string { return strings.Trim(strings.ReplaceAll(s, "\r\n", "\n"), "\n") }

// SaveService keeps the old variables when Env is empty. A single "-" removes them.
func SaveService(ctx context.Context, db *sql.DB, s Service) (int64, error) {
	s.Name = strings.TrimSpace(s.Name)
	if !validName.MatchString(s.Name) {
		return 0, invalidName()
	}
	s.Source = strings.TrimSpace(s.Source)
	s.Branch = strings.TrimSpace(s.Branch)
	if s.Kind != "git" {
		s.Branch = "" // The form also sends the hidden field of another source.
	}
	if !deploy.Valid(s.Kind, s.Source) || !deploy.ValidBranch(s.Branch) {
		return 0, fmt.Errorf("%w. Check the deployment source and branch.", ErrInvalid)
	}
	s.Env = lines(s.Env)
	s.Volumes = lines(s.Volumes)
	s.Ports = strings.TrimSpace(s.Ports)
	s.CPUs = strings.TrimSpace(s.CPUs)
	s.Memory = strings.TrimSpace(s.Memory)
	replace := s.Env != ""
	if s.Env == "-" {
		s.Env = ""
	}
	if !deploy.ValidSettings(s.Env, s.Volumes, s.Ports) || !deploy.ValidLimits(s.CPUs, s.Memory) {
		return 0, fmt.Errorf("%w. Check variables, volumes, ports and limits.", ErrInvalid)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if s.ID == 0 {
		s.ID, err = result(tx.QueryRowContext(ctx, `
			INSERT INTO services(project_id,name,kind,source,branch,volumes,ports,cpus,memory)
			VALUES (?,?,?,?,?,?,?,?,?) RETURNING id`, s.ProjectID, s.Name, s.Kind, s.Source, s.Branch, s.Volumes, s.Ports, s.CPUs, s.Memory))
	} else {
		_, err = result(tx.QueryRowContext(ctx, `
			UPDATE services SET name=?,kind=?,source=?,branch=?,volumes=?,ports=?,cpus=?,memory=?,
			state=CASE WHEN state='Draft' THEN state ELSE 'Changed' END WHERE id=? AND project_id=? RETURNING id`, s.Name, s.Kind, s.Source, s.Branch, s.Volumes, s.Ports, s.CPUs, s.Memory, s.ID, s.ProjectID))
	}
	if err == nil && replace {
		err = saveEnv(ctx, tx, s)
	}
	if err != nil {
		return 0, err
	}
	return s.ID, tx.Commit()
}

func DeleteService(ctx context.Context, db *sql.DB, id int64) error {
	_, err := result(db.QueryRowContext(ctx, "DELETE FROM services WHERE id=? RETURNING id", id))
	return err
}

func SetState(ctx context.Context, db *sql.DB, id int64, state string) error {
	_, err := result(db.QueryRowContext(ctx, "UPDATE services SET state=? WHERE id=? RETURNING id", state, id))
	return err
}

// Get returns the secrets needed to deploy. Never render or log this result.
func Get(ctx context.Context, db *sql.DB, id int64) (Service, error) {
	s := Service{ID: id}
	var data []byte
	err := db.QueryRowContext(ctx, `SELECT run_id,project_id,name,kind,source,branch,env,volumes,ports,cpus,memory,state FROM services WHERE id=?`, id).
		Scan(&s.RunID, &s.ProjectID, &s.Name, &s.Kind, &s.Source, &s.Branch, &data, &s.Volumes, &s.Ports, &s.CPUs, &s.Memory, &s.State)
	if errors.Is(err, sql.ErrNoRows) {
		return Service{}, fmt.Errorf("%w. Service not found.", ErrInvalid)
	}
	if err == nil && data != nil {
		aead, keyErr := envCipher(ctx, db, false)
		if keyErr != nil {
			return Service{}, keyErr
		}
		var plain []byte
		plain, err = aead.Open(nil, nil, data, serviceID(id))
		s.Env = string(plain)
	}
	return s, err
}

// CleanupID works even when the key for deployment secrets is lost.
func CleanupID(ctx context.Context, db *sql.DB, id int64) (int64, error) {
	var cleanup int64
	err := db.QueryRowContext(ctx, "SELECT CASE WHEN state='Draft' THEN 0 ELSE run_id END FROM services WHERE id=?", id).Scan(&cleanup)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w. Service not found.", ErrInvalid)
	}
	return cleanup, err
}
