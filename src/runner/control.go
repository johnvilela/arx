package runner

import (
	"context"
	"errors"
	"io"
	"os/exec"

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
			// With an answer of Docker, the containers are as before. Without
			// one, arx ended the command, at its time limit or because arx
			// stops, and Docker ends what it began: the state from before is
			// not sure. The admin deploys again.
			var answer *exec.ExitError
			if !errors.As(err, &answer) || !answer.Exited() {
				_, saveErr := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE services SET state='Failed' WHERE id=? AND state IN ('Deployed','Stopped')", serviceID)
				err = errors.Join(err, saveErr)
			}
			return err
		}
		// Changed and Failed stay: they ask for a deployment, which a start
		// must not hide.
		_, err := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE services SET state=? WHERE id=? AND state IN ('Deployed','Stopped')", done, serviceID)
		return err
	}
}
