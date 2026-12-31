package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"

	"arx/src/deploy"
)

const removeHook = "UPDATE services SET hook=NULL WHERE id=? RETURNING id"

// OnlyAdmin is the condition in SQL, for a row of services, that a webhook
// must not deploy the service: only the admin does. The runner has it in the
// statement that adds the job of a webhook, so that no stop comes between
// the check and the job.
// It is true for a new service. Such a service would deploy on a push from
// its first save on, before the admin set its variables or its limits: the
// first deployment is by the admin.
// And it is true for a service that the admin stopped: its state is Stopped,
// or the newest job of the service that counts is a stop. The state alone
// does not always tell that the admin stopped the service: a change of the
// settings takes the place of Stopped, and a service with a change or a
// failure keeps its state after a stop.
// A job that waits, runs or is done counts: a push must not add a deployment
// behind a stop that waits, and a start or a deployment of the admin that
// waits ends the stop. A deployment that failed counts too: a push with the
// correction must deploy. A webhook cannot add the first deployment after a
// stop: the admin asked for it, or for a start before it. And a stop that
// failed counts: when arx lost it or Docker gave no answer, Docker can still
// end it, and the jobs do not tell which failure it was. The admin asked for
// the service to be down: a push must not decide the opposite.
// The other jobs do not count. A start or a restart that failed left the
// service as the stop left it. A canceled job is one that the admin took
// back.
// shortcut: the history keeps the last 20 jobs of a service: after a stop
// and 20 newer jobs that do not count, the stop is gone and a push deploys
// again. Keep the last done job in the history, or add a column, when
// somebody reports it.
const OnlyAdmin = `(services.state IN ('Draft','Stopped') OR (SELECT j.action FROM jobs j WHERE j.service_id=services.id
	AND (j.state IN ('Queued','Running','Done') OR j.action IN ('deploy','stop') AND j.state='Failed')
	ORDER BY j.id DESC LIMIT 1) IS 'stop')`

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

// Hook returns what a request to a webhook needs: the service with this
// Docker ID (its ID and its branch) and the secret of its webhook.
// The result is empty when there is no such service, when it has no webhook,
// when it is in deletion and when the key file cannot open the secret: the
// caller of a webhook must not learn which one, and cannot fill the log with
// it. Never render or log the secret.
func Hook(ctx context.Context, db *sql.DB, runID int64) (s Service, secret string, err error) {
	var data []byte
	err = db.QueryRowContext(ctx, "SELECT id,branch,hook FROM services WHERE run_id=? AND hook IS NOT NULL AND state<>'Deleting'", runID).Scan(&s.ID, &s.Branch, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return Service{}, "", nil
	}
	if err != nil {
		return Service{}, "", err
	}
	plain, err := open(ctx, db, "hook", s.ID, data)
	if err != nil {
		return Service{}, "", nil
	}
	return s, string(plain), nil
}

// AppHook returns the webhook secret of the GitHub App, to check a request.
// Like the secret of Hook, it is empty when there is no App and when the key
// file cannot open it.
func AppHook(ctx context.Context, db *sql.DB) (string, error) {
	var data []byte
	err := db.QueryRowContext(ctx, "SELECT value FROM secrets WHERE name='github-hook'").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	plain, _ := open(ctx, db, "github-hook", 0, data)
	return string(plain), nil
}

// Pushed returns the Git services that deploy on a push to this repository
// of GitHub, "owner/name": the ID and the branch of each one, without the
// services in deletion. The name comes from a request: one that cannot be
// the source of a service finds nothing.
func Pushed(ctx context.Context, db *sql.DB, repository string) ([]Service, error) {
	source := "https://github.com/" + repository
	if !deploy.Valid("git", source) {
		return nil, nil
	}
	// The source of a service can have another case, and .git at its end.
	rows, err := db.QueryContext(ctx, `SELECT id,branch FROM services WHERE kind='git' AND on_push AND state<>'Deleting'
		AND lower(iif(source LIKE '%.git',substr(source,1,length(source)-4),source))=lower(?) ORDER BY id`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Service
	for rows.Next() {
		var s Service
		if err := rows.Scan(&s.ID, &s.Branch); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}
