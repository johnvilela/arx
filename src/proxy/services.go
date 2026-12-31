package proxy

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"arx/src/deploy"
)

// Save makes the edit of a service and the routes one change. The edit calls
// write in its transaction, after its statements and before the commit: the
// file gets the routes that the transaction has, and a failed write undoes
// the edit. A route in the file whose name or port the database freed would
// send the visitors of the name to the next service on the port.
func (d *Dashboard) Save(ctx context.Context, save func(write func(*sql.Tx) error) (int64, error)) (int64, error) {
	if d == nil {
		return save(func(*sql.Tx) error { return nil })
	}
	d.changing.Lock()
	defer d.changing.Unlock()
	// A closed browser must not stop the change in the middle.
	ctx = context.WithoutCancel(ctx)
	written := false
	id, err := save(func(tx *sql.Tx) error {
		err := d.services(ctx, tx)
		written = err == nil
		return err
	})
	if err != nil && written {
		// The commit failed, so the file has the edit and the database does
		// not. An edit only takes routes away: the file has a route less,
		// never a wrong one. It gets the routes of the database again.
		err = errors.Join(err, d.services(ctx, d.db))
	}
	return id, err
}

// Publish gives a service its route after a job that ended well, when
// active, or takes the route away before Docker frees the port. After a
// failure in the middle the proxy has less than the database, never more:
// a route goes from the file first, and it comes to the database first.
func (d *Dashboard) Publish(ctx context.Context, id int64, active bool) error {
	if d == nil {
		return nil
	}
	// The end of arx or a closed browser must not stop the change in the
	// middle.
	ctx = context.WithoutCancel(ctx)
	if !active {
		_, err := d.Save(ctx, func(write func(*sql.Tx) error) (int64, error) {
			tx, err := d.db.BeginTx(ctx, nil)
			if err != nil {
				return 0, err
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, "UPDATE services SET published=0 WHERE id=?", id); err == nil {
				err = write(tx)
			}
			if err == nil {
				err = tx.Commit()
			}
			return 0, err
		})
		return err
	}
	d.changing.Lock()
	defer d.changing.Unlock()
	// Only the deployed settings of a service with a domain get the route.
	// Every other state keeps what it has: a deployment that failed or a
	// restart after an edit must not take the site away.
	if _, err := d.db.ExecContext(ctx, "UPDATE services SET published=1 WHERE id=? AND domain<>'' AND state='Deployed'", id); err != nil {
		return err
	}
	// The route gets a new name: Traefik then asks again for a certificate
	// that it did not get, such as after a correction of the DNS.
	delete(d.names, id)
	return d.services(ctx, d.db)
}

// One atomic snapshot also drops obsolete routes after a crash. The routes
// come from db: the database, or a transaction that is still open.
func (d *Dashboard) services(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) error {
	rows, err := db.QueryContext(ctx, `SELECT id,run_id,domain,ports FROM services WHERE published=1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	routers, services, names := object{}, object{}, map[int64]string{}
	for rows.Next() {
		var service, id int64
		var domain, ports string
		if err := rows.Scan(&service, &id, &domain, &ports); err != nil {
			return err
		}
		port, _, _ := strings.Cut(ports, ":")
		if id <= 0 || CheckDomain(domain) != nil || !deploy.ValidSettings("", "", ports) || port == "" || strings.HasSuffix(d.target, ":"+port) {
			// No route for this row, such as a row on the port where arx
			// listens now. arx must start: the admin changes the row in the
			// dashboard. The log gets the name in Docker, and no text of
			// the row.
			log.Printf("no route for the service arx-s%d: its domain or its port is not valid", id)
			continue
		}
		// Traefik tries to get a missing certificate only when a route
		// changes, as for the dashboard: see write. The name of a service
		// stays until its next job, so a job asks only for its own domain.
		names[service] = cmp.Or(d.names[service], rand.Text())
		name := fmt.Sprintf("s%d-%s", id, names[service])
		routers[name] = object{"rule": "Host(`" + domain + "`)", "entryPoints": []string{"websecure"}, "service": name, "tls": object{"certResolver": "domain"}}
		services[name] = backend("http://127.0.0.1:" + port)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	d.names = names
	path := filepath.Join(filepath.Dir(d.file), "services.yml")
	if len(routers) == 0 {
		return removeFile(path)
	}
	return writeFile(path, object{"http": object{"routers": routers, "services": services}})
}
