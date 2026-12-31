package runner

import (
	"context"
	"io"

	"arx/src/deploy"
)

// control returns the action that starts, stops or restarts the containers
// of a service. done is the state of the service after it.
func control(action, done string) func(ctx context.Context, r *Runner, serviceID int64, out io.Writer) error {
	return func(ctx context.Context, r *Runner, serviceID int64, out io.Writer) error {
		var docker int64
		if err := r.db.QueryRowContext(ctx, "SELECT run_id FROM services WHERE id=?", serviceID).Scan(&docker); err != nil {
			return err
		}
		if err := deploy.Control(ctx, r.socket, docker, action, out); err != nil {
			return err
		}
		// Changed and Failed stay: they ask for a deployment, which a start
		// must not hide.
		_, err := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE services SET state=? WHERE id=? AND state IN ('Deployed','Stopped')", done, serviceID)
		return err
	}
}
