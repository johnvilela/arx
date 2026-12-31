package deploy

import (
	"context"
	"errors"
	"io"
	"time"
)

// Control starts, stops or restarts the containers of a service and keeps
// their data. The output of Docker goes to out. Without containers, start
// fails, but stop and restart do nothing and give no error.
func Control(ctx context.Context, socket string, id int64, action string, out io.Writer) error {
	if action != "start" && action != "stop" && action != "restart" {
		return errors.New("invalid action")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return compose(ctx, socket, id, project{}, out, action)
}

// Logs writes the last 200 lines of each container of a service to out, then
// the new lines until the context ends. Docker also ends it when the last
// container stops.
func Logs(ctx context.Context, socket string, id int64, out io.Writer) error {
	return compose(ctx, socket, id, project{}, out, "logs", "--follow", "--tail", "200", "--timestamps")
}
