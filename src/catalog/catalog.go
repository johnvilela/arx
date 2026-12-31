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
	"arx/src/proxy"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type Project struct {
	ID       int64
	Name     string
	Services []Service
}

type Service struct {
	Domain, HealthPath                                                   string
	references                                                           bool
	ID, ProjectID, RunID                                                 int64
	Name, Kind, Source, Branch, Env, Volumes, Ports, CPUs, Memory, State string
	Hook                                                                 bool // The service has a webhook. Its secret is never here.
	OnPush                                                               bool // A push to its repository on GitHub deploys it.
	Published                                                            bool // The proxy has the route of its domain.
}

// Spec returns what Docker needs to run the service, under its Docker ID.
func (s Service) Spec() deploy.Spec {
	return deploy.Spec{HealthPath: s.HealthPath, ID: s.RunID, Kind: s.Kind, Source: s.Source, Branch: s.Branch, Env: s.Env, Volumes: s.Volumes, Ports: s.Ports, CPUs: s.CPUs, Memory: s.Memory}
}

// Errors wrapping ErrInvalid are safe to display without revealing user input.
var ErrInvalid = errors.New("Invalid settings")

// ErrRefused starts a refusal that is not about the settings, for example
// of a service that is not there. It is an ErrInvalid too: the pages show it
// the same way.
var ErrRefused error = refused{}

type refused struct{}

func (refused) Error() string        { return "Request refused" }
func (refused) Is(target error) bool { return target == ErrInvalid }

var missingProject = fmt.Errorf("%w. Project not found.", ErrRefused)
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

func invalidName() error {
	return fmt.Errorf("%w. Use 1–64 letters, digits, spaces, dots, hyphens or underscores. Start with a letter or digit.", ErrInvalid)
}

// SQLite names the columns of the unique rule that refused a row.
var taken = map[string]string{
	"projects.name":   "Another project has that name. Use another name.",
	"services.name":   "Another service of the project has that name. Use another name.",
	"services.domain": "Another service has that domain. Use another domain.",
}

func result(row *sql.Row) (int64, error) {
	var id int64
	err := row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w. Project or service not found.", ErrRefused)
	}
	if e, ok := errors.AsType[*sqlite.Error](err); ok {
		switch e.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE:
			for columns, reason := range taken {
				if strings.Contains(e.Error(), columns) {
					return 0, fmt.Errorf("%w. %s", ErrInvalid, reason)
				}
			}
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

// DeleteProject removes the network before the row: only the row knows the
// network, so a failure of Docker keeps the row for the next try. No
// transaction is open while Docker works: Docker can take longer than a
// write of another request waits. The first statement finds the network only
// of a project without services. The last one refuses the others, also when
// a service came in between: its deployment makes the network again.
func DeleteProject(ctx context.Context, db *sql.DB, id int64, socket string) error {
	var network int64
	err := db.QueryRowContext(ctx, "SELECT coalesce(run_id,0) FROM projects WHERE id=? AND NOT EXISTS(SELECT 1 FROM services WHERE project_id=projects.id)", id).Scan(&network)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if network != 0 && deploy.RemoveNetwork(ctx, socket, network) != nil {
		return fmt.Errorf("%w. Docker could not remove the project network. Check Docker and try again.", ErrRefused)
	}
	_, err = result(db.QueryRowContext(ctx, "DELETE FROM projects WHERE id=? RETURNING id", id))
	if errors.Is(err, missingProject) { // The foreign key blocks deleting a nonempty project.
		return fmt.Errorf("%w. Project is not empty. Remove its services first.", ErrRefused)
	}
	return err
}

// Projects returns variable names only, never their values, and never the
// secret of a webhook.
func Projects(ctx context.Context, db *sql.DB) ([]Project, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT p.id,p.name,coalesce(s.id,0),coalesce(s.name,''),coalesce(s.kind,''),
		       coalesce(s.source,''),coalesce(s.branch,''),coalesce(s.env_names,''),coalesce(s.volumes,''),coalesce(s.ports,''),
		       coalesce(s.cpus,''),coalesce(s.memory,''),coalesce(s.state,''),coalesce(s.run_id,0),s.hook IS NOT NULL,coalesce(s.on_push,0),coalesce(s.domain,''),coalesce(s.health_path,''),coalesce(s.published,0)
		FROM projects p LEFT JOIN services s ON p.id=s.project_id ORDER BY p.name,s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Project
	for rows.Next() {
		var p Project
		var s Service
		if err := rows.Scan(&p.ID, &p.Name, &s.ID, &s.Name, &s.Kind, &s.Source, &s.Branch, &s.Env, &s.Volumes, &s.Ports, &s.CPUs, &s.Memory, &s.State, &s.RunID, &s.Hook, &s.OnPush, &s.Domain, &s.HealthPath, &s.Published); err != nil {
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

// SaveService keeps the old variables when Env is empty. A single "-" removes
// them. Each check runs in the transaction of the save, after its statements
// and before the commit: a check that fails undoes the save.
func SaveService(ctx context.Context, db *sql.DB, s Service, checks ...func(*sql.Tx) error) (int64, error) {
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
	if s.Domain != "" && (proxy.CheckDomain(s.Domain) != nil || s.Ports == "") {
		return 0, fmt.Errorf("%w. Use a valid domain and a local TCP port.", ErrInvalid)
	}
	if !deploy.ValidHealth(s.HealthPath, s.Ports) {
		return 0, fmt.Errorf("%w. Use a local TCP port and a health check path such as /ready.", ErrInvalid)
	}
	s.CPUs = strings.TrimSpace(s.CPUs)
	s.Memory = strings.TrimSpace(s.Memory)
	replace := s.Env != ""
	if s.Env == "-" {
		s.Env = ""
	}
	if !deploy.ValidSettings(s.Env, s.Volumes, s.Ports) || !deploy.ValidLimits(s.CPUs, s.Memory) {
		return 0, fmt.Errorf("%w. Check variables, volumes, ports and limits.", ErrInvalid)
	}
	if !validReferences(s.Env) {
		return 0, fmt.Errorf("%w. Use $docker.service, $docker.service.KEY or $docker.unique_key. Escape a literal with $$docker.", ErrInvalid)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if s.ID == 0 {
		s.ID, err = result(tx.QueryRowContext(ctx, `
			INSERT INTO services(project_id,name,kind,source,branch,volumes,ports,cpus,memory,on_push,domain,health_path)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`, s.ProjectID, s.Name, s.Kind, s.Source, s.Branch, s.Volumes, s.Ports, s.CPUs, s.Memory, s.OnPush, s.Domain, s.HealthPath))
	} else {
		_, err = result(tx.QueryRowContext(ctx, `
			UPDATE services SET name=?,kind=?,source=?,branch=?,volumes=?,ports=?,cpus=?,memory=?,on_push=?,domain=?,health_path=?,published=published AND domain=? AND ports=?,
			state=CASE WHEN state='Draft' THEN state ELSE 'Changed' END WHERE id=? AND project_id=? AND state<>'Deleting' RETURNING id`, s.Name, s.Kind, s.Source, s.Branch, s.Volumes, s.Ports, s.CPUs, s.Memory, s.OnPush, s.Domain, s.HealthPath, s.Domain, s.Ports, s.ID, s.ProjectID))
		// Docker can have a part of a service in deletion: an edit must not
		// make it a service that waits for a deployment. The update refused
		// it: this only finds the words.
		var deleting bool
		if err != nil && tx.QueryRowContext(ctx, "SELECT 1 FROM services WHERE id=? AND project_id=? AND state='Deleting'", s.ID, s.ProjectID).Scan(&deleting) == nil {
			err = fmt.Errorf("%w. The service is in deletion. Delete the service again.", ErrRefused)
		}
	}
	// The database refuses a name that arx used, also after arx left it: this
	// only finds the words.
	var used bool
	if err != nil && tx.QueryRowContext(ctx, "SELECT 1 FROM origins WHERE domain=? AND dashboard", s.Domain).Scan(&used) == nil {
		err = fmt.Errorf("%w. arx uses or used this domain. A browser that knows the name keeps the session of the admin for it: use another domain for the service.", ErrInvalid)
	}
	if err == nil {
		err = checkAlias(ctx, tx, s)
	}
	if err == nil {
		err = checkPort(ctx, tx, s)
	}
	if err == nil && replace {
		err = saveEnv(ctx, tx, s)
	}
	for _, check := range checks {
		if err == nil {
			err = check(tx)
		}
	}
	if err != nil {
		return 0, err
	}
	return s.ID, tx.Commit()
}

func SetState(ctx context.Context, db *sql.DB, id int64, state string) error {
	_, err := result(db.QueryRowContext(ctx, "UPDATE services SET state=? WHERE id=? RETURNING id", state, id))
	return err
}

// Get returns the secrets needed to deploy. Never render or log this result.
func Get(ctx context.Context, db queryer, id int64) (Service, error) {
	s := Service{ID: id}
	var data []byte
	err := db.QueryRowContext(ctx, `SELECT run_id,project_id,name,kind,source,branch,env,volumes,ports,cpus,memory,state,hook IS NOT NULL,on_push,domain,health_path,published FROM services WHERE id=?`, id).
		Scan(&s.RunID, &s.ProjectID, &s.Name, &s.Kind, &s.Source, &s.Branch, &data, &s.Volumes, &s.Ports, &s.CPUs, &s.Memory, &s.State, &s.Hook, &s.OnPush, &s.Domain, &s.HealthPath, &s.Published)
	if errors.Is(err, sql.ErrNoRows) {
		return Service{}, fmt.Errorf("%w. Service not found.", ErrRefused)
	}
	if err == nil && data != nil {
		var plain []byte
		if plain, err = open(ctx, db, "", id, data); err != nil {
			return Service{}, err
		}
		s.Env, s.references = strings.CutPrefix(string(plain), "\x00")
	}
	return s, err
}
